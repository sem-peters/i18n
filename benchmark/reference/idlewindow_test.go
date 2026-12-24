package reference

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/sempeters/i18n/benchmark/memory"
)

// idleTestCollection builds a normative-shaped idle collection for validator
// tests: 15 slot-aligned one-minute samples with complete components.
func idleTestCollection(start time.Time) memory.Collection {
	boundaries := []memory.Boundary{
		{Component: memory.ComponentApplication, CgroupPath: "/fake/app"},
		{Component: memory.ComponentDatabase, CgroupPath: "/fake/db"},
	}
	collection := memory.Collection{
		Phase:             memory.PhaseIdle,
		Provenance:        memory.ProvenanceActual,
		Boundaries:        boundaries,
		IntervalNanos:     int64(memory.IdleInterval),
		CooldownNanos:     int64(memory.IdleCooldown),
		ExpectedSamples:   memory.IdleSampleCount,
		StartedAt:         start,
		SamplingStartedAt: start.Add(memory.IdleCooldown),
		Samples:           make([]memory.Sample, 0, memory.IdleSampleCount),
	}
	for i := 0; i < memory.IdleSampleCount; i++ {
		slot := collection.SamplingStartedAt.Add(time.Duration(i+1) * memory.IdleInterval)
		app, db := uint64(1000), uint64(2000)
		collection.Samples = append(collection.Samples, memory.Sample{
			ScheduledFor: slot,
			Timestamp:    slot.Add(5 * time.Millisecond),
			Phase:        memory.PhaseIdle,
			Provenance:   memory.ProvenanceActual,
			Components: []memory.ComponentSample{
				{Component: memory.ComponentApplication, CgroupPath: "/fake/app", Bytes: &app},
				{Component: memory.ComponentDatabase, CgroupPath: "/fake/db", Bytes: &db},
			},
			TotalBytes: func() *uint64 { v := uint64(3000); return &v }(),
		})
	}
	return collection
}

func TestValidateIdleWindowHappyPath(t *testing.T) {
	collection := idleTestCollection(time.Now().UTC())
	if reason := validateIdleWindow(collection); reason != "" {
		t.Fatalf("happy-path window rejected: %s", reason)
	}
	// The production evaluation must agree: eligible and passing.
	evaluation, err := memory.EvaluateIdle(collection)
	if err != nil {
		t.Fatalf("evaluate idle: %v", err)
	}
	if !evaluation.Eligible || evaluation.Status != memory.StatusPass {
		t.Fatalf("production evaluation disagrees: status=%s eligible=%v reasons=%v", evaluation.Status, evaluation.Eligible, evaluation.Reasons)
	}
}

func TestValidateIdleWindowRejectsNegativeDelay(t *testing.T) {
	// The exact failure observed in reference_copy run 1: the host wall clock
	// stepped backward ~44 ms mid-window, so one sample's timestamp precedes
	// its scheduled slot.
	collection := idleTestCollection(time.Now().UTC())
	sample := &collection.Samples[6]
	sample.Timestamp = sample.ScheduledFor.Add(-43761019 * time.Nanosecond)
	reason := validateIdleWindow(collection)
	if reason == "" {
		t.Fatalf("negative-delay window accepted")
	}
	t.Logf("rejected with reason: %s", reason)
	// The production evaluation must also refuse it (not eligible).
	evaluation, err := memory.EvaluateIdle(collection)
	if err != nil {
		t.Fatalf("evaluate idle: %v", err)
	}
	if evaluation.Eligible {
		t.Fatalf("production evaluation accepted the negative-delay window")
	}
}

func TestValidateIdleWindowRejectsBrokenShapes(t *testing.T) {
	start := time.Now().UTC()

	t.Run("missing sample", func(t *testing.T) {
		collection := idleTestCollection(start)
		collection.Samples = collection.Samples[:14]
		if reason := validateIdleWindow(collection); reason == "" {
			t.Fatalf("14-sample window accepted")
		}
	})

	t.Run("misaligned slot", func(t *testing.T) {
		collection := idleTestCollection(start)
		collection.Samples[3].ScheduledFor = collection.Samples[3].ScheduledFor.Add(time.Second)
		if reason := validateIdleWindow(collection); reason == "" {
			t.Fatalf("misaligned window accepted")
		}
	})

	t.Run("delay outside slot", func(t *testing.T) {
		collection := idleTestCollection(start)
		collection.Samples[2].Timestamp = collection.Samples[2].ScheduledFor.Add(2 * memory.IdleInterval)
		if reason := validateIdleWindow(collection); reason == "" {
			t.Fatalf("late-sample window accepted")
		}
	})

	t.Run("read error", func(t *testing.T) {
		collection := idleTestCollection(start)
		collection.Samples[4].Error = "read failed"
		if reason := validateIdleWindow(collection); reason == "" {
			t.Fatalf("error-carrying window accepted")
		}
	})

	t.Run("nil total", func(t *testing.T) {
		collection := idleTestCollection(start)
		collection.Samples[5].TotalBytes = nil
		if reason := validateIdleWindow(collection); reason == "" {
			t.Fatalf("nil-total window accepted")
		}
	})
}

// TestCollectIdleStandaloneDryRun runs the REAL normative idle procedure
// (30-minute cooldown + 15 one-minute samples, real clock) through the
// production sampler and the P4-010 retry wrapper against real cgroup files.
// It is env-gated (I18N_IDLE_DRY_RUN=1) because it takes ~45 minutes; it is
// the standalone sampler dry-run required before full reference re-runs
// (ADR-0059 D-05). Run: I18N_IDLE_DRY_RUN=1 go test -run TestCollectIdleStandaloneDryRun -v ./benchmark/reference/
func TestCollectIdleStandaloneDryRun(t *testing.T) {
	if testing.Short() {
		t.Skip("standalone idle dry-run takes ~45 minutes")
	}
	if os.Getenv("I18N_IDLE_DRY_RUN") == "" {
		t.Skip("set I18N_IDLE_DRY_RUN=1 to run the ~45-minute standalone idle dry-run")
	}
	parent := t.TempDir()
	appPath := fakeCgroup(t, parent, "app", "41943040")
	dbPath := fakeCgroup(t, parent, "db", "12582912")

	started := time.Now()
	collection, attempts, err := collectIdle(context.Background(), appPath, dbPath)
	if err != nil {
		t.Fatalf("collectIdle: %v (attempts: %+v)", err, attempts)
	}
	t.Logf("idle procedure took %s across %d attempt(s)", time.Since(started).Round(time.Second), len(attempts))
	for _, attempt := range attempts {
		t.Logf("attempt %d: outcome=%s reason=%q", attempt.Attempt, attempt.Outcome, attempt.Reason)
	}
	if len(attempts) != 1 || attempts[0].Outcome != "published" {
		t.Fatalf("expected exactly one published attempt, got %+v", attempts)
	}
	evaluation, err := memory.EvaluateIdle(collection)
	if err != nil {
		t.Fatalf("evaluate idle: %v", err)
	}
	if !evaluation.Eligible {
		t.Fatalf("dry-run window not eligible: %v", evaluation.Reasons)
	}
	if evaluation.Status != memory.StatusPass {
		t.Fatalf("dry-run window status %s, want pass (54 MB is far below 1 GiB); reasons=%v", evaluation.Status, evaluation.Reasons)
	}
	if evaluation.MeanBytes == nil || *evaluation.MeanBytes != 54525952 {
		t.Fatalf("mean %v, want 54525952 (40 MiB + 12 MiB)", evaluation.MeanBytes)
	}
}
