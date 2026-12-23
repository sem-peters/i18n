package composite

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxNDJSONRecordBytes = 16 << 20

type artifactDescriptor struct {
	Path    string
	SHA256  string
	Bytes   int64
	Role    string
	Backend string
	Format  string
}

type verifiedArtifact struct {
	descriptor   artifactDescriptor
	absolutePath string
	relativePath string
	actualSHA256 string
	actualBytes  int64
}

func readExplicitJSONFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open JSON evidence %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat JSON evidence %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("JSON evidence %q is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read JSON evidence %q: %w", path, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("JSON evidence %q exceeds %d bytes", path, limit)
	}
	if info.Size() != int64(len(data)) {
		return nil, fmt.Errorf("JSON evidence %q changed while being read", path)
	}
	return data, nil
}

func (v *validator) parseArtifactDescriptor(raw map[string]any, path string) (artifactDescriptor, bool) {
	var descriptor artifactDescriptor
	valid := true
	descriptor.Path = v.requiredStringValue(raw, "path", field(path, "path"))
	descriptor.SHA256 = v.requiredStringValue(raw, "sha256", field(path, "sha256"))
	bytes, ok := v.requiredInt64(raw, "bytes", field(path, "bytes"))
	if ok {
		if bytes < 0 {
			v.addBlocker(StatusFail, "field_invalid", field(path, "bytes"), "artifact byte count cannot be negative", "nonnegative integer", bytes)
			valid = false
		}
		descriptor.Bytes = bytes
	} else {
		valid = false
	}
	if descriptor.Path == "" {
		v.addBlocker(StatusFail, "field_invalid", field(path, "path"), "artifact path must not be empty", "nonempty path", descriptor.Path)
		valid = false
	}
	if !validSHA256(descriptor.SHA256) {
		v.addBlocker(StatusFail, "invalid_sha256", field(path, "sha256"), "artifact SHA-256 must be 64 lowercase hexadecimal characters", "64 lowercase hex characters", descriptor.SHA256)
		valid = false
	}
	for _, key := range []string{"role", "backend", "format"} {
		if value, present := raw[key]; present {
			text, ok := value.(string)
			if !ok {
				v.addBlocker(StatusFail, "field_invalid", field(path, key), "artifact metadata must be a string", "string", value)
				valid = false
				continue
			}
			switch key {
			case "role":
				descriptor.Role = text
			case "backend":
				descriptor.Backend = text
			case "format":
				descriptor.Format = text
			}
		}
	}
	return descriptor, valid
}

func (v *validator) verifyArtifact(descriptor artifactDescriptor, path string) (*verifiedArtifact, bool) {
	if !v.rootReady {
		return nil, false
	}
	resolved, err := v.resolveExistingFile(descriptor.Path)
	if err != nil {
		var pathErr *evidencePathError
		if errors.As(err, &pathErr) {
			v.addFileBlocker(pathErr.status, pathErr.code, field(path, "path"), descriptor.Path, pathErr.Error(), "regular file inside evidence root", descriptor.Path)
		} else {
			v.addFileBlocker(StatusNotEvaluated, "artifact_read_failed", field(path, "path"), descriptor.Path, err.Error(), nil, nil)
		}
		return nil, false
	}
	if cached, present := v.artifacts[resolved.relativePath]; present {
		valid := true
		if cached.actualSHA256 != descriptor.SHA256 {
			v.addFileBlocker(StatusFail, "artifact_sha256_mismatch", field(path, "sha256"), resolved.relativePath, "artifact content does not match the descriptor SHA-256 (stale or tampered evidence)", descriptor.SHA256, cached.actualSHA256)
			valid = false
		}
		if cached.actualBytes != descriptor.Bytes {
			v.addFileBlocker(StatusFail, "artifact_bytes_mismatch", field(path, "bytes"), resolved.relativePath, "artifact content does not match the descriptor byte count", descriptor.Bytes, cached.actualBytes)
			valid = false
		}
		if !valid {
			return cached, false
		}
		copy := *cached
		copy.descriptor = descriptor
		return &copy, true
	}

	actualSHA, actualBytes, err := hashRegularFile(resolved.absolutePath)
	if err != nil {
		status := StatusNotEvaluated
		code := "artifact_read_failed"
		if errors.Is(err, os.ErrNotExist) {
			code = "artifact_missing"
		}
		v.addFileBlocker(status, code, field(path, "path"), resolved.relativePath, err.Error(), nil, nil)
		return nil, false
	}
	artifact := &verifiedArtifact{
		descriptor: descriptor, absolutePath: resolved.absolutePath, relativePath: resolved.relativePath,
		actualSHA256: actualSHA, actualBytes: actualBytes,
	}
	v.artifacts[resolved.relativePath] = artifact
	valid := true
	if actualSHA != descriptor.SHA256 {
		v.addFileBlocker(StatusFail, "artifact_sha256_mismatch", field(path, "sha256"), resolved.relativePath, "artifact content does not match the descriptor SHA-256 (stale or tampered evidence)", descriptor.SHA256, actualSHA)
		valid = false
	}
	if actualBytes != descriptor.Bytes {
		v.addFileBlocker(StatusFail, "artifact_bytes_mismatch", field(path, "bytes"), resolved.relativePath, "artifact content does not match the descriptor byte count", descriptor.Bytes, actualBytes)
		valid = false
	}
	return artifact, valid
}

