// Package snapshotfile implements bounded, access-controlled temporary files
// for disk-backed export snapshot materialization (implementation plan P3-002;
// requirements API-003 and SEC-004).
//
// # Scope
//
// API-003 requires that a consistent export read materialize its canonical
// payload into a bounded, access-controlled temporary file, capture the
// revision metadata and ETag, and release the database transaction before
// streaming and optional compression. This package owns ONLY the temporary
// file lifecycle — creation, access control, size bounds, and cleanup — so the
// export service (internal/translations) and the HTTP layer
// (internal/api/translationapi) can share one audited implementation instead
// of each growing their own temp-file handling.
//
// # Access control
//
// Every snapshot file is created inside a private root directory with mode
// 0700 and with file mode 0600, so snapshot payloads are never world-readable
// regardless of the process umask. The manager refuses to operate on a root
// that is a symlink or that cannot be held at 0700.
//
// # Bounds
//
// "Bounded" means configurable, enforced size limits (SEC-004), not an
// unbounded spill to disk. Three independent limits are enforced on every
// write, before the bytes reach the disk:
//
//   - Bounds.MaxFileBytes caps one snapshot file;
//   - Bounds.MaxTotalBytes caps the aggregate bytes of all live files
//     (temporary-storage limit);
//   - Bounds.MaxOpenFiles caps the number of concurrently live files.
//
// A write that would cross a limit fails with a typed error and writes
// nothing, so a payload that exceeds the configured bounds is rejected rather
// than silently truncated.
//
// # Cleanup
//
// File.Cleanup is idempotent and releases the file's open-slot and
// aggregate-byte reservations exactly once. Callers must invoke it on every
// path — success, error, and client disconnect — so abandoned materializations
// never leak disk or reservations. Manager.Close prevents new files, for
// orderly shutdown.
//
// The package is standard-library only (ADR-0002). All exported methods are
// safe for concurrent use; one mutex (the manager's) guards every mutable
// field, so there is no lock-ordering hazard. A single File is written by one
// goroutine at a time (one export materialization); the manager mutex only
// serializes the cross-file aggregate counters.
package snapshotfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Sentinel errors classify bound and lifecycle violations so callers can map
// them to contract responses without string matching.
var (
	// ErrFileTooLarge reports a write that would exceed Bounds.MaxFileBytes.
	ErrFileTooLarge = errors.New("snapshot file exceeds the configured per-file byte limit")
	// ErrStorageExceeded reports a write that would exceed Bounds.MaxTotalBytes.
	ErrStorageExceeded = errors.New("snapshot temporary storage exceeds the configured aggregate byte limit")
	// ErrTooManyOpenFiles reports a Create beyond Bounds.MaxOpenFiles.
	ErrTooManyOpenFiles = errors.New("snapshot temporary files exceed the configured open-file limit")
	// ErrCleaned reports use of a file after Cleanup.
	ErrCleaned = errors.New("snapshot file has been cleaned up")
	// ErrManagerClosed reports Create on a closed Manager.
	ErrManagerClosed = errors.New("snapshot file manager is closed")
	// ErrNotSealed reports Open before Seal.
	ErrNotSealed = errors.New("snapshot file is still open for writing; seal it before reading")
	// ErrSealed reports Write after Seal.
	ErrSealed = errors.New("snapshot file is sealed and no longer accepts writes")
)

// Default bounds for the production manager. They are deliberately generous —
// a single export may legitimately reach hundreds of MiB — while still
// bounding temporary storage so a fleet of slow clients cannot exhaust disk.
const (
	DefaultMaxFileBytes  int64 = 256 << 20 // 256 MiB per snapshot file
	DefaultMaxTotalBytes int64 = 1 << 30   // 1 GiB aggregate across live files
	DefaultMaxOpenFiles        = 64        // concurrent live snapshot files
)

// DefaultBounds returns the production default temporary-storage limits.
func DefaultBounds() Bounds {
	return Bounds{
		MaxFileBytes:  DefaultMaxFileBytes,
		MaxTotalBytes: DefaultMaxTotalBytes,
		MaxOpenFiles:  DefaultMaxOpenFiles,
	}
}

// Bounds configures the enforced temporary-storage limits. A zero or negative
// field selects the corresponding DefaultBounds value, so a partial Bounds
// struct only overrides what it sets.
type Bounds struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxOpenFiles  int
}

