package translations

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/snapshotfile"
)

// P3-002 disk-backed export snapshot materialization (API-003, SEC-004).
//
// ExportSnapshotFile reads one atomic revisioned snapshot through the SAME
// consistent-read core as ExportSnapshot (readValidatedExportSnapshot in
// export.go), then materializes the canonical payload into a bounded,
// access-controlled temporary file owned by the injected snapshotfile.Manager.
// The read transaction has already committed inside the read core, so the
// database snapshot is released BEFORE materialization and therefore before
// any client streaming or optional compression — a slow client never holds a
// database transaction or connection.
//
// The exact-byte ETag algorithm v1 is computed over the materialized
// uncompressed representation bytes (hashed incrementally as they are
// written), so the validator the handler emits is byte-identical to the one
// the in-memory path computed. The returned MaterializedSnapshot transfers
// ownership of the temporary file to the caller, which MUST call Cleanup on
// every path — success, error, and client disconnect — so abandoned
// materializations never leak disk or the manager's bound reservations.

// ExportFormat selects the canonical snapshot representation codec used when
// materializing a disk-backed export. The string values are the canonical ETag
// algorithm-v1 format inputs (canonical.ComputeETag), shared with the HTTP
// layer's content negotiation so both paths compute the same validator.
type ExportFormat string

const (
	// ExportFormatJSON is the canonical snapshot JSON representation
	// (application/vnd.i18n.canonical+json; schema=1).
	ExportFormatJSON ExportFormat = "canonical-json"
	// ExportFormatNDJSON is the canonical snapshot NDJSON representation
	// (application/vnd.i18n.canonical+ndjson; schema=1).
	ExportFormatNDJSON ExportFormat = "canonical-ndjson"
)

// snapshotMaterializeBufferBytes is the bufio buffer used to coalesce
// per-record NDJSON materialization writes into few large flushes (P3-002
// round-1 perf MAJOR F2). 256 KiB bounds the buffering memory while cutting
// write syscalls and manager-mutex acquisitions by ~two orders of magnitude
// at high record counts.
const snapshotMaterializeBufferBytes = 256 * 1024

// valid reports whether the format is a served canonical representation.
func (f ExportFormat) valid() bool {
	return f == ExportFormatJSON || f == ExportFormatNDJSON
}

// MaterializedSnapshot is one disk-backed export snapshot (P3-002, API-003):
// the canonical payload materialized into a bounded, access-controlled
// temporary file, with its revision vector and exact-byte ETag already
// captured and the database transaction already released. The zero value is
// not usable; construct one with Service.ExportSnapshotFile.
type MaterializedSnapshot struct {
	// Vector is the snapshot's revision vector (also embedded in the payload
	// and mirrored by the response's revision headers).
	Vector canonical.RevisionVector
	// ETag is the exact-byte algorithm-v1 validator computed over the
	// materialized uncompressed representation bytes. The strong form serves
	// the identity representation; the weak form serves gzip.
	ETag canonical.ETag
	// Format is the representation codec of the materialized payload.
	Format ExportFormat
	// Size is the exact materialized payload length in bytes (the identity
	// Content-Length).
	Size int64
	// Target is the export target scope.
	Target canonical.Target
	// Namespace is the declared namespace scope (nil for a complete-
	// environment export).
	Namespace *string

	file *snapshotfile.File
}

// Open returns a fresh read handle positioned at the start of the
// materialized payload. The caller must close the handle after streaming and
// before Cleanup.
func (m *MaterializedSnapshot) Open() (io.ReadCloser, error) { return m.file.Open() }

// Cleanup removes the temporary file and releases its open-slot and
// aggregate-byte reservations. It is idempotent and must be called on every
// path — success, error, and client disconnect.
func (m *MaterializedSnapshot) Cleanup() error { return m.file.Cleanup() }

// Path returns the temporary file's path. It is intended for diagnostics and
// tests (for example access-control assertions), never for clients.
func (m *MaterializedSnapshot) Path() string { return m.file.Path() }

// ExportSnapshotFile reads one atomic revisioned snapshot and materializes
// its canonical payload into a bounded, access-controlled temporary file
// (P3-002, API-003). Authorization, existence classification, atomicity, and
// validation are IDENTICAL to ExportSnapshot — both run through
// readValidatedExportSnapshot — so the disk-backed path can never answer a
// different body or validator than the in-memory path.
//
// The database transaction is released (committed) inside the read core
// before this method materializes anything, satisfying API-003's "release the
// database transaction before streaming and optional compression": the slow
// part of the request — streaming the file to the client, and any gzip
// compression the HTTP layer applies — runs with no database snapshot held.
//
// Bound violations (the payload exceeding the configured per-file limit, the
// aggregate temporary-storage limit, or the open-file limit) fail with the
// snapshotfile sentinel preserved in the wrapped chain so the HTTP layer maps
// them onto the registered 413/503 codes; unexpected I/O failures map to 500.
func (s *Service) ExportSnapshotFile(ctx context.Context, actor Actor, cmd ExportCommand, format ExportFormat) (*MaterializedSnapshot, error) {
	if !format.valid() {
		return nil, newError(400, CodeInvalidArgument, fmt.Errorf("export format %q", format))
	}
	snapshot, err := s.readValidatedExportSnapshot(ctx, actor, cmd)
	if err != nil {
		return nil, err
	}
	return s.materializeSnapshot(ctx, snapshot, format)
}

