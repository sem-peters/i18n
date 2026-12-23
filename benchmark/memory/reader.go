package memory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxMemoryCurrentBytes = 128

// ComponentReading is one reader result. Err represents a missing measurement;
// Bytes is meaningful only when Err is nil.
type ComponentReading struct {
	Component  string
	CgroupPath string
	Bytes      uint64
	Err        error
}

// Reading contains raw per-component results. Readers may return partial
// results together with an error; Sampler preserves them but leaves the total
// missing.
type Reading struct {
	Components []ComponentReading
}

// Reader is the injectable boundary reader used by Sampler.
type Reader interface {
	Read(ctx context.Context, boundaries []Boundary) (Reading, error)
}

// ReaderFunc adapts a function to Reader.
type ReaderFunc func(context.Context, []Boundary) (Reading, error)

// Read calls f. A nil ReaderFunc returns an error rather than panicking.
func (f ReaderFunc) Read(ctx context.Context, boundaries []Boundary) (Reading, error) {
	if f == nil {
		return Reading{}, fmt.Errorf("memory: nil reader function")
	}
	return f(ctx, boundaries)
}

// CgroupReader reads memory.current directly from cgroup v2 directories using
// only the standard library. It resolves symlinks and repeats duplicate/nested
// boundary validation on resolved paths before reading any values.
type CgroupReader struct{}

// NewCgroupReader constructs a direct cgroup v2 reader.
func NewCgroupReader() CgroupReader {
	return CgroupReader{}
}

// Read reads every named boundary. File parse/read failures are returned per
// component so the other raw component remains available; an invalid boundary
// set or context failure is returned as the high-level error.
func (CgroupReader) Read(ctx context.Context, boundaries []Boundary) (Reading, error) {
	if ctx == nil {
		return Reading{}, fmt.Errorf("memory: context is nil")
	}
	if err := validateApplicationDatabaseBoundaries(boundaries); err != nil {
		return Reading{}, err
	}
	if err := ctx.Err(); err != nil {
		return Reading{}, err
	}

	resolved := cloneBoundaries(boundaries)
	for i := range resolved {
		path, err := filepath.EvalSymlinks(resolved[i].CgroupPath)
		if err != nil {
			return Reading{}, fmt.Errorf("memory: resolve %s cgroup %q: %w", resolved[i].Component, resolved[i].CgroupPath, err)
		}
		resolved[i].CgroupPath = path
	}
	if err := validateApplicationDatabaseBoundaries(resolved); err != nil {
		return Reading{}, fmt.Errorf("memory: resolved cgroup boundaries: %w", err)
	}

	reading := Reading{Components: make([]ComponentReading, 0, len(resolved))}
	for _, boundary := range resolved {
		if err := ctx.Err(); err != nil {
			return Reading{}, err
		}
		component := ComponentReading{Component: boundary.Component, CgroupPath: boundary.CgroupPath}
		value, err := readMemoryCurrent(boundary.CgroupPath)
		if err != nil {
			component.Err = fmt.Errorf("read %s: %w", filepath.Join(boundary.CgroupPath, "memory.current"), err)
		} else {
			component.Bytes = value
		}
		reading.Components = append(reading.Components, component)
	}
	return reading, nil
}

func readMemoryCurrent(cgroupPath string) (ret uint64, retErr error) {
	path := filepath.Join(cgroupPath, "memory.current")
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()

	contents, err := io.ReadAll(io.LimitReader(file, maxMemoryCurrentBytes+1))
	if err != nil {
		return 0, err
	}
	if len(contents) > maxMemoryCurrentBytes {
		return 0, fmt.Errorf("memory.current exceeds %d bytes", maxMemoryCurrentBytes)
	}
	text := strings.TrimSpace(string(contents))
	if text == "" {
		return 0, fmt.Errorf("memory.current is empty")
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("memory.current %q is not an unsigned decimal integer", text)
		}
	}
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse memory.current %q: %w", text, err)
	}
	return value, nil
}
