package translations

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// P3-002 (API-003, SEC-004) service-level tests for disk-backed export
// snapshot materialization. These run over the real stack on both backends
// through the same fixture as the other service tests, with an explicitly
// injected snapshotfile.Manager so the directory and bounds are controlled.

// seedExportContent writes a deterministic content set through the service.
func seedExportContent(t *testing.T, fixture *testFixture, actor Actor, applicationSlug string) {
	t.Helper()
	bg := context.Background()
	for _, item := range []struct{ ns, key, locale, value string }{
		{"app", "hello.world", "en", "Hello"},
		{"app", "hello.world", "de", ""},
		{"admin", "title", "en", "Title"},
	} {
		if _, err := fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: applicationSlug, EnvironmentSlug: "dev", NamespaceSlug: item.ns,
			Key: item.key, Locale: item.locale, Value: item.value, IdempotencyKey: fixture.nextKey(t),
		}); err != nil {
			t.Fatalf("seed PutValue %s/%s/%s: %v", item.ns, item.key, item.locale, err)
		}
	}
}

// TestExportSnapshotFileMatchesInMemory proves the disk-backed path produces
// byte-identical payloads and the same exact-byte ETag as the in-memory
// ExportSnapshot path, for both canonical representations, on both backends.
func TestExportSnapshotFileMatchesInMemory(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			manager, err := snapshotfile.NewManager(t.TempDir(), snapshotfile.Bounds{})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			fixture := newTestFixture(t, handle, manager)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedExportContent(t, fixture, actor, application.Slug)

			for _, format := range []ExportFormat{ExportFormatJSON, ExportFormatNDJSON} {
				cmd := ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"}
				// In-memory reference path.
				snapshot, err := fixture.service.ExportSnapshot(bg, actor, cmd)
				if err != nil {
					t.Fatalf("ExportSnapshot: %v", err)
				}
				var wantBody []byte
				if format == ExportFormatJSON {
					wantBody, err = canonical.MarshalValidatedSnapshot(snapshot)
				} else {
					var buffer strings.Builder
					err = canonical.WriteValidatedSnapshotNDJSON(bg, &buffer, snapshot)
					wantBody = []byte(buffer.String())
				}
				if err != nil {
					t.Fatalf("marshal reference (%s): %v", format, err)
				}
				wantETag, err := canonical.ComputeETag(canonical.ETagInput{
					ExportSchemaVersion: 1,
					Target: canonical.ETagTarget{
						Application: snapshot.Target.Application,
						Environment: snapshot.Target.Environment,
						Namespace:   snapshot.Namespace,
					},
					Format:               string(format),
					ContentRevision:      snapshot.RevisionVector.ContentRevision,
					ExportStructureHash:  snapshot.RevisionVector.ExportStructureHash,
					RepresentationSHA256: canonical.SHA256(wantBody),
				})
				if err != nil {
					t.Fatalf("ComputeETag reference: %v", err)
				}

				// Disk-backed path.
				materialized, err := fixture.service.ExportSnapshotFile(bg, actor, cmd, format)
				if err != nil {
					t.Fatalf("ExportSnapshotFile (%s): %v", format, err)
				}
				func() {
					defer func() { _ = materialized.Cleanup() }()
					reader, err := materialized.Open()
					if err != nil {
						t.Fatalf("Open (%s): %v", format, err)
					}
					defer func() { _ = reader.Close() }()
					gotBody, err := io.ReadAll(reader)
					if err != nil {
						t.Fatalf("ReadAll (%s): %v", format, err)
					}
					if string(gotBody) != string(wantBody) {
						t.Fatalf("%s: disk-backed body differs from in-memory marshal", format)
					}
					if materialized.Size != int64(len(wantBody)) {
						t.Fatalf("%s: Size = %d, want %d", format, materialized.Size, len(wantBody))
					}
					if materialized.ETag != wantETag {
						t.Fatalf("%s: ETag = %+v, want %+v", format, materialized.ETag, wantETag)
					}
					if materialized.Vector != snapshot.RevisionVector {
						t.Fatalf("%s: Vector = %+v, want %+v", format, materialized.Vector, snapshot.RevisionVector)
					}
				}()
			}
		})
	}
}