// materializeSnapshot writes one ALREADY-VALIDATED snapshot to a fresh bounded
// temporary file, hashing the exact bytes as they are written to compute the
// representation hash for the ETag. Ownership of the file transfers to the
// returned MaterializedSnapshot on success; every failure path cleans the file
// up before returning.
func (s *Service) materializeSnapshot(ctx context.Context, snapshot canonical.Snapshot, format ExportFormat) (*MaterializedSnapshot, error) {
	file, err := s.snapshotFiles.Create()
	if err != nil {
		return nil, materializeError(err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Cleanup()
		}
	}()

	// Hash the exact representation bytes as they are written so the ETag
	// covers the actual payload — including, for NDJSON, every LF byte —
	// without a second read pass.
	hash := sha256.New()
	writer := io.MultiWriter(file, hash)
	switch format {
	case ExportFormatJSON:
		// Canonical JSON carries no trailing LF. The marshal produces the
		// exact representation bytes; the bounded file enforces MaxFileBytes
		// as they are written. The whole body is a single Write, so no
		// buffering is needed (buffering would only split one syscall into
		// many).
		body, err := canonical.MarshalValidatedSnapshot(snapshot)
		if err != nil {
			return nil, newError(500, CodeInternalError, fmt.Errorf("marshal export snapshot: %w", err))
		}
		if _, err := writer.Write(body); err != nil {
			return nil, materializeError(err)
		}
	case ExportFormatNDJSON:
		// NDJSON arrives record-by-record. Write each record through a
		// buffered writer wrapping the combined file+hash writer so the
		// per-record writes coalesce into few large flushes (P3-002 round-1
		// perf MAJOR F2): one bounds-checked file write, one mutex
		// acquisition, and one hash write per flush instead of per record —
		// measured ~75 ms / 5.7x overhead at 200k records without it. Bounds
		// are still enforced on every flush (a flush that would cross a limit
		// fails and writes nothing), and the representation hash still covers
		// every byte, so the materialized bytes and ETag are identical to the
		// unbuffered path.
		buffered := bufio.NewWriterSize(writer, snapshotMaterializeBufferBytes)
		if err := canonical.WriteValidatedSnapshotNDJSON(ctx, buffered, snapshot); err != nil {
			return nil, materializeError(err)
		}
		if err := buffered.Flush(); err != nil {
			return nil, materializeError(err)
		}
	}
	if err := file.Seal(); err != nil {
		return nil, materializeError(err)
	}

	etag, err := canonical.ComputeETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target: canonical.ETagTarget{
			Application: snapshot.Target.Application,
			Environment: snapshot.Target.Environment,
			Namespace:   snapshot.Namespace,
		},
		Format:               string(format),
		ContentRevision:      snapshot.RevisionVector.ContentRevision,
		ExportStructureHash:  snapshot.RevisionVector.ExportStructureHash,
		RepresentationSHA256: "sha256:" + hex.EncodeToString(hash.Sum(nil)),
	})
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("compute export etag: %w", err))
	}

	keep = true
	return &MaterializedSnapshot{
		Vector:    snapshot.RevisionVector,
		ETag:      etag,
		Format:    format,
		Size:      file.Size(),
		Target:    snapshot.Target,
		Namespace: snapshot.Namespace,
		file:      file,
	}, nil
}

// materializeError wraps a materialization failure for the service layer while
// preserving the snapshotfile sentinel in the wrapped chain. Bound violations
// carry a 503 fallback status (the HTTP layer re-maps them onto the registered
// 413 payload_too_large / 503 overloaded codes by inspecting the sentinel
// first, exactly like the domain.ErrStorageUnavailable precedent); unexpected
// I/O failures are a 500.
func materializeError(err error) error {
	status := 500
	if errors.Is(err, snapshotfile.ErrFileTooLarge) ||
		errors.Is(err, snapshotfile.ErrStorageExceeded) ||
		errors.Is(err, snapshotfile.ErrTooManyOpenFiles) {
		status = 503
	}
	return newError(status, CodeInternalError, fmt.Errorf("materialize export snapshot: %w", err))
}
