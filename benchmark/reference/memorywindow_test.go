package reference

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sempeters/i18n/benchmark/memory"
)

// fakeCgroup creates a directory whose memory.current file the production
// cgroup reader can read, returning the symlink-resolved path (mirroring
// RunLeg, which resolves boundaries before sampling so sample components and
// collection boundaries are byte-identical).
func fakeCgroup(t *testing.T, parent, name, value string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// TestLoadWindowCollectsEligibleSamples validates the P4-010 load-window
// mechanics against the production memory evaluation: one sample per
// one-second slot aligned to the leg start, actual provenance, both boundary
// components per sample, and an eligible pass evaluation. This is the exact
// code path the reference legs depend on for PERF-004 load memory.
func TestLoadWindowCollectsEligibleSamples(t *testing.T) {
	parent := t.TempDir()
	appPath := fakeCgroup(t, parent, "app", "1000000")
	dbPath := fakeCgroup(t, parent, "db", "2000000")

	boundaries, err := memory.ApplicationDatabaseBoundaries(appPath, dbPath)
	if err != nil {
		t.Fatalf("boundaries: %v", err)
	}
	start := time.Now().UTC()
	ctx := context.Background()
	win := startLoadWindow(ctx, memory.NewCgroupReader(), boundaries, start)

	// Let the window run across four one-second slots.
	time.Sleep(4500 * time.Millisecond)
	collection := win.stop(boundaries, start)

	if len(collection.Samples) < 3 || len(collection.Samples) > 5 {
		t.Fatalf("expected 3-5 one-second samples over a 4.5s window, got %d", len(collection.Samples))
	}
	if collection.ExpectedSamples != len(collection.Samples) {
		t.Fatalf("expected samples %d, want the taken count %d", collection.ExpectedSamples, len(collection.Samples))
	}
	if collection.IntervalNanos != int64(time.Second) {
		t.Fatalf("interval nanos %d, want one second", collection.IntervalNanos)
	}
	if !collection.SamplingStartedAt.Equal(start) || !collection.StartedAt.Equal(start) {
		t.Fatalf("collection start timestamps must equal the leg start")
	}
	for i, sample := range collection.Samples {
		wantSlot := start.Add(time.Duration(i+1) * time.Second)
		if !sample.ScheduledFor.Equal(wantSlot) {
			t.Errorf("sample %d scheduled for %s, want slot %s", i, sample.ScheduledFor, wantSlot)
		}
		if sample.Provenance != memory.ProvenanceActual {
			t.Errorf("sample %d provenance %q, want actual", i, sample.Provenance)
		}
		if len(sample.Components) != 2 {
			t.Errorf("sample %d has %d components, want 2", i, len(sample.Components))
		}
		if sample.TotalBytes == nil || *sample.TotalBytes != 3000000 {
			t.Errorf("sample %d total bytes %v, want 3000000", i, sample.TotalBytes)
		}
	}

	evaluation, err := memory.EvaluateLoad(collection)
	if err != nil {
		t.Fatalf("evaluate load: %v", err)
	}
	if !evaluation.Eligible {
		t.Fatalf("load evaluation not eligible: %v", evaluation.Reasons)
	}
	if evaluation.Status != memory.StatusPass || !evaluation.Passed {
		t.Fatalf("load evaluation status %q passed %v, want pass (3 MB is far below the 3 GiB ceiling)", evaluation.Status, evaluation.Passed)
	}
	if evaluation.P95Bytes == nil || *evaluation.P95Bytes != 3000000 {
		t.Fatalf("p95 bytes %v, want 3000000", evaluation.P95Bytes)
	}
	if evaluation.ActualSamples != len(collection.Samples) || evaluation.InvalidSamples != 0 || evaluation.MissingValues != 0 {
		t.Fatalf("unexpected evidence counters: %+v", evaluation.Evidence)
	}
}

// TestLoadWindowStopBeforeFirstSlot validates the zero-sample window shape
// that a sub-one-second developer dry-run produces: no samples, and the leg's
// explicit not-eligible handling (not a technical error).
func TestLoadWindowStopBeforeFirstSlot(t *testing.T) {
	parent := t.TempDir()
	appPath := fakeCgroup(t, parent, "app", "1000")
	dbPath := fakeCgroup(t, parent, "db", "2000")
	boundaries, err := memory.ApplicationDatabaseBoundaries(appPath, dbPath)
	if err != nil {
		t.Fatalf("boundaries: %v", err)
	}
	start := time.Now().UTC()
	win := startLoadWindow(context.Background(), memory.NewCgroupReader(), boundaries, start)
	collection := win.stop(boundaries, start)
	if len(collection.Samples) != 0 {
		t.Fatalf("expected zero samples when stopped inside the first slot, got %d", len(collection.Samples))
	}
	if collection.ExpectedSamples != 0 {
		t.Fatalf("expected samples %d, want 0", collection.ExpectedSamples)
	}
}

// TestLoadWindowRecordsReadErrors validates that a boundary whose
// memory.current disappears mid-window produces samples carrying the read
// error (honest raw evidence) instead of silently dropping the slot.
func TestLoadWindowRecordsReadErrors(t *testing.T) {
	parent := t.TempDir()
	appPath := fakeCgroup(t, parent, "app", "1000")
	dbPath := fakeCgroup(t, parent, "db", "2000")
	boundaries, err := memory.ApplicationDatabaseBoundaries(appPath, dbPath)
	if err != nil {
		t.Fatalf("boundaries: %v", err)
	}
	start := time.Now().UTC()
	win := startLoadWindow(context.Background(), memory.NewCgroupReader(), boundaries, start)
	time.Sleep(1500 * time.Millisecond)
	// Remove the database boundary's memory.current: subsequent reads fail.
	if err := os.Remove(filepath.Join(dbPath, "memory.current")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	collection := win.stop(boundaries, start)
	if len(collection.Samples) < 2 {
		t.Fatalf("expected at least 2 samples, got %d", len(collection.Samples))
	}
	sawError := false
	for _, sample := range collection.Samples {
		if sample.Error != "" {
			sawError = true
		}
	}
	if !sawError {
		t.Fatalf("expected at least one sample carrying the read error")
	}
	// The evaluation must refuse eligibility for the broken window.
	if _, err := memory.EvaluateLoad(collection); err != nil {
		t.Fatalf("evaluate load returned a technical error instead of an evaluation: %v", err)
	}
	evaluation, _ := memory.EvaluateLoad(collection)
	if evaluation.Eligible {
		t.Fatalf("broken window must not be eligible")
	}
}