type resolvedEvidenceFile struct {
	absolutePath string
	relativePath string
}

type evidencePathError struct {
	status string
	code   string
	err    error
}

func (e *evidencePathError) Error() string { return e.err.Error() }
func (e *evidencePathError) Unwrap() error { return e.err }

func (v *validator) resolveExistingFile(path string) (resolvedEvidenceFile, error) {
	var resolved resolvedEvidenceFile
	if strings.TrimSpace(path) == "" || strings.IndexByte(path, 0) >= 0 {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_path_invalid", err: fmt.Errorf("evidence path is empty or contains NUL")}
	}
	candidate := filepath.Clean(filepath.FromSlash(path))
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(v.rootReal, candidate)
	}
	candidate, err := filepath.Abs(candidate)
	if err != nil {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_path_invalid", err: err}
	}
	if !pathWithin(v.rootReal, candidate) {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_path_outside_root", err: fmt.Errorf("evidence path %q escapes the evidence root", path)}
	}
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		status := StatusNotEvaluated
		code := "artifact_missing"
		if !errors.Is(err, os.ErrNotExist) {
			status = StatusFail
			code = "artifact_path_invalid"
		}
		return resolved, &evidencePathError{status: status, code: code, err: fmt.Errorf("resolve evidence path %q: %w", path, err)}
	}
	if !pathWithin(v.rootReal, real) {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_path_outside_root", err: fmt.Errorf("evidence path %q resolves outside the evidence root", path)}
	}
	before, err := os.Stat(real)
	if err != nil {
		return resolved, &evidencePathError{status: StatusNotEvaluated, code: "artifact_missing", err: err}
	}
	if !before.Mode().IsRegular() {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_not_regular", err: fmt.Errorf("evidence path %q is not a regular file", path)}
	}
	file, err := os.Open(real)
	if err != nil {
		return resolved, &evidencePathError{status: StatusNotEvaluated, code: "artifact_read_failed", err: err}
	}
	opened, statErr := file.Stat()
	closeErr := file.Close()
	if statErr != nil || closeErr != nil {
		return resolved, &evidencePathError{status: StatusNotEvaluated, code: "artifact_read_failed", err: errors.Join(statErr, closeErr)}
	}
	if !os.SameFile(before, opened) || !opened.Mode().IsRegular() {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_changed_during_validation", err: fmt.Errorf("evidence path %q changed while being opened", path)}
	}
	relative, err := filepath.Rel(v.rootReal, real)
	if err != nil {
		return resolved, &evidencePathError{status: StatusFail, code: "artifact_path_invalid", err: err}
	}
	resolved.absolutePath = filepath.Clean(real)
	resolved.relativePath = filepath.ToSlash(relative)
	return resolved, nil
}