func (b Bounds) withDefaults() Bounds {
	defaults := DefaultBounds()
	if b.MaxFileBytes <= 0 {
		b.MaxFileBytes = defaults.MaxFileBytes
	}
	if b.MaxTotalBytes <= 0 {
		b.MaxTotalBytes = defaults.MaxTotalBytes
	}
	if b.MaxOpenFiles <= 0 {
		b.MaxOpenFiles = defaults.MaxOpenFiles
	}
	return b
}

// Manager owns one private root directory and enforces the configured bounds
// across every file it creates. The zero value is not usable; construct one
// with NewManager. All methods are safe for concurrent use.
type Manager struct {
	dir    string
	bounds Bounds

	// mu guards every mutable field of the manager and of every File it
	// created (open, total, closed, and each file's size/sealed/cleaned), so
	// there is exactly one lock and no ordering hazard.
	mu     sync.Mutex
	open   int
	total  int64
	closed bool
}

// NewManager returns a Manager rooted at dir, creating the directory with
// mode 0700 when absent and tightening it to 0700 when present. dir must not
// be a symlink or a non-directory; a root that cannot be held private is a
// hard error because snapshot payloads must never be world-readable.
func NewManager(dir string, bounds Bounds) (*Manager, error) {
	if dir == "" {
		return nil, errors.New("snapshotfile: manager requires a root directory")
	}
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("snapshotfile: create root directory: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("snapshotfile: stat root directory: %w", err)
	case info.Mode()&os.ModeSymlink != 0:
		return nil, fmt.Errorf("snapshotfile: root directory %q must not be a symlink", dir)
	case !info.IsDir():
		return nil, fmt.Errorf("snapshotfile: root %q is not a directory", dir)
	}
	// Enforce the private mode even when the directory already existed with a
	// looser one; a world-readable snapshot root violates API-003.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("snapshotfile: set root directory mode: %w", err)
	}
	return &Manager{dir: dir, bounds: bounds.withDefaults()}, nil
}

// DefaultManager returns a Manager in an i18n-snapshots subdirectory of the
// OS temporary directory with DefaultBounds. It is the production default when
// no explicit manager is injected.
func DefaultManager() (*Manager, error) {
	return NewManager(filepath.Join(os.TempDir(), "i18n-snapshots"), DefaultBounds())
}

// Dir returns the manager's private root directory.
func (m *Manager) Dir() string { return m.dir }

// Bounds returns the enforced limits (after defaulting).
func (m *Manager) Bounds() Bounds { return m.bounds }

// LiveFiles reports the number of currently live (not cleaned) files.
func (m *Manager) LiveFiles() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.open
}

// LiveBytes reports the aggregate reserved bytes of all live files.
func (m *Manager) LiveBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

// Create reserves an open-file slot and creates a new mode-0600 snapshot file
// in the manager's private root. The file counts against MaxOpenFiles and its
// writes count against MaxFileBytes and MaxTotalBytes until Cleanup.
func (m *Manager) Create() (*File, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	if m.open >= m.bounds.MaxOpenFiles {
		m.mu.Unlock()
		return nil, ErrTooManyOpenFiles
	}
	m.open++
	m.mu.Unlock()

	handle, err := os.CreateTemp(m.dir, "snapshot-*.tmp")
	if err != nil {
		m.releaseSlot(0)
		return nil, fmt.Errorf("snapshotfile: create temp file: %w", err)
	}
	// CreateTemp honors the umask; force 0600 so the payload is never
	// group- or world-readable even under a permissive umask.
	if err := handle.Chmod(0o600); err != nil {
		_ = handle.Close()
		_ = os.Remove(handle.Name())
		m.releaseSlot(0)
		return nil, fmt.Errorf("snapshotfile: set temp file mode: %w", err)
	}
	return &File{manager: m, handle: handle, path: handle.Name()}, nil
}

// releaseSlot returns one open-file slot and the given bytes to the manager.
func (m *Manager) releaseSlot(bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.open--
	m.total -= bytes
}

// Close prevents new Create calls (orderly shutdown). Live files are NOT
// removed here — each File's owner remains responsible for its Cleanup — but
// no new materialization can start.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

// File is one materialized snapshot temporary file. It moves through a strict
// lifecycle: Create (writing) -> Seal (flush + close the write handle) -> Open
// (stream a read handle) -> Cleanup (remove + release reservations). Every
// mutable field is guarded by the manager's mutex. Cleanup is safe to call on
// any path and is idempotent.
type File struct {
	manager *Manager
	path    string

	// Guarded by manager.mu.
	handle  *os.File
	size    int64
	sealed  bool
	cleaned bool
}

