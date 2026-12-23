package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLargeOperationRequirementIDsExactSets(t *testing.T) {
	tests := []struct {
		operation LargeOperation
		want      []string
	}{
		{LargeOperationCopy, []string{"DFF-006", "PERF-004", "PERF-005"}},
		{LargeOperationExactReplace, []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"}},
		{LargeOperationAutoTranslation, []string{"TR-005", "PERF-004", "PERF-005"}},
	}
	for _, test := range tests {
		if got := LargeOperationRequirementIDs(test.operation); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s requirement IDs = %v, want %v", test.operation, got, test.want)
		}
	}
	if got := LargeOperationRequirementIDs(LargeOperation("unknown")); got != nil {
		t.Errorf("unknown operation requirement IDs = %v, want nil", got)
	}
}

func TestNearestRankUsesTenthOfTen(t *testing.T) {
	values := []int64{10, 1, 9, 2, 8, 3, 7, 4, 6, 5}
	sorted := sortedCopy(values)
	value, rank := percentileSorted(sorted, 0.95)
	if rank != 10 || value != 10 {
		t.Fatalf("p95 = value %d rank %d, want value 10 rank 10", value, rank)
	}
	value, rank = nearestRankSorted(sorted, 0.95)
	if rank != 10 || value != 10 {
		t.Fatalf("sustained p95 = value %d rank %d, want value 10 rank 10", value, rank)
	}
	if value, rank := percentileSorted(nil, 0.95); value != 0 || rank != 0 {
		t.Fatalf("empty percentile = %d/%d, want 0/0", value, rank)
	}
}

func TestSyntheticULIDFormatAndUniqueness(t *testing.T) {
	first := SyntheticULID("run", 1)
	second := SyntheticULID("run", 2)
	if !ValidULID(first) || !ValidULID(second) {
		t.Fatalf("invalid synthetic ULIDs %q %q", first, second)
	}
	if first == second {
		t.Fatalf("synthetic ULIDs are not unique: %q", first)
	}
	for _, invalid := range []string{"", strings.ToLower(first), "01ARZ3NDEKTSV4RRFFQ69G5FAI", "81ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		if ValidULID(invalid) {
			t.Errorf("ValidULID(%q) = true", invalid)
		}
	}
}

func TestSustainedSmokePublishesRawSamplesWithoutClaim(t *testing.T) {
	cfg := SmokeSustainedConfig()
	cfg.Backend = "sqlite"
	cfg.Duration = 20 * time.Millisecond
	cfg.Interval = 10 * time.Millisecond
	cfg.WebSocketClients = 2
	cfg.MaxDispatchLag = time.Second
	var raw, rawWS bytes.Buffer
	cfg.RawSamples = &raw
	cfg.RawWebSocketEvents = &rawWS
	factory := &fakeRequestFactory{}
	target := &fakeTarget{}
	summary, err := RunSustained(context.Background(), cfg, target, factory, fakeSocketFactory{})
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.TotalOffered != 200 || summary.TotalCompleted != 200 {
		t.Fatalf("offered/completed = %d/%d, want 200/200", summary.TotalOffered, summary.TotalCompleted)
	}
	if summary.TotalErrors != 0 || summary.TotalContractErrors != 0 {
		t.Fatalf("unexpected errors: %+v", summary)
	}
	if got := summary.Operations[string(OperationNamespaceRead)].LatencySamples; got != 190 {
		t.Fatalf("namespace samples = %d, want 190", got)
	}
	if got := summary.Operations[string(OperationNamespaceRead)].P95NearestRank; got != 181 {
		t.Fatalf("namespace p95 rank = %d, want 181", got)
	}
	if !summary.OfferedLoadMaintained {
		t.Fatalf("offered load not maintained: %+v", summary.Intervals)
	}
	if summary.WebSockets.ConnectedClients != 2 || summary.WebSockets.AuthorizedClients != 2 {
		t.Fatalf("WebSocket evidence = %+v", summary.WebSockets)
	}
	if summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" || !summary.Synthetic {
		t.Fatalf("smoke produced an acceptance claim: %+v", summary)
	}
	if lines := strings.Count(raw.String(), "\n"); lines != 200 {
		t.Fatalf("raw lines = %d, want 200", lines)
	}
}

