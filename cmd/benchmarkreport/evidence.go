package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type fileEvidence struct {
	Path         string `json:"path"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	Bytes        int64  `json:"bytes"`
	SHA256       string `json:"sha256"`
	Role         string `json:"role,omitempty"`
	Backend      string `json:"backend,omitempty"`
}

func readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read raw evidence %q: %w", path, err)
	}
	return data, nil
}

func resolveEvidencePath(path, baseDir string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("evidence path must not be empty")
	}
	resolved := path
	if !filepath.IsAbs(resolved) && baseDir != "" {
		resolved = filepath.Join(baseDir, resolved)
	}
	absolute, err := filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve evidence path %q: %w", path, err)
	}
	return filepath.Clean(absolute), nil
}

func readFileResolved(path, baseDir string) ([]byte, error) {
	resolved, err := resolveEvidencePath(path, baseDir)
	if err != nil {
		return nil, err
	}
	return readFile(resolved)
}

func makeFileEvidence(path, baseDir, role, backend string, data []byte) (fileEvidence, error) {
	resolved, err := resolveEvidencePath(path, baseDir)
	if err != nil {
		return fileEvidence{}, err
	}
	if data == nil {
		data, err = readFile(resolved)
		if err != nil {
			return fileEvidence{}, err
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fileEvidence{}, fmt.Errorf("stat raw evidence %q: %w", resolved, err)
	}
	if !info.Mode().IsRegular() {
		return fileEvidence{}, fmt.Errorf("raw evidence %q is not a regular file", resolved)
	}
	if info.Size() != int64(len(data)) {
		return fileEvidence{}, fmt.Errorf("raw evidence %q changed while being hashed", resolved)
	}
	digest := sha256.Sum256(data)
	return fileEvidence{
		Path: redactText(path), ResolvedPath: redactText(resolved), Bytes: info.Size(),
		SHA256: hex.EncodeToString(digest[:]), Role: role, Backend: backend,
	}, nil
}

func collectArtifacts(root map[string]any, nativeReportPath string) ([]fileEvidence, error) {
	baseDir := filepath.Dir(nativeReportPath)
	byPath := map[string]fileEvidence{}
	var walk func(any) error
	walk = func(value any) error {
		switch typed := value.(type) {
		case map[string]any:
			path, hasPath := typed["path"].(string)
			expectedHash, hasHash := typed["sha256"].(string)
			expectedBytes, hasBytes := intValue(typed, "bytes")
			if hasPath && hasHash && hasBytes {
				evidence, err := makeFileEvidence(path, baseDir, "native-artifact", "", nil)
				if err != nil {
					return err
				}
				if evidence.SHA256 != expectedHash {
					return fmt.Errorf("raw artifact %q SHA-256 %s does not match native report %s", path, evidence.SHA256, expectedHash)
				}
				if evidence.Bytes != expectedBytes {
					return fmt.Errorf("raw artifact %q byte count %d does not match native report %d", path, evidence.Bytes, expectedBytes)
				}
				byPath[evidence.ResolvedPath] = evidence
			}
			for _, child := range typed {
				if err := walk(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range typed {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(byPath))
	for path := range byPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	artifacts := make([]fileEvidence, 0, len(paths))
	for _, path := range paths {
		artifacts = append(artifacts, byPath[path])
	}
	return artifacts, nil
}
