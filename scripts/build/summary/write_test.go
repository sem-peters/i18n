package summary

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtomicallyReplacesPreexisting0644File(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "summary.json")
	oldContents := []byte("old summary contents\n")
	if err := os.WriteFile(path, oldContents, 0o644); err != nil {
		t.Fatalf("write old summary: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod old summary: %v", err)
	}
	oldInformation, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat old summary: %v", err)
	}

	envelope := validWriteFileEnvelope()
	if err := WriteFile(path, envelope); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	assertPublishedSummary(t, path, envelope)
	newInformation, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat new summary: %v", err)
	}
	if os.SameFile(oldInformation, newInformation) {
		t.Fatal("summary was rewritten in place; want atomic replacement by a new file")
	}
	assertDirectoryEntries(t, directory, "summary.json")
}

func TestWriteFileUsesSameDirectoryPrivateTemporaryFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "summary.json")
	envelope := validWriteFileEnvelope()
	expected, err := Marshal(envelope)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	expected = append(expected, '\n')

	operations := summaryWriteOperations{rename: func(oldPath, newPath string) error {
		if filepath.Dir(oldPath) != directory || filepath.Dir(newPath) != directory {
			t.Errorf("rename paths = %q -> %q, want same directory %q", oldPath, newPath, directory)
		}
		information, err := os.Lstat(oldPath)
		if err != nil {
			t.Errorf("stat temporary file: %v", err)
		} else if !information.Mode().IsRegular() || information.Mode().Perm() != 0o600 {
			t.Errorf("temporary mode = %04o, want regular file mode 0600", information.Mode().Perm())
		}
		contents, err := os.ReadFile(oldPath)
		if err != nil {
			t.Errorf("read temporary file: %v", err)
		} else if !bytes.Equal(contents, expected) {
			t.Errorf("temporary bytes differ from validated envelope")
		}
		return os.Rename(oldPath, newPath)
	}}
	if err := writeFile(path, envelope, operations); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	assertPublishedSummary(t, path, envelope)
	assertDirectoryEntries(t, directory, "summary.json")
}

func TestWriteFileRejectsSymlinkWithoutTouchingTarget(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target.json")
	targetContents := []byte("do not replace\n")
	if err := os.WriteFile(target, targetContents, 0o600); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	path := filepath.Join(directory, "summary.json")
	if err := os.Symlink(filepath.Base(target), path); err != nil {
		t.Fatalf("create summary symlink: %v", err)
	}

	err := WriteFile(path, validWriteFileEnvelope())
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("WriteFile error = %v, want symlink rejection", err)
	}
	contents, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read symlink target: %v", readErr)
	}
	if !bytes.Equal(contents, targetContents) {
		t.Fatalf("symlink target changed to %q", contents)
	}
	information, statErr := os.Lstat(path)
	if statErr != nil {
		t.Fatalf("stat summary symlink: %v", statErr)
	}
	if information.Mode()&os.ModeSymlink == 0 {
		t.Fatal("summary symlink was replaced")
	}
	assertDirectoryEntries(t, directory, "summary.json", "target.json")
}

func TestWriteFileRejectsNonregularTarget(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "summary.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create directory target: %v", err)
	}
	err := WriteFile(path, validWriteFileEnvelope())
	if err == nil || !strings.Contains(err.Error(), "nonregular") {
		t.Fatalf("WriteFile error = %v, want nonregular-target rejection", err)
	}
	information, statErr := os.Lstat(path)
	if statErr != nil {
		t.Fatalf("stat directory target: %v", statErr)
	}
	if !information.IsDir() {
		t.Fatal("nonregular target was replaced")
	}
	assertDirectoryEntries(t, directory, "summary.json")
}

func TestWriteFileRenameFailureCleansTemporaryAndPreservesOldFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "summary.json")
	oldContents := []byte("previous known-good summary\n")
	if err := os.WriteFile(path, oldContents, 0o644); err != nil {
		t.Fatalf("write old summary: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod old summary: %v", err)
	}
	operations := summaryWriteOperations{rename: func(_, _ string) error {
		return errors.New("injected rename failure")
	}}

	err := writeFile(path, validWriteFileEnvelope(), operations)
	if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
		t.Fatalf("writeFile error = %v, want injected rename failure", err)
	}
	contents, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read old summary: %v", readErr)
	}
	if !bytes.Equal(contents, oldContents) {
		t.Fatalf("old summary changed after rename failure: %q", contents)
	}
	information, statErr := os.Lstat(path)
	if statErr != nil {
		t.Fatalf("stat old summary: %v", statErr)
	}
	if information.Mode().Perm() != 0o644 {
		t.Fatalf("old summary mode = %04o, want unchanged 0644", information.Mode().Perm())
	}
	assertDirectoryEntries(t, directory, "summary.json")
}

func TestWriteFileValidationFailureDoesNotTouchDestination(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "summary.json")
	oldContents := []byte("known-good\n")
	if err := os.WriteFile(path, oldContents, 0o600); err != nil {
		t.Fatalf("write old summary: %v", err)
	}
	invalid := New(KindE2E, "cli_smoke", StatusPassed)
	invalid.Error = &Failure{Code: "contradictory", Message: "passed status cannot carry an error"}
	if err := WriteFile(path, invalid); err == nil {
		t.Fatal("WriteFile accepted an invalid envelope")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read old summary: %v", err)
	}
	if !bytes.Equal(contents, oldContents) {
		t.Fatalf("invalid envelope changed destination: %q", contents)
	}
	assertDirectoryEntries(t, directory, "summary.json")
}

func validWriteFileEnvelope() Envelope {
	envelope := New(KindE2E, "cli_smoke", StatusPassed)
	envelope.Result = json.RawMessage(`{"executed":true,"evidence":"cli"}`)
	envelope.Backends = []BackendResult{{
		Backend: "cli",
		Status:  StatusPassed,
		Result:  json.RawMessage(`{"real_backend":true,"executed":true}`),
	}}
	return envelope
}

func assertPublishedSummary(t *testing.T, path string, envelope Envelope) {
	t.Helper()
	expected, err := Marshal(envelope)
	if err != nil {
		t.Fatalf("Marshal expected summary: %v", err)
	}
	expected = append(expected, '\n')
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read published summary: %v", err)
	}
	if !bytes.Equal(contents, expected) {
		t.Fatalf("published bytes = %q, want %q", contents, expected)
	}
	information, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat published summary: %v", err)
	}
	if information.Mode()&os.ModeSymlink != 0 || !information.Mode().IsRegular() {
		t.Fatalf("published mode = %v, want regular non-symlink", information.Mode())
	}
	if information.Mode().Perm() != 0o600 {
		t.Fatalf("published mode = %04o, want 0600", information.Mode().Perm())
	}
}

func assertDirectoryEntries(t *testing.T, directory string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read directory: %v", err)
	}
	if len(entries) != len(want) {
		t.Fatalf("directory entries = %d, want %d (%v)", len(entries), len(want), want)
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		seen[entry.Name()] = true
	}
	for _, name := range want {
		if !seen[name] {
			t.Errorf("directory entry %q is missing; entries = %v", name, entries)
		}
	}
}
