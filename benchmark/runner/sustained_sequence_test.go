package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSmallSmokeShapeIsIndependentAndDeterministic(t *testing.T) {
	// This is deliberately not the normative reference superblock.
	cfg := SmokeSustainedConfig()
	if cfg.ScheduleShape != SmokeScheduleShape || isNormativeSuperblockConfig(cfg) {
		t.Fatalf("small smoke shape was mislabeled as normative: %+v", cfg)
	}
	ops := deterministicOperations(cfg)
	if len(ops) != 100 {
		t.Fatalf("operation count = %d, want 100", len(ops))
	}
	for position, op := range ops {
		want := OperationNamespaceRead
		if position >= 95 && position <= 98 {
			want = OperationMetadataRead
		} else if position == 99 {
			want = OperationSingleValueWrite
		}
		if op != want {
			t.Fatalf("position %d operation = %q, want %q", position, op, want)
		}
	}
}

func TestSmallSmokeOperationOrdinalFactorySequenceAndSubjects(t *testing.T) {
	var raw, rawWS bytes.Buffer
	cfg := SmokeSustainedConfig()
	cfg.Backend = "sqlite"
	cfg.Duration = time.Millisecond
	cfg.Interval = time.Millisecond
	cfg.WebSocketClients = 0
	cfg.Concurrency = 100
	cfg.RequestTimeout = time.Second
	cfg.MaxDispatchLag = time.Second
	cfg.Wait = func(context.Context, time.Duration) error { return nil }
	cfg.RawSamples = &raw
	cfg.RawWebSocketEvents = &rawWS
	factory := &ordinalRecordingFactory{
		specs:      make(map[uint64]OperationSequence),
		operations: make(map[uint64]Operation),
	}
	target := &ordinalRecordingTarget{subjects: make(map[uint64]string), writeOrdinals: make(map[uint64]uint64)}
	summary, err := RunSustained(context.Background(), cfg, target, factory, nil)
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.TotalScheduled != 100 || summary.TotalOffered != 100 || summary.TotalDispatched != 100 ||
		summary.TotalStarted != 100 || summary.TotalCompleted != 100 || summary.TotalGood != 100 || summary.TotalFailed != 0 {
		t.Fatalf("accounting = %+v", summary)
	}
	if !summary.OfferedLoadMaintained {
		t.Fatalf("offered load not maintained: %+v", summary.Intervals)
	}
	ops := deterministicOperations(cfg)
	for global := uint64(0); global < 100; global++ {
		spec, present := factory.specs[global]
		if !present {
			t.Fatalf("global ordinal %d was not dispatched through additive factory", global)
		}
		if spec.GlobalSequence != global || spec.SubjectOrdinal != global%10 || factory.operations[global] != ops[global] {
			t.Errorf("global %d sequence evidence = %+v op=%q", global, spec, factory.operations[global])
		}
		wantOrdinal := global
		switch ops[global] {
		case OperationMetadataRead:
			wantOrdinal = global - 95
		case OperationSingleValueWrite:
			wantOrdinal = 0
		}
		if spec.OperationOrdinal != wantOrdinal {
			t.Errorf("global %d operation ordinal = %d, want %d", global, spec.OperationOrdinal, wantOrdinal)
		}
		if got := target.subjects[global]; got != strconv.FormatUint(global%10, 10) {
			t.Errorf("global %d subject = %q, want %d", global, got, global%10)
		}
		if ops[global] == OperationSingleValueWrite && target.writeOrdinals[global] != spec.OperationOrdinal {
			t.Errorf("global %d write ordinal = %d, want %d", global, target.writeOrdinals[global], spec.OperationOrdinal)
		}
	}
}

func TestReferenceSustainedConfigUses512ClientsAnd10s(t *testing.T) {
	cfg := ReferenceSustainedConfig()
	cfg.Backend = "sqlite"
	var raw, rawWS bytes.Buffer
	cfg.RawSamples = &raw
	cfg.RawWebSocketEvents = &rawWS
	if err := cfg.Validate(); err != nil {
		t.Fatalf("reference config: %v", err)
	}
	if cfg.Concurrency != 512 || cfg.RequestTimeout != 10*time.Second {
		t.Fatalf("reference clients/timeout = %d/%s", cfg.Concurrency, cfg.RequestTimeout)
	}
	pool := newSustainedClientPool(cfg.Concurrency)
	if cap(pool.jobs) != 512 || cap(pool.idle) != 512 || len(pool.idle) != 512 {
		t.Fatalf("pool capacities = jobs %d idle %d len %d, want 512", cap(pool.jobs), cap(pool.idle), len(pool.idle))
	}
	cfg.Concurrency = 511
	if err := cfg.Validate(); err == nil {
		t.Fatal("511-client reference config was accepted")
	}
}