func TestSustainedScheduleDoesNotWaitForPreviousInterval(t *testing.T) {
	cfg := SmokeSustainedConfig()
	cfg.Backend = "sqlite"
	cfg.Duration = 20 * time.Millisecond
	cfg.Interval = 5 * time.Millisecond
	cfg.WebSocketClients = 0
	cfg.MaxDispatchLag = time.Second
	var raw, rawWS bytes.Buffer
	cfg.RawSamples = &raw
	cfg.RawWebSocketEvents = &rawWS
	target := &blockingTarget{release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := RunSustained(context.Background(), cfg, target, &fakeRequestFactory{}, nil)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for target.MaxInFlight() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if target.MaxInFlight() < 2 {
		close(target.release)
		if err := <-done; err != nil {
			t.Errorf("RunSustained after blocked schedule: %v", err)
		}
		t.Fatal("scheduler waited for earlier requests instead of offering the next interval")
	}
	close(target.release)
	if err := <-done; err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
}

func TestSustainedRejectsInvalidAndDuplicateULIDBeforeTarget(t *testing.T) {
	for _, test := range []struct {
		name       string
		key        func(uint64) string
		wantErrors int64
		wantWrites int64
	}{
		{name: "invalid", key: func(uint64) string { return "not-a-ulid" }, wantErrors: 2, wantWrites: 0},
		{name: "duplicate", key: func(uint64) string { return SyntheticULID("fixed", 1) }, wantErrors: 1, wantWrites: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := SmokeSustainedConfig()
			cfg.Backend = "sqlite"
			cfg.Duration = 20 * time.Millisecond
			cfg.Interval = 10 * time.Millisecond
			cfg.WebSocketClients = 0
			var raw, rawWS bytes.Buffer
			cfg.RawSamples = &raw
			cfg.RawWebSocketEvents = &rawWS
			factory := &fakeRequestFactory{writeKey: test.key}
			target := &fakeTarget{}
			summary, err := RunSustained(context.Background(), cfg, target, factory, nil)
			if err != nil {
				t.Fatalf("RunSustained: %v", err)
			}
			if summary.Operations[string(OperationSingleValueWrite)].Errors != test.wantErrors {
				t.Fatalf("write errors = %+v, want %d", summary.Operations[string(OperationSingleValueWrite)], test.wantErrors)
			}
			if target.Writes() != test.wantWrites {
				t.Fatalf("target received %d writes, want %d", target.Writes(), test.wantWrites)
			}
		})
	}
}

func TestColdExportP95AndRawEvidence(t *testing.T) {
	cfg := SmokeColdExportConfig()
	cfg.Backend = "sqlite"
	var raw bytes.Buffer
	cfg.RawSamples = &raw
	summary, err := RunColdExports(context.Background(), cfg, &fakeTarget{}, &fakeRequestFactory{}, fakeResetter{})
	if err != nil {
		t.Fatalf("RunColdExports: %v", err)
	}
	if summary.RunsAttempted != 10 || summary.RunsIncluded != 10 || summary.P95Rank != 10 {
		t.Fatalf("cold runs/p95 = %+v", summary)
	}
	if len(summary.SortedDurationsNanos) != 10 || summary.P95Nanos != summary.SortedDurationsNanos[9] {
		t.Fatalf("cold p95 is not tenth sorted duration: %+v", summary)
	}
	if summary.PerformanceStatus != "not_measured" || summary.AcceptanceEligible {
		t.Fatalf("cold smoke produced a claim: %+v", summary)
	}
	if strings.Count(raw.String(), "\n") != 10 {
		t.Fatalf("raw cold samples = %q", raw.String())
	}
}

func TestLargeOperationCalculationsAndMissingMeasurements(t *testing.T) {
	cfg, err := SmokeLargeOperationConfig(LargeOperationCopy)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = "sqlite"
	var raw bytes.Buffer
	cfg.RawSamples = &raw
	identity := fakeIdentity("sqlite")
	summary, err := RunLargeOperation(context.Background(), cfg, &fakeLargeAdapter{}, fakeLargeRequests{}, identity)
	if err != nil {
		t.Fatalf("RunLargeOperation: %v", err)
	}
	if summary.RunsAttempted != 10 || summary.ApplyWallP95Rank != 10 || summary.WriteLockP95Rank != 10 {
		t.Fatalf("large-operation ranks = %+v", summary)
	}
	if summary.ApplyWallP95Nanos != summary.SortedApplyWallNanos[9] || summary.WriteLockP95Nanos != summary.SortedWriteLockNanos[9] {
		t.Fatalf("large-operation p95 does not use tenth sorted durations: %+v", summary)
	}
	if summary.TemporaryStorageSamples != 10 || summary.DatabaseSizeSamples != 10 || summary.MaxDatabaseSizeRatio != 2 {
		t.Fatalf("large-operation resource evidence = %+v", summary)
	}
	if summary.PerformanceStatus != "not_measured" || summary.AcceptanceEligible {
		t.Fatalf("large-operation smoke produced a claim: %+v", summary)
	}

	raw.Reset()
	summary, err = RunLargeOperation(context.Background(), cfg, &fakeLargeAdapter{omitMeasurements: true}, fakeLargeRequests{}, identity)
	if err != nil {
		t.Fatalf("RunLargeOperation missing measurements: %v", err)
	}
	if summary.WriteLockSamples != 0 || summary.TemporaryStorageSamples != 0 {
		t.Fatalf("missing measurements were invented: %+v", summary)
	}
}