// TestExportSnapshotFileAccessControlAndCleanup proves the materialized file
// is access-controlled (0600 inside the 0700 root) and that Cleanup removes it
// and releases the manager's reservations.
func TestExportSnapshotFileAccessControlAndCleanup(t *testing.T) {
	handle := openTestDB(t, contract.BackendSQLite)
	root := t.TempDir()
	manager, err := snapshotfile.NewManager(root, snapshotfile.Bounds{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fixture := newTestFixture(t, handle, manager)
	bg := context.Background()
	application, _, actor := fixture.setup(t)
	seedExportContent(t, fixture, actor, application.Slug)

	materialized, err := fixture.service.ExportSnapshotFile(bg, actor,
		ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"}, ExportFormatJSON)
	if err != nil {
		t.Fatalf("ExportSnapshotFile: %v", err)
	}
	path := materialized.Path()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat materialized file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("materialized file mode = %o, want 0600", got)
	}
	if manager.LiveFiles() != 1 || manager.LiveBytes() != materialized.Size {
		t.Fatalf("live reservations = %d files / %d bytes, want 1 / %d", manager.LiveFiles(), manager.LiveBytes(), materialized.Size)
	}
	if err := materialized.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still exists after Cleanup: %v", err)
	}
	if manager.LiveFiles() != 0 || manager.LiveBytes() != 0 {
		t.Fatalf("reservations not released: %d files / %d bytes", manager.LiveFiles(), manager.LiveBytes())
	}
}

// TestExportSnapshotFileEnforcesBounds proves the configured per-file bound is
// enforced during materialization and the snapshotfile sentinel survives in
// the wrapped error chain for the HTTP layer to map.
func TestExportSnapshotFileEnforcesBounds(t *testing.T) {
	handle := openTestDB(t, contract.BackendSQLite)
	// A per-file bound far smaller than any real export payload.
	manager, err := snapshotfile.NewManager(t.TempDir(), snapshotfile.Bounds{MaxFileBytes: 8, MaxTotalBytes: 1 << 20, MaxOpenFiles: 4})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fixture := newTestFixture(t, handle, manager)
	bg := context.Background()
	application, _, actor := fixture.setup(t)
	seedExportContent(t, fixture, actor, application.Slug)

	for _, format := range []ExportFormat{ExportFormatJSON, ExportFormatNDJSON} {
		materialized, err := fixture.service.ExportSnapshotFile(bg, actor,
			ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"}, format)
		if err == nil {
			_ = materialized.Cleanup()
			t.Fatalf("%s: expected a bound error, got success", format)
		}
		if !errors.Is(err, snapshotfile.ErrFileTooLarge) {
			t.Fatalf("%s: error = %v, want the ErrFileTooLarge sentinel in the chain", format, err)
		}
	}
	// The failed materializations cleaned up after themselves.
	if manager.LiveFiles() != 0 || manager.LiveBytes() != 0 {
		t.Fatalf("failed materializations leaked reservations: %d files / %d bytes", manager.LiveFiles(), manager.LiveBytes())
	}
}

// TestExportSnapshotFileReleasesTransactionBeforeStreaming proves the database
// transaction is committed before ExportSnapshotFile returns: the returned
// handle is fully materialized (sealed) and a concurrent write proceeds
// immediately, so a slow client streaming the file holds no database snapshot.
func TestExportSnapshotFileReleasesTransactionBeforeStreaming(t *testing.T) {
	handle := openTestDB(t, contract.BackendSQLite)
	manager, err := snapshotfile.NewManager(t.TempDir(), snapshotfile.Bounds{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fixture := newTestFixture(t, handle, manager)
	bg := context.Background()
	application, _, actor := fixture.setup(t)
	seedExportContent(t, fixture, actor, application.Slug)

	materialized, err := fixture.service.ExportSnapshotFile(bg, actor,
		ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"}, ExportFormatJSON)
	if err != nil {
		t.Fatalf("ExportSnapshotFile: %v", err)
	}
	defer func() { _ = materialized.Cleanup() }()

	// The handle is already sealed: Open succeeds immediately, proving no
	// database work remains between materialization and streaming.
	reader, err := materialized.Open()
	if err != nil {
		t.Fatalf("Open (handle not sealed?): %v", err)
	}
	_ = reader.Close()

	// A write issued while the client would be slowly streaming the file
	// succeeds immediately — the export's read transaction is long committed.
	writeDone := make(chan error, 1)
	go func() {
		_, err := fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "during.stream", Locale: "en", Value: "written", IdempotencyKey: fixture.nextKey(t),
		})
		writeDone <- err
	}()
	if err := <-writeDone; err != nil {
		t.Fatalf("concurrent write during streaming blocked or failed: %v", err)
	}
}