func TestFixedPoolSaturationFailsImmediately(t *testing.T) {
	raw := &saturationRawWriter{writes: make(chan struct{}, 4)}
	var rawWS bytes.Buffer
	cfg := stableSustainedConfig(raw, &rawWS)
	cfg.Duration = 2 * time.Millisecond
	cfg.Interval = time.Millisecond
	cfg.RequestsPerInterval = 1
	cfg.NamespaceReads = 1
	cfg.MetadataReads = 0
	cfg.SingleValueWrites = 0
	cfg.Concurrency = 1
	cfg.RequestTimeout = 5 * time.Second
	cfg.Wait = func(context.Context, time.Duration) error { return nil }
	target := &saturationTarget{started: make(chan struct{}), release: make(chan struct{})}
	type runResult struct {
		summary SustainedSummary
		err     error
	}
	done := make(chan runResult, 1)
	go func() {
		summary, err := RunSustained(context.Background(), cfg, target, &fakeRequestFactory{}, nil)
		done <- runResult{summary: summary, err: err}
	}()
	waitForSignal(t, target.started, "first target call")
	waitForSignal(t, raw.writes, "immediate saturation record")
	beforeRelease := raw.snapshot()
	if !strings.Contains(beforeRelease, "offered_load_failure") {
		t.Fatalf("first raw record was not immediate saturation failure: %s", beforeRelease)
	}
	var failure RawSample
	if err := json.Unmarshal([]byte(strings.TrimSpace(beforeRelease)), &failure); err != nil {
		t.Fatalf("decode saturation record: %v", err)
	}
	if failure.RecordType != "offered_load_failure" || !failure.StartedAt.IsZero() || failure.TargetAttempted ||
		failure.TargetCompleted || failure.Good || failure.Error == "" {
		t.Fatalf("saturation record = %+v", failure)
	}
	close(target.release)
	var result runResult
	select {
	case result = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunSustained did not drain after release")
	}
	if result.err != nil {
		t.Fatalf("RunSustained: %v", result.err)
	}
	summary := result.summary
	if summary.TotalScheduled != 2 || summary.TotalOffered != 2 || summary.TotalDispatched != 1 ||
		summary.TotalStarted != 1 || summary.TotalCompleted != 2 || summary.TotalGood != 1 ||
		summary.TotalFailed != 1 || summary.TotalTimeouts != 0 || summary.OfferedLoadMaintained {
		t.Fatalf("saturation accounting = %+v", summary)
	}
	if got := summary.Operations[string(OperationNamespaceRead)].SaturationFailures; got != 1 {
		t.Fatalf("saturation failures = %d, want 1", got)
	}
	if len(summary.Intervals) != 2 {
		t.Fatalf("intervals = %d, want 2", len(summary.Intervals))
	}
	second := summary.Intervals[1]
	if second.Scheduled != 1 || second.Offered != 1 || second.Dispatched != 0 || second.Started != 0 ||
		second.Completed != 1 || second.Good != 0 || second.Failed != 1 || second.SaturationFailures != 1 {
		t.Fatalf("saturation interval = %+v", second)
	}
	if target.calls.Load() != 1 || summary.RawSamples.Records != 2 {
		t.Fatalf("target calls/raw records = %d/%d, want 1/2", target.calls.Load(), summary.RawSamples.Records)
	}
	namespaceCoverage := summary.Coverage.CanonicalNamespaceReadOrdinalCoverage
	if namespaceCoverage.OfferedCount != 2 || namespaceCoverage.AttemptedCount != 1 ||
		namespaceCoverage.CompletedCount != 1 || namespaceCoverage.GoodCount != 1 {
		t.Fatalf("offered/attempted/completed coverage = %+v", namespaceCoverage)
	}
	if err := VerifyRawCoverageNDJSON(strings.NewReader(raw.snapshot()), summary.RawSamples, summary.Coverage, summary.SubjectCoverage); err != nil {
		t.Fatalf("independent saturation raw coverage reconciliation: %v", err)
	}
}

func waitForSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

type ordinalRecordingFactory struct {
	fakeRequestFactory
	mu         sync.Mutex
	specs      map[uint64]OperationSequence
	operations map[uint64]Operation
}

var _ OperationOrdinalRequestFactory = (*ordinalRecordingFactory)(nil)

func (f *ordinalRecordingFactory) NewRequestAtOrdinal(ctx context.Context, op Operation, sequence OperationSequence) (Request, error) {
	f.mu.Lock()
	f.specs[sequence.GlobalSequence] = sequence
	f.operations[sequence.GlobalSequence] = op
	f.mu.Unlock()
	request, err := f.NewRequest(ctx, op, sequence.GlobalSequence)
	request.WriteOrdinal = sequence.OperationOrdinal
	request.BaseRevision = "1"
	request.Subject = ""
	if op == OperationSingleValueWrite {
		request.Application = fmt.Sprintf("app-%02d", sequence.OperationOrdinal%25)
		request.Environment = fmt.Sprintf("env-%d", sequence.OperationOrdinal%4)
		request.Namespace = fmt.Sprintf("ns-%03d", sequence.OperationOrdinal%50)
		request.Key = fmt.Sprintf("key-%d", sequence.OperationOrdinal)
		request.Locale = fmt.Sprintf("locale-%02d", sequence.OperationOrdinal%20)
	}
	return request, err
}

type ordinalRecordingTarget struct {
	fakeTarget
	mu            sync.Mutex
	subjects      map[uint64]string
	writeOrdinals map[uint64]uint64
}

func (t *ordinalRecordingTarget) Do(ctx context.Context, request Request) (Result, error) {
	t.mu.Lock()
	t.subjects[request.Sequence] = request.Subject
	t.writeOrdinals[request.Sequence] = request.WriteOrdinal
	t.mu.Unlock()
	return t.fakeTarget.Do(ctx, request)
}

type saturationTarget struct {
	fakeTarget
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int64
}

func (t *saturationTarget) Do(ctx context.Context, request Request) (Result, error) {
	t.calls.Add(1)
	t.once.Do(func() { close(t.started) })
	select {
	case <-t.release:
		return t.fakeTarget.Do(ctx, request)
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

type saturationRawWriter struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	writes chan struct{}
}

func (w *saturationRawWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buffer.Write(p)
	w.mu.Unlock()
	select {
	case w.writes <- struct{}{}:
	default:
	}
	return n, err
}

func (w *saturationRawWriter) snapshot() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