func TestRawWriterRejectsShortWrite(t *testing.T) {
	writer := NewRawWriter(shortWriter{})
	if err := writer.Write(map[string]string{"a": "b"}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v, want io.ErrShortWrite", err)
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func fakeIdentity(backend string) Identity {
	return Identity{
		Backend: backend, ServerVersion: "smoke", Node: "synthetic", Synthetic: true,
		Dataset: DatasetIdentity{Schema: "smoke-schema", Seed: "smoke-seed", ContentSHA256: "smoke-hash", Shape: "smoke", NamespaceValueCount: 4, EnvironmentValueCount: 40},
	}
}

type fakeRequestFactory struct {
	writeKey func(uint64) string
}

func (f *fakeRequestFactory) DatasetIdentity() DatasetIdentity { return fakeIdentity("sqlite").Dataset }

func (f *fakeRequestFactory) NewRequest(_ context.Context, op Operation, sequence uint64) (Request, error) {
	request := Request{
		Operation: op, Sequence: sequence, Application: "app", Environment: "env", Namespace: "ns",
		Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity,
		ExpectedPayloadSHA256: "payload-hash", ExpectedValueCount: 4, ExpectAllPresentNonEmpty: true,
	}
	if op == OperationFullEnvironmentRead {
		request.ExpectedValueCount = 40
	}
	if op == OperationSingleValueWrite {
		request.IdempotencyKey = SyntheticULID("run", sequence)
		if f.writeKey != nil {
			request.IdempotencyKey = f.writeKey(sequence)
		}
	}
	return request, nil
}

type fakeTarget struct {
	writes atomic.Int64
}

func (t *fakeTarget) BenchmarkIdentity(context.Context) (Identity, error) {
	return fakeIdentity("sqlite"), nil
}
func (t *fakeTarget) Writes() int64 { return t.writes.Load() }

func (t *fakeTarget) Do(_ context.Context, request Request) (Result, error) {
	result := Result{StatusCode: 200, Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity}
	if request.Operation == OperationNamespaceRead || request.Operation == OperationFullEnvironmentRead {
		now := time.Now()
		duration := time.Duration(request.Sequence+1) * time.Millisecond
		result.ValueCount = request.ExpectedValueCount
		result.AllPresentNonEmpty = true
		result.PayloadSHA256 = request.ExpectedPayloadSHA256
		result.ServerTiming = &ServerTiming{
			Basis: TimingSynthetic, HeadersParsedAt: now, FinalByteAt: now.Add(duration),
			DurationNanos: duration.Nanoseconds(), FinalByteHandedToKernel: true, Synthetic: true,
		}
	}
	if request.Operation == OperationSingleValueWrite {
		t.writes.Add(1)
		result.EventCommitted = true
		result.EventSequence = request.Sequence + 1
	}
	return result, nil
}

type blockingTarget struct {
	fakeTarget
	release chan struct{}
	current atomic.Int64
	max     atomic.Int64
}

func (t *blockingTarget) MaxInFlight() int64 { return t.max.Load() }

func (t *blockingTarget) Do(ctx context.Context, request Request) (Result, error) {
	current := t.current.Add(1)
	defer t.current.Add(-1)
	for {
		max := t.max.Load()
		if current <= max || t.max.CompareAndSwap(max, current) {
			break
		}
	}
	select {
	case <-t.release:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	return t.fakeTarget.Do(ctx, request)
}

type fakeSocketFactory struct{}

func (fakeSocketFactory) Open(ctx context.Context, request WebSocketRequest) (WebSocketConnection, error) {
	return WebSocketConnection{Client: fakeSocketClient{}, Authorized: true, ScopeEvidence: "smoke"}, nil
}

type fakeSocketClient struct{}

func (fakeSocketClient) Receive(ctx context.Context) (WebSocketEvent, error) {
	<-ctx.Done()
	return WebSocketEvent{}, ctx.Err()
}
func (fakeSocketClient) Close() error { return nil }

type fakeResetter struct{}

func (fakeResetter) ColdReset(context.Context) (ColdResetEvidence, error) {
	now := time.Now()
	return ColdResetEvidence{
		ServiceRestarted: true, DatabaseRestarted: true, ApplicationCachesEmptied: true,
		ServiceEvidence: "synthetic", DatabaseEvidence: "synthetic", CacheEvidence: "synthetic",
		Procedure: []string{"synthetic-service", "synthetic-database", "synthetic-cache"},
		StartedAt: now, EndedAt: now, Synthetic: true,
	}, nil
}

type fakeLargeRequests struct{}

func (fakeLargeRequests) NewLargeOperationRequest(_ context.Context, operation LargeOperation, run int) (LargeOperationRequest, error) {
	return LargeOperationRequest{Operation: operation, Run: run, IdempotencyKey: SyntheticULID("large", uint64(run))}, nil
}

type fakeLargeAdapter struct {
	omitMeasurements bool
}

func (a *fakeLargeAdapter) PrepareRun(_ context.Context, request LargeOperationRequest) (LargeOperationPrepareEvidence, error) {
	now := time.Now()
	return LargeOperationPrepareEvidence{InitialStateRestored: true, OperationInputStaged: true, StagedValueCount: request.ExpectedValues, Evidence: "synthetic", StartedAt: now, EndedAt: now, Synthetic: true}, nil
}

func (a *fakeLargeAdapter) Apply(_ context.Context, request LargeOperationRequest) (LargeOperationApplyResult, error) {
	wall := int64(time.Duration(request.Run) * time.Millisecond)
	lock := int64(request.Run * 1000)
	temp := int64(request.Run)
	result := LargeOperationApplyResult{Committed: true, ApplyWallNanos: &wall, ApplyWallBasis: TimingSynthetic, WriteLockNanos: &lock, WriteLockBasis: "synthetic-mutex", TemporaryStoragePeakBytes: &temp, TemporaryStorageBasis: "synthetic-file", Synthetic: true}
	if a.omitMeasurements {
		result.WriteLockNanos = nil
		result.TemporaryStoragePeakBytes = nil
	}
	return result, nil
}

func (a *fakeLargeAdapter) VerifyAtomicity(context.Context, LargeOperationRequest) (AtomicityEvidence, error) {
	return AtomicityEvidence{Verified: true, Method: "synthetic", Synthetic: true}, nil
}
func (a *fakeLargeAdapter) DurablePostCommitEventCount(context.Context, LargeOperationRequest) (EventEvidence, error) {
	return EventEvidence{Count: 1, Durable: true, PostCommit: true, Method: "synthetic", Synthetic: true}, nil
}
func (a *fakeLargeAdapter) Compact(context.Context, LargeOperationRequest) (CompactionEvidence, error) {
	size := int64(2000)
	return CompactionEvidence{Completed: true, Procedure: "synthetic", PostCompactionDatabaseSizeBytes: &size, Synthetic: true}, nil
}
func (a *fakeLargeAdapter) FreshDesiredStateDatabaseSize(context.Context, LargeOperationRequest) (DatabaseSizeEvidence, error) {
	size := int64(1000)
	return DatabaseSizeEvidence{FreshlyLoaded: true, DesiredStateVerified: true, SizeBytes: &size, Method: "synthetic", Synthetic: true}, nil
}

type fakeConn struct {
	net.Conn
	writeErr error
}

func (c fakeConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}
func (fakeConn) Close() error                     { return nil }
func (fakeConn) LocalAddr() net.Addr              { return fakeAddr("local") }
func (fakeConn) RemoteAddr() net.Addr             { return fakeAddr("remote") }
func (fakeConn) SetDeadline(time.Time) error      { return nil }
func (fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (fakeConn) SetWriteDeadline(time.Time) error { return nil }
func (fakeConn) Read([]byte) (int, error)         { return 0, fmt.Errorf("not implemented") }

type fakeAddr string

func (a fakeAddr) Network() string { return "test" }
func (a fakeAddr) String() string  { return string(a) }

func TestKernelWriteConnEvidence(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	times := []time.Time{start, start.Add(2 * time.Millisecond)}
	var evidence KernelWriteEvidence
	conn := WrapKernelWriteConn(fakeConn{}, func() time.Time {
		now := times[0]
		times = times[1:]
		return now
	}, func(value KernelWriteEvidence) { evidence = value })
	n, err := conn.Write([]byte("abc"))
	if n != 3 || err != nil {
		t.Fatalf("Write = %d/%v", n, err)
	}
	timing := NewKernelServerTiming(start.Add(-time.Millisecond), "test-header-parser", evidence, true)
	if !timing.ValidForReference() || timing.DurationNanos != 3*time.Millisecond.Nanoseconds() {
		t.Fatalf("kernel timing = %+v", timing)
	}
}

func TestValidateResultContractIncludesReferenceView(t *testing.T) {
	request := Request{Operation: OperationNamespaceRead}
	if got := validateResultContract(request, Result{}, nil); got == "" {
		t.Fatal("empty canonical request contract was accepted")
	}
}
