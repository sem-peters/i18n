package config

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
)

// maxSecretFileBytes bounds secret file reads (ADR-0003): at most 64 KiB.
const maxSecretFileBytes = 64 * 1024

// secretInput tracks the scalar and secret-file forms of one secret-capable
// configuration key across the YAML and environment layers. Empty strings
// mean unset, so a form counts as specified only when it is non-empty.
type secretInput struct {
	yamlScalar string
	yamlFile   string
	envScalar  string
	envFile    string
}

// specified reports whether any form of the secret was provided.
func (s *secretInput) specified() bool {
	return s.yamlScalar != "" || s.yamlFile != "" || s.envScalar != "" || s.envFile != ""
}

// resolve applies the ADR-0003 layer-4 rule for one secret key:
//
//   - Specifying both the scalar and the file form at the same layer (both in
//     YAML, or both in the environment) is a startup error; a file reference
//     is not permission to merge two different secrets.
//   - Within each form the environment layer overrides the YAML layer.
//   - A file reference from either layer replaces the scalar value from
//     either layer, because the secret-file value is the highest layer.
//
// It returns the resolved secret value and the path of the file it was read
// from (empty when no file reference was used).
func (s *secretInput) resolve(key string) (value, fileUsed string, err error) {
	if s.yamlScalar != "" && s.yamlFile != "" {
		return "", "", newError(CodeMutuallyExclusive, key,
			"specify either the scalar value or the ...File property in YAML, not both")
	}
	if s.envScalar != "" && s.envFile != "" {
		return "", "", newError(CodeMutuallyExclusive, key,
			"specify either the scalar environment variable or its ..._FILE form, not both")
	}
	scalar := s.yamlScalar
	if s.envScalar != "" {
		scalar = s.envScalar
	}
	file := s.yamlFile
	if s.envFile != "" {
		file = s.envFile
	}
	if file == "" {
		return scalar, "", nil
	}
	content, err := readSecretFile(key, file)
	if err != nil {
		return "", "", err
	}
	return content, file, nil
}

// readSecretFile reads one secret file under the ADR-0003 rules: it must be a
// regular file, must not be a symlink, and must have mode 0600 or stricter on
// POSIX. At most 64 KiB are read, one trailing LF and an optional preceding
// CR are removed, and embedded NUL bytes are rejected. Errors name the file
// and the reason but never echo its contents.
//
// The Lstat-then-Open sequence has a small time-of-check/time-of-use window;
// it is acceptable for a startup-time read by the process owner and can be
// hardened with O_NOFOLLOW-style opens if the threat model ever requires it.
func readSecretFile(key, path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", newError(CodeSecretFile, key, "cannot stat secret file %q: %v", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", newError(CodeSecretFile, key, "secret file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return "", newError(CodeSecretFile, key, "secret file %q must be a regular file", path)
	}
	if runtime.GOOS != "windows" {
		// 0600 or stricter: only the owner read/write bits may be set, so
		// group/other access and owner execute are all rejected.
		if perm := info.Mode().Perm(); perm&^0o600 != 0 {
			return "", newError(CodeSecretFile, key,
				"secret file %q has mode %04o; mode 0600 or stricter is required", path, perm)
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return "", newError(CodeSecretFile, key, "cannot open secret file %q: %v", path, err)
	}
	defer file.Close()

	// Read into a fixed-size buffer of limit+1 bytes: one byte beyond the
	// limit detects oversized files without geometric buffer growth.
	buffer := make([]byte, maxSecretFileBytes+1)
	n, err := io.ReadFull(file, buffer)
	switch {
	case err == nil:
		// The buffer filled completely: the file holds at least limit+1 bytes.
		return "", newError(CodeSecretFile, key,
			"secret file %q exceeds the %d byte limit", path, maxSecretFileBytes)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		// Fewer bytes than the buffer holds: n is the complete file content.
	default:
		return "", newError(CodeSecretFile, key, "cannot read secret file %q: %v", path, err)
	}
	data := buffer[:n]
	if bytes.IndexByte(data, 0) >= 0 {
		return "", newError(CodeSecretFile, key, "secret file %q contains a NUL byte", path)
	}
	// Remove one trailing LF and an optional preceding CR (ADR-0003).
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
		if len(data) > 0 && data[len(data)-1] == '\r' {
			data = data[:len(data)-1]
		}
	}
	return string(data), nil
}