// Path returns the file's absolute path inside the manager's private root.
func (f *File) Path() string { return f.path }

// Size returns the bytes written so far (reserved against the bounds).
func (f *File) Size() int64 {
	f.manager.mu.Lock()
	defer f.manager.mu.Unlock()
	return f.size
}

// Write appends p to the snapshot file, enforcing the per-file and aggregate
// bounds BEFORE any byte reaches the disk. A write that would cross a limit
// fails with a typed error and writes nothing. On an underlying write error the
// reservation is retained and released by Cleanup, so the aggregate never
// leaks.
func (f *File) Write(p []byte) (int, error) {
	m := f.manager
	m.mu.Lock()
	if f.cleaned {
		m.mu.Unlock()
		return 0, ErrCleaned
	}
	if f.sealed {
		m.mu.Unlock()
		return 0, ErrSealed
	}
	if f.size+int64(len(p)) > m.bounds.MaxFileBytes {
		m.mu.Unlock()
		return 0, fmt.Errorf("%w: %d bytes would exceed %d", ErrFileTooLarge, f.size+int64(len(p)), m.bounds.MaxFileBytes)
	}
	if m.total+int64(len(p)) > m.bounds.MaxTotalBytes {
		m.mu.Unlock()
		return 0, fmt.Errorf("%w: %d bytes would exceed %d", ErrStorageExceeded, m.total+int64(len(p)), m.bounds.MaxTotalBytes)
	}
	f.size += int64(len(p))
	m.total += int64(len(p))
	handle := f.handle
	m.mu.Unlock()

	if handle == nil {
		return 0, errors.New("snapshotfile: write handle is closed")
	}
	return handle.Write(p)
}

// Seal closes the write handle. It must be called after materialization and
// before Open; it is idempotent.
//
// Seal deliberately does NOT fsync (P3-002 round-1 perf MAJOR F1): the file is
// read back on the same host through the page cache — coherent after close()
// alone — and is deleted seconds later, so an fsync buys no durability and
// cost ~16.5 ms of pure sync tax per export (measured at 32 MiB), scaling
// linearly with payload size and paid by every export including HEAD and tiny
// ones. close() is sufficient for read-after-write coherence here.
func (f *File) Seal() error {
	m := f.manager
	m.mu.Lock()
	if f.cleaned {
		m.mu.Unlock()
		return ErrCleaned
	}
	if f.sealed {
		m.mu.Unlock()
		return nil
	}
	f.sealed = true
	handle := f.handle
	f.handle = nil
	m.mu.Unlock()

	if handle == nil {
		return nil
	}
	if err := handle.Close(); err != nil {
		return fmt.Errorf("snapshotfile: close write handle: %w", err)
	}
	return nil
}

// Open returns a fresh read handle positioned at the start of the sealed
// file. The caller must close the returned handle after streaming and before
// Cleanup. Open fails with ErrNotSealed while the file is still open for
// writing.
func (f *File) Open() (io.ReadCloser, error) {
	m := f.manager
	m.mu.Lock()
	if f.cleaned {
		m.mu.Unlock()
		return nil, ErrCleaned
	}
	if !f.sealed {
		m.mu.Unlock()
		return nil, ErrNotSealed
	}
	m.mu.Unlock()
	handle, err := os.Open(f.path)
	if err != nil {
		return nil, fmt.Errorf("snapshotfile: open for reading: %w", err)
	}
	return handle, nil
}

// Cleanup closes the write handle when still open, removes the file, and
// releases the open-slot and aggregate-byte reservations exactly once. It is
// idempotent and safe on success, error, and client-disconnect paths.
func (f *File) Cleanup() error {
	m := f.manager
	m.mu.Lock()
	if f.cleaned {
		m.mu.Unlock()
		return nil
	}
	f.cleaned = true
	handle := f.handle
	f.handle = nil
	size := f.size
	m.mu.Unlock()

	var err error
	if handle != nil {
		if closeErr := handle.Close(); closeErr != nil {
			err = fmt.Errorf("snapshotfile: close write handle: %w", closeErr)
		}
	}
	if removeErr := os.Remove(f.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		err = errors.Join(err, fmt.Errorf("snapshotfile: remove: %w", removeErr))
	}
	m.releaseSlot(size)
	return err
}