func pathWithin(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(relative) {
		return false
	}
	return relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func hashRegularFile(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	before, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	if !before.Mode().IsRegular() {
		return "", 0, fmt.Errorf("artifact %q is not a regular file", path)
	}
	hash := sha256.New()
	written, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	after, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() || written != after.Size() {
		return "", 0, fmt.Errorf("artifact %q changed while being hashed", path)
	}
	return hex.EncodeToString(hash.Sum(nil)), written, nil
}

func (v *validator) readVerifiedJSON(artifact *verifiedArtifact, path string) (map[string]any, bool) {
	data, err := readExplicitJSONFile(artifact.absolutePath, maxJSONEvidenceBytes)
	if err != nil {
		v.addFileBlocker(StatusNotEvaluated, "artifact_read_failed", path, artifact.relativePath, err.Error(), nil, nil)
		return nil, false
	}
	digest := sha256.Sum256(data)
	actualSHA := hex.EncodeToString(digest[:])
	if actualSHA != artifact.actualSHA256 || int64(len(data)) != artifact.actualBytes {
		v.addFileBlocker(StatusFail, "artifact_changed_during_validation", path, artifact.relativePath, "artifact changed after its initial hash verification", artifact.actualSHA256, actualSHA)
		return nil, false
	}
	object, err := decodeObject(data)
	if err != nil {
		v.addFileBlocker(StatusFail, "artifact_json_invalid", path, artifact.relativePath, fmt.Sprintf("parse artifact JSON: %v", err), nil, nil)
		return nil, false
	}
	return object, true
}

type countingWriter struct{ count int64 }

func (w *countingWriter) Write(data []byte) (int, error) {
	w.count += int64(len(data))
	return len(data), nil
}

// scanNDJSON streams one artifact, parses every record, and rehashes the exact
// bytes. The callback can reject a record without causing later records to be
// trusted; scanning continues so file changes are still detected.
func (v *validator) scanNDJSON(artifact *verifiedArtifact, path string, visit func(map[string]any, int) bool) (uint64, bool) {
	file, err := os.Open(artifact.absolutePath)
	if err != nil {
		v.addFileBlocker(StatusNotEvaluated, "artifact_read_failed", path, artifact.relativePath, err.Error(), nil, nil)
		return 0, false
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	counter := &countingWriter{}
	reader := io.TeeReader(file, io.MultiWriter(hash, counter))
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxNDJSONRecordBytes)
	valid := true
	var records uint64
	for scanner.Scan() {
		index := int(records)
		records++
		line := scanner.Bytes()
		value, err := decodeJSON(line)
		if err != nil {
			v.addFileBlocker(StatusFail, "artifact_json_invalid", indexField(path, index), artifact.relativePath, fmt.Sprintf("parse NDJSON record: %v", err), nil, nil)
			valid = false
			continue
		}
		object, ok := value.(map[string]any)
		if !ok {
			v.addFileBlocker(StatusFail, "artifact_json_invalid", indexField(path, index), artifact.relativePath, "NDJSON record must be an object", "object", value)
			valid = false
			continue
		}
		if !visit(object, index) {
			valid = false
		}
	}
	if err := scanner.Err(); err != nil {
		v.addFileBlocker(StatusFail, "artifact_json_invalid", path, artifact.relativePath, fmt.Sprintf("read NDJSON artifact: %v", err), nil, nil)
		valid = false
	}
	actualSHA := hex.EncodeToString(hash.Sum(nil))
	if actualSHA != artifact.actualSHA256 || counter.count != artifact.actualBytes {
		v.addFileBlocker(StatusFail, "artifact_changed_during_validation", path, artifact.relativePath, "NDJSON artifact changed after its initial hash verification", artifact.actualSHA256, actualSHA)
		valid = false
	}
	return records, valid
}
