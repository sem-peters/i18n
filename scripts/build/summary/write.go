package summary

import (
	"fmt"
	"os"
	"path/filepath"
)

type summaryWriteOperations struct {
	rename func(oldPath, newPath string) error
}

// WriteFile validates and atomically publishes one complete newline-terminated
// envelope. The temporary file is created beside the destination so rename does
// not cross filesystems, and its mode is 0600 regardless of any previous file.
func WriteFile(path string, envelope Envelope) error {
	return writeFile(path, envelope, summaryWriteOperations{rename: os.Rename})
}

func writeFile(path string, envelope Envelope, operations summaryWriteOperations) (returnErr error) {
	if path == "" {
		return fmt.Errorf("verification summary path is required")
	}
	if operations.rename == nil {
		return fmt.Errorf("verification summary rename operation is required")
	}
	data, err := Marshal(envelope)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return fmt.Errorf("create verification summary directory: %w", err)
	}
	if err := checkSummaryReplacementTarget(path); err != nil {
		return err
	}

	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary verification summary: %w", err)
	}
	temporaryPath := temporary.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = temporary.Close()
		}
		if returnErr != nil && !renamed {
			_ = os.Remove(temporaryPath)
		}
	}()

	if err := temporary.Chmod(0o600); err != nil {
		return fmt.Errorf("set temporary verification summary permissions: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		return fmt.Errorf("write temporary verification summary: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("sync temporary verification summary: %w", err)
	}
	information, err := temporary.Stat()
	if err != nil {
		return fmt.Errorf("verify temporary verification summary: %w", err)
	}
	if !information.Mode().IsRegular() || information.Mode().Perm() != 0o600 {
		return fmt.Errorf("temporary verification summary mode = %04o, want regular file mode 0600", information.Mode().Perm())
	}
	if err := temporary.Close(); err != nil {
		closed = true
		return fmt.Errorf("close temporary verification summary: %w", err)
	}
	closed = true

	// Recheck immediately before replacement. In particular, never follow a
	// pre-existing symlink or replace a directory, socket, or other nonregular
	// target. rename replaces the directory entry rather than writing through it.
	if err := checkSummaryReplacementTarget(path); err != nil {
		return err
	}
	if err := operations.rename(temporaryPath, path); err != nil {
		return fmt.Errorf("atomically replace verification summary: %w", err)
	}
	renamed = true

	information, err = os.Lstat(path)
	if err != nil {
		return fmt.Errorf("verify published verification summary: %w", err)
	}
	if information.Mode()&os.ModeSymlink != 0 || !information.Mode().IsRegular() {
		return fmt.Errorf("published verification summary is not a regular file")
	}
	if information.Mode().Perm() != 0o600 {
		return fmt.Errorf("published verification summary mode = %04o, want 0600", information.Mode().Perm())
	}
	return nil
}

func checkSummaryReplacementTarget(path string) error {
	information, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect verification summary destination: %w", err)
	}
	if information.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to replace verification summary symlink %q", path)
	}
	if !information.Mode().IsRegular() {
		return fmt.Errorf("refusing to replace nonregular verification summary %q", path)
	}
	return nil
}
