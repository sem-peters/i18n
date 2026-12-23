package snapshotfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestCreateWriteSealReadCleanup proves the happy-path lifecycle: a file is
// created private, written within bounds, sealed, streamed back byte-exact,
// and cleaned up with its reservations released.
func TestCreateWriteSealReadCleanup(t *testing.T) {
	dir := t.TempDir()
	manager, err := NewManager(filepath.Join(dir, "snap"), Bounds{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxOpenFiles: 4})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	file, err := manager.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	payload := strings.Repeat("hello snapshot ", 10)
	if _, err := file.Write([]byte(payload)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if file.Size() != int64(len(payload)) {
		t.Fatalf("Size = %d, want %d", file.Size(), len(payload))
	}
	if err := file.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	reader, err := file.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	back, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close reader: %v", err)
	}
	if string(back) != payload {
		t.Fatalf("read back %d bytes, want the exact %d written", len(back), len(payload))
	}
	if err := file.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(file.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still exists after Cleanup: %v", err)
	}
	if manager.LiveFiles() != 0 || manager.LiveBytes() != 0 {
		t.Fatalf("reservations not released: live files %d bytes %d", manager.LiveFiles(), manager.LiveBytes())
	}
}

// TestAccessControl proves the API-003 access-control rule: the root directory
// is 0700 and every snapshot file is 0600, never world-readable, even when the
// preexisting directory had a looser mode.
func TestAccessControl(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "snap")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatalf("chmod loose: %v", err)
	}
	manager, err := NewManager(root, Bounds{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("root mode = %o, want 0700 (tightened from 0777)", got)
	}
	file, err := manager.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = file.Cleanup() }()
	fileInfo, err := os.Stat(file.Path())
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("file mode = %o, want 0600 (not world-readable)", got)
	}
	if filepath.Dir(file.Path()) != root {
		t.Fatalf("file %q not created inside the private root %q", file.Path(), root)
	}
}

// TestNewManagerRejectsSymlink proves the manager refuses a symlink root so a
// snapshot payload cannot be redirected into a world-readable location.
func TestNewManagerRejectsSymlink(t *testing.T) {
	parent := t.TempDir()
	real := filepath.Join(parent, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := NewManager(link, Bounds{}); err == nil {
		t.Fatalf("NewManager accepted a symlink root")
	}
}

// TestMaxFileBytes proves the per-file bound is enforced before the bytes
// reach the disk and that the rejected write leaves the file usable.
func TestMaxFileBytes(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{MaxFileBytes: 8, MaxTotalBytes: 1024, MaxOpenFiles: 4})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	file, err := manager.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = file.Cleanup() }()
	if _, err := file.Write([]byte("12345678")); err != nil {
		t.Fatalf("write at the limit: %v", err)
	}
	if _, err := file.Write([]byte("9")); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("write beyond the limit = %v, want ErrFileTooLarge", err)
	}
	if file.Size() != 8 {
		t.Fatalf("Size = %d after rejected write, want 8 (nothing written)", file.Size())
	}
}

// TestMaxTotalBytes proves the aggregate temporary-storage limit is enforced
// across concurrently live files.
func TestMaxTotalBytes(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{MaxFileBytes: 1024, MaxTotalBytes: 10, MaxOpenFiles: 4})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	first, err := manager.Create()
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	defer func() { _ = first.Cleanup() }()
	second, err := manager.Create()
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	defer func() { _ = second.Cleanup() }()
	if _, err := first.Write([]byte("123456")); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if _, err := second.Write([]byte("12345")); !errors.Is(err, ErrStorageExceeded) {
		t.Fatalf("aggregate write = %v, want ErrStorageExceeded", err)
	}
	// Cleaning up the first file releases its bytes for the second.
	if err := first.Cleanup(); err != nil {
		t.Fatalf("cleanup first: %v", err)
	}
	if _, err := second.Write([]byte("12345")); err != nil {
		t.Fatalf("write after releasing aggregate bytes: %v", err)
	}
}

// TestMaxOpenFiles proves the concurrent-file bound is enforced and released
// by Cleanup.
func TestMaxOpenFiles(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxOpenFiles: 2})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	first, err := manager.Create()
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	second, err := manager.Create()
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if _, err := manager.Create(); !errors.Is(err, ErrTooManyOpenFiles) {
		t.Fatalf("third Create = %v, want ErrTooManyOpenFiles", err)
	}
	if err := first.Cleanup(); err != nil {
		t.Fatalf("cleanup first: %v", err)
	}
	third, err := manager.Create()
	if err != nil {
		t.Fatalf("Create after cleanup = %v, want success", err)
	}
	_ = second.Cleanup()
	_ = third.Cleanup()
}

// TestLifecycleErrors proves the lifecycle guards: Open before Seal, Write
// after Seal, use after Cleanup, and Create on a closed manager all fail with
// typed errors, and Cleanup is idempotent.
func TestLifecycleErrors(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	file, err := manager.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := file.Open(); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("Open before Seal = %v, want ErrNotSealed", err)
	}
	if _, err := file.Write([]byte("data")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := file.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := file.Seal(); err != nil {
		t.Fatalf("second Seal must be idempotent: %v", err)
	}
	if _, err := file.Write([]byte("more")); !errors.Is(err, ErrSealed) {
		t.Fatalf("Write after Seal = %v, want ErrSealed", err)
	}
	if err := file.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if err := file.Cleanup(); err != nil {
		t.Fatalf("second Cleanup must be idempotent: %v", err)
	}
	if _, err := file.Write([]byte("x")); !errors.Is(err, ErrCleaned) {
		t.Fatalf("Write after Cleanup = %v, want ErrCleaned", err)
	}
	if _, err := file.Open(); !errors.Is(err, ErrCleaned) {
		t.Fatalf("Open after Cleanup = %v, want ErrCleaned", err)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := manager.Create(); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Create on closed manager = %v, want ErrManagerClosed", err)
	}
}

// TestBoundsDefaulting proves zero/negative fields fall back to the defaults.
func TestBoundsDefaulting(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{MaxFileBytes: 42})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	bounds := manager.Bounds()
	if bounds.MaxFileBytes != 42 {
		t.Fatalf("MaxFileBytes = %d, want the explicit 42", bounds.MaxFileBytes)
	}
	if bounds.MaxTotalBytes != DefaultMaxTotalBytes || bounds.MaxOpenFiles != DefaultMaxOpenFiles {
		t.Fatalf("defaults not applied: %+v", bounds)
	}
}

// TestConcurrentCreateWriteCleanup proves the manager is safe for concurrent
// use (run under -race) and that the aggregate accounting never leaks.
func TestConcurrentCreateWriteCleanup(t *testing.T) {
	manager, err := NewManager(t.TempDir(), Bounds{MaxFileBytes: 1 << 20, MaxTotalBytes: 1 << 22, MaxOpenFiles: 64})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iteration := 0; iteration < 16; iteration++ {
				file, err := manager.Create()
				if err != nil {
					t.Errorf("Create: %v", err)
					return
				}
				if _, err := file.Write([]byte(strings.Repeat("x", 256))); err != nil {
					t.Errorf("Write: %v", err)
					_ = file.Cleanup()
					return
				}
				if err := file.Seal(); err != nil {
					t.Errorf("Seal: %v", err)
				}
				if err := file.Cleanup(); err != nil {
					t.Errorf("Cleanup: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if manager.LiveFiles() != 0 || manager.LiveBytes() != 0 {
		t.Fatalf("reservations leaked: live files %d bytes %d", manager.LiveFiles(), manager.LiveBytes())
	}
}
