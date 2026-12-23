package memory

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

var testStart = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)

func TestCollectLoadUsesOneSecondSlotsAndMarksSyntheticEvidence(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(BytesPerGiB, 2*BytesPerGiB), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectLoad(ctx, 3)
		results <- collectionResult{collection: collection, err: err}
	}()
	for i := 0; i < 3; i++ {
		if d := awaitTimer(t, clock); d != LoadInterval {
			t.Fatalf("timer %d duration = %v, want %v", i, d, LoadInterval)
		}
		clock.Advance(LoadInterval)
	}
	result := awaitCollection(t, results)
	if result.err != nil {
		t.Fatalf("CollectLoad() error = %v", result.err)
	}
	collection := result.collection
	if len(collection.Samples) != 3 || collection.IntervalNanos != int64(time.Second) || collection.ExpectedSamples != 3 {
		t.Fatalf("unexpected collection metadata: %+v", collection)
	}
	for i, sample := range collection.Samples {
		wantTime := testStart.Add(time.Duration(i+1) * time.Second)
		if !sample.ScheduledFor.Equal(wantTime) || !sample.Timestamp.Equal(wantTime) {
			t.Errorf("sample %d times = %s/%s, want %s", i, sample.Timestamp, sample.ScheduledFor, wantTime)
		}
		if sample.TotalBytes == nil || *sample.TotalBytes != 3*BytesPerGiB {
			t.Errorf("sample %d total = %v", i, sample.TotalBytes)
		}
		if sample.Provenance != ProvenanceSynthetic || collection.Provenance != ProvenanceSynthetic {
			t.Errorf("sample %d was not marked synthetic", i)
		}
	}
	encoded, err := json.Marshal(collection)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"provenance":"synthetic"`, `"interval_nanos":1000000000`, `"expected_samples":3`, `"total_bytes":3221225472`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("collection JSON missing %s: %s", fragment, encoded)
		}
	}
	evaluation, err := EvaluateLoad(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.Passed || evaluation.P95Bytes == nil {
		t.Fatalf("synthetic collection received wrong evaluation: %+v", evaluation)
	}
}

func TestCollectLoadReaderFailureRemainsAsMissingRawSample(t *testing.T) {
	clock := newManualClock(testStart)
	success := successfulReader(10, 20)
	calls := 0
	reader := ReaderFunc(func(ctx context.Context, boundaries []Boundary) (Reading, error) {
		calls++
		if calls == 2 {
			return Reading{}, errors.New("injected reader failure")
		}
		return success.Read(ctx, boundaries)
	})
	sampler, err := NewSampler(reader, clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectLoad(context.Background(), 2)
		results <- collectionResult{collection: collection, err: err}
	}()
	for i := 0; i < 2; i++ {
		awaitTimer(t, clock)
		clock.Advance(LoadInterval)
	}
	result := awaitCollection(t, results)
	if result.err != nil {
		t.Fatalf("reader failure should be embedded, not abort collection: %v", result.err)
	}
	if len(result.collection.Samples) != 2 {
		t.Fatalf("received %d samples, want 2", len(result.collection.Samples))
	}
	first, second := result.collection.Samples[0], result.collection.Samples[1]
	if first.TotalBytes == nil || *first.TotalBytes != 30 {
		t.Fatalf("first total = %v, want 30", first.TotalBytes)
	}
	if second.TotalBytes != nil || second.Error == "" || len(second.Components) != 2 || second.Components[0].Bytes != nil || second.Components[1].Bytes != nil {
		t.Fatalf("reader failure was not retained as missing raw evidence: %+v", second)
	}
	evaluation, err := EvaluateLoad(result.collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.MissingValues != 1 || evaluation.P95Bytes != nil || evaluation.Status != StatusNotEligible {
		t.Fatalf("missing reader value evaluation = %+v", evaluation)
	}
}

func TestCollectLoadCancellationPreservesPartialRawSamples(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(1, 2), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectLoad(ctx, 3)
		results <- collectionResult{collection: collection, err: err}
	}()
	awaitTimer(t, clock)
	clock.Advance(LoadInterval)
	awaitTimer(t, clock)
	cancel()
	result := awaitCollection(t, results)
	if !errors.Is(result.err, context.Canceled) || len(result.collection.Samples) != 1 || result.collection.Error == "" {
		t.Fatalf("cancellation result = %+v, error %v", result.collection, result.err)
	}
}

func TestCollectIdleWaitsThirtyMinutesThenFifteenOneMinuteSamples(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(400*1024*1024, 200*1024*1024), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectIdle(context.Background(), nil)
		results <- collectionResult{collection: collection, err: err}
	}()
	if d := awaitTimer(t, clock); d != IdleCooldown {
		t.Fatalf("cooldown timer = %v, want %v", d, IdleCooldown)
	}
	clock.Advance(IdleCooldown)
	for i := 0; i < IdleSampleCount; i++ {
		if d := awaitTimer(t, clock); d != IdleInterval {
			t.Fatalf("idle timer %d = %v, want %v", i, d, IdleInterval)
		}
		clock.Advance(IdleInterval)
	}
	result := awaitCollection(t, results)
	if result.err != nil {
		t.Fatalf("CollectIdle() error = %v", result.err)
	}
	collection := result.collection
	if len(collection.Samples) != IdleSampleCount || !collection.SamplingStartedAt.Equal(testStart.Add(IdleCooldown)) {
		t.Fatalf("unexpected idle collection: %+v", collection)
	}
	firstWant := testStart.Add(IdleCooldown + IdleInterval)
	lastWant := testStart.Add(IdleCooldown + 15*IdleInterval)
	if !collection.Samples[0].ScheduledFor.Equal(firstWant) || !collection.Samples[14].ScheduledFor.Equal(lastWant) {
		t.Fatalf("idle slots = %s through %s, want %s through %s", collection.Samples[0].ScheduledFor, collection.Samples[14].ScheduledFor, firstWant, lastWant)
	}
	evaluation, err := EvaluateIdle(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusNotEligible || evaluation.MeanBytes == nil || *evaluation.MeanBytes != 600*1024*1024 {
		t.Fatalf("synthetic idle evaluation = %+v", evaluation)
	}
}

func TestCollectIdleTrafficResetsFullCooldown(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(1, 2), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	traffic := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectIdle(ctx, traffic)
		results <- collectionResult{collection: collection, err: err}
	}()
	awaitTimer(t, clock)
	clock.Advance(10 * time.Minute)
	traffic <- struct{}{}
	if d := awaitTimer(t, clock); d != IdleCooldown {
		t.Fatalf("reset cooldown timer = %v, want full %v", d, IdleCooldown)
	}
	clock.Advance(IdleCooldown)
	awaitTimer(t, clock)
	clock.Advance(IdleInterval)
	awaitTimer(t, clock)
	cancel()
	result := awaitCollection(t, results)
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("CollectIdle() error = %v", result.err)
	}
	collection := result.collection
	if collection.CooldownResets != 1 || !collection.StartedAt.Equal(testStart.Add(10*time.Minute)) || !collection.SamplingStartedAt.Equal(testStart.Add(40*time.Minute)) {
		t.Fatalf("traffic did not reset full cooldown: %+v", collection)
	}
	if len(collection.Samples) != 1 || !collection.Samples[0].ScheduledFor.Equal(testStart.Add(41*time.Minute)) {
		t.Fatalf("unexpected post-reset samples: %+v", collection.Samples)
	}
}

func TestCollectIdleTrafficAtCooldownBoundaryWins(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(1, 2), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	traffic := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectIdle(ctx, traffic)
		results <- collectionResult{collection: collection, err: err}
	}()
	awaitTimer(t, clock)
	traffic <- struct{}{}
	clock.Advance(IdleCooldown)
	if d := awaitTimer(t, clock); d != IdleCooldown {
		t.Fatalf("boundary traffic did not reset cooldown; timer = %v", d)
	}
	cancel()
	result := awaitCollection(t, results)
	if result.collection.CooldownResets != 1 || len(result.collection.Samples) != 0 {
		t.Fatalf("boundary traffic result = %+v", result.collection)
	}
}

func TestCollectIdleTrafficDuringSamplingAbortsAndRetainsPartialSamples(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(1, 2), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	traffic := make(chan struct{}, 1)
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectIdle(context.Background(), traffic)
		results <- collectionResult{collection: collection, err: err}
	}()
	awaitTimer(t, clock)
	clock.Advance(IdleCooldown)
	awaitTimer(t, clock)
	clock.Advance(IdleInterval)
	awaitTimer(t, clock)
	traffic <- struct{}{}
	result := awaitCollection(t, results)
	if !errors.Is(result.err, ErrTrafficDuringCollection) || len(result.collection.Samples) != 1 || result.collection.Error == "" {
		t.Fatalf("traffic abort result = %+v, error %v", result.collection, result.err)
	}
	evaluation, err := EvaluateIdle(result.collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.MissingSamples != IdleSampleCount-1 {
		t.Fatalf("partial idle window was not ineligible: %+v", evaluation)
	}
}

func TestCollectIdleClosedTrafficChannelMeansNoTrafficEvents(t *testing.T) {
	clock := newManualClock(testStart)
	sampler, err := NewSampler(successfulReader(1, 2), clock, testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	traffic := make(chan struct{})
	close(traffic)
	results := make(chan collectionResult, 1)
	go func() {
		collection, err := sampler.CollectIdle(context.Background(), traffic)
		results <- collectionResult{collection: collection, err: err}
	}()
	awaitTimer(t, clock)
	clock.Advance(IdleCooldown)
	for i := 0; i < IdleSampleCount; i++ {
		awaitTimer(t, clock)
		clock.Advance(IdleInterval)
	}
	result := awaitCollection(t, results)
	if result.err != nil || result.collection.CooldownResets != 0 || len(result.collection.Samples) != IdleSampleCount {
		t.Fatalf("closed traffic channel result = %+v, error %v", result.collection, result.err)
	}
}

func TestTakeSampleRejectsInvalidReaderResponses(t *testing.T) {
	tests := []struct {
		name    string
		reading Reading
		err     error
	}{
		{name: "missing component", reading: Reading{Components: []ComponentReading{{Component: ComponentApplication, Bytes: 1}}}},
		{name: "duplicate component", reading: Reading{Components: []ComponentReading{{Component: ComponentApplication, Bytes: 1}, {Component: ComponentApplication, Bytes: 2}}}},
		{name: "unknown component", reading: Reading{Components: []ComponentReading{{Component: ComponentApplication, Bytes: 1}, {Component: "other", Bytes: 2}}}},
		{name: "component error", reading: Reading{Components: []ComponentReading{{Component: ComponentApplication, Bytes: 1}, {Component: ComponentDatabase, Err: errors.New("denied")}}}},
		{name: "sum overflow", reading: Reading{Components: []ComponentReading{{Component: ComponentApplication, Bytes: math.MaxUint64}, {Component: ComponentDatabase, Bytes: 1}}}},
		{name: "high level error", reading: Reading{}, err: errors.New("read failed")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := ReaderFunc(func(context.Context, []Boundary) (Reading, error) {
				return test.reading, test.err
			})
			sampler, err := NewSampler(reader, newManualClock(testStart), testBoundaries(), ProvenanceSynthetic)
			if err != nil {
				t.Fatal(err)
			}
			sample, err := sampler.TakeSample(context.Background(), PhaseLoad)
			if err != nil {
				t.Fatalf("TakeSample() call error = %v", err)
			}
			if sample.TotalBytes != nil || sample.Error == "" {
				t.Fatalf("invalid response produced total or no error: %+v", sample)
			}
		})
	}
}

func TestZeroAndMissingMemoryAreDistinctInJSON(t *testing.T) {
	zeroSampler, err := NewSampler(successfulReader(0, 0), newManualClock(testStart), testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	zero, err := zeroSampler.TakeSample(context.Background(), PhaseLoad)
	if err != nil {
		t.Fatal(err)
	}
	zeroJSON, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if zero.TotalBytes == nil || *zero.TotalBytes != 0 || !strings.Contains(string(zeroJSON), `"total_bytes":0`) {
		t.Fatalf("zero measurement was not preserved: %+v / %s", zero.TotalBytes, zeroJSON)
	}

	missingSampler, err := NewSampler(ReaderFunc(func(context.Context, []Boundary) (Reading, error) {
		return Reading{}, errors.New("missing")
	}), newManualClock(testStart), testBoundaries(), ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	missing, err := missingSampler.TakeSample(context.Background(), PhaseLoad)
	if err != nil {
		t.Fatal(err)
	}
	missingJSON, err := json.Marshal(missing)
	if err != nil {
		t.Fatal(err)
	}
	if missing.TotalBytes != nil || !strings.Contains(string(missingJSON), `"total_bytes":null`) {
		t.Fatalf("missing measurement was not null: %+v / %s", missing.TotalBytes, missingJSON)
	}
}

func TestSamplerInputValidationAndBoundaryCopy(t *testing.T) {
	clock := newManualClock(testStart)
	reader := successfulReader(1, 2)
	if _, err := NewSampler(nil, clock, testBoundaries(), ProvenanceSynthetic); err == nil {
		t.Error("nil reader unexpectedly succeeded")
	}
	if _, err := NewSampler(ReaderFunc(nil), clock, testBoundaries(), ProvenanceSynthetic); err == nil {
		t.Error("typed nil reader unexpectedly succeeded")
	}
	if _, err := ReaderFunc(nil).Read(context.Background(), testBoundaries()); err == nil {
		t.Error("nil ReaderFunc Read unexpectedly succeeded")
	}
	var nilClock *manualClock
	if _, err := NewSampler(reader, nilClock, testBoundaries(), ProvenanceSynthetic); err == nil {
		t.Error("typed nil clock unexpectedly succeeded")
	}
	if _, err := NewSampler(reader, clock, testBoundaries()[:1], ProvenanceSynthetic); err == nil {
		t.Error("incomplete boundaries unexpectedly succeeded")
	}
	if _, err := NewSampler(reader, clock, testBoundaries(), ProvenanceMixed); err == nil {
		t.Error("invalid initial provenance unexpectedly succeeded")
	}

	boundaries := testBoundaries()
	sampler, err := NewSampler(reader, clock, boundaries, ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	boundaries[0].CgroupPath = "/mutated"
	returned := sampler.Boundaries()
	returned[1].CgroupPath = "/also-mutated"
	if sampler.boundaries[0].CgroupPath != "/cgroup/application" || sampler.boundaries[1].CgroupPath != "/cgroup/database" {
		t.Fatalf("sampler boundaries alias caller data: %+v", sampler.boundaries)
	}
	if _, err := sampler.TakeSample(context.Background(), Phase("unknown")); err == nil {
		t.Error("invalid phase unexpectedly succeeded")
	}
	if _, err := sampler.TakeSample(context.TODO(), PhaseLoad); err != nil {
		t.Errorf("TODO sample context was rejected: %v", err)
	}
	if _, err := sampler.CollectLoad(context.Background(), 0); err == nil {
		t.Error("zero load count unexpectedly succeeded")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sampler.CollectLoad(canceledCtx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled load context error = %v", err)
	}
	if _, err := sampler.CollectIdle(canceledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled idle context error = %v", err)
	}
}
