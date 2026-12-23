package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRawWriterErrorsArePersistent(t *testing.T) {
	t.Run("marshal", func(t *testing.T) {
		writer := NewRawWriter(io.Discard)
		first := writer.Write(map[string]any{"unsupported": make(chan int)})
		if first == nil || writer.Err() == nil {
			t.Fatalf("marshal error was not persisted: first=%v sticky=%v", first, writer.Err())
		}
		second := writer.Write(map[string]string{"valid": "record"})
		if second == nil || second.Error() != first.Error() {
			t.Fatalf("second write = %v, want persistent %v", second, first)
		}
	})

	t.Run("partial write sidecar", func(t *testing.T) {
		boom := errors.New("injected raw write failure")
		output := &stableFailAfterWriter{remaining: 1, err: boom}
		writer := NewRawWriter(output)
		if err := writer.Write(map[string]string{"record": "one"}); err != nil {
			t.Fatalf("first write: %v", err)
		}
		if err := writer.Write(map[string]string{"record": "two"}); !errors.Is(err, boom) {
			t.Fatalf("second write error = %v, want %v", err, boom)
		}
		if err := writer.Write(map[string]string{"record": "three"}); !errors.Is(err, boom) {
			t.Fatalf("sticky write error = %v, want %v", err, boom)
		}
		evidence := rawEvidence(writer)
		if evidence.Records != 1 || evidence.Included {
			t.Fatalf("partial raw evidence = %+v, want one excluded record", evidence)
		}
	})
}

func TestSustainedTimeoutsAreErrorsAndNotGood(t *testing.T) {
	t.Run("blocked construction", func(t *testing.T) {
		var raw, rawWS bytes.Buffer
		cfg := stableSustainedConfig(&raw, &rawWS)
		factory := &stableBlockingFactory{}
		target := &stableCountingTarget{}
		summary, err := RunSustained(context.Background(), cfg, target, factory, nil)
		if err != nil {
			t.Fatalf("RunSustained: %v", err)
		}
		stableAssertTimeoutSummary(t, summary, raw.String())
		if factory.calls.Load() != 3 || target.calls.Load() != 0 {
			t.Fatalf("construction/target calls = %d/%d, want 3/0", factory.calls.Load(), target.calls.Load())
		}
		if summary.Coverage.OfferedWriteCount != 1 || summary.Coverage.AttemptedWriteCount != 0 || summary.Coverage.CompletedWriteCount != 0 {
			t.Fatalf("construction failure was misreported as target coverage: %+v", summary.Coverage)
		}
	})

	t.Run("blocked Do", func(t *testing.T) {
		var raw, rawWS bytes.Buffer
		cfg := stableSustainedConfig(&raw, &rawWS)
		target := &stableBlockingTarget{}
		summary, err := RunSustained(context.Background(), cfg, target, &fakeRequestFactory{}, nil)
		if err != nil {
			t.Fatalf("RunSustained: %v", err)
		}
		stableAssertTimeoutSummary(t, summary, raw.String())
		if target.calls.Load() != 3 {
			t.Fatalf("target calls = %d, want 3", target.calls.Load())
		}
		if summary.Coverage.OfferedWriteCount != 1 || summary.Coverage.AttemptedWriteCount != 1 ||
			summary.Coverage.CompletedWriteCount != 1 || summary.Coverage.GoodWriteCount != 0 {
			t.Fatalf("blocked Do coverage = %+v", summary.Coverage)
		}
	})
}

func TestSustainedTimingErrorIsStickyAndSeparateFromGoodput(t *testing.T) {
	var raw, rawWS bytes.Buffer
	cfg := stableSustainedConfig(&raw, &rawWS)
	summary, err := RunSustained(context.Background(), cfg, &stableTimingErrorTarget{}, &fakeRequestFactory{}, nil)
	if err == nil || !strings.Contains(err.Error(), "injected timing probe") {
		t.Fatalf("RunSustained error = %v, want injected timing error", err)
	}
	if summary.TotalGood != 3 || summary.TotalErrors != 0 {
		t.Fatalf("timing evidence was conflated with operation goodput: %+v", summary)
	}
	if summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("timing failure produced a claim: %+v", summary)
	}
	wantIDs := []string{"PERF-002", "PERF-004", "PERF-005", "SEC-004"}
	if !reflect.DeepEqual(summary.RequirementIDs, wantIDs) {
		t.Fatalf("requirement IDs = %v, want %v", summary.RequirementIDs, wantIDs)
	}
}

func TestWebSocketDuplicateDoesNotHideMissingEvent(t *testing.T) {
	seen := make(map[uint64]struct{})
	seen[1] = struct{}{}
	r := &sustainedRunner{
		cfg:             SustainedConfig{WebSocketClients: 1},
		wsSeenSequences: map[int]map[uint64]struct{}{0: seen},
		wsLastSequence:  map[int]uint64{0: 1},
		expectedWSSeq:   map[uint64]struct{}{1: {}, 2: {}},
		expectedWS:      2,
	}
	r.ws.ReceivedEvents = 2
	r.ws.DuplicateEvents = 1
	r.reconcileWebSocketGaps()
	if r.ws.SequenceGaps != 1 || r.websocketHighWaterMarksValid() {
		t.Fatalf("duplicate [1,1] hid missing [2]: gaps=%d HWM valid=%t", r.ws.SequenceGaps, r.websocketHighWaterMarksValid())
	}
	seen[2] = struct{}{}
	r.wsLastSequence[0] = 2
	r.reconcileWebSocketGaps()
	if r.ws.SequenceGaps != 0 || !r.websocketHighWaterMarksValid() || r.ws.DuplicateEvents != 1 {
		t.Fatalf("final matrix did not preserve independent duplicate evidence: %+v", r.ws)
	}
}

func TestWriteExpectationIgnoresUnderreportedRecipients(t *testing.T) {
	var raw bytes.Buffer
	r := &sustainedRunner{
		cfg:              SustainedConfig{Mode: ModeSmoke, Backend: "sqlite", WebSocketClients: 100},
		raw:              NewRawWriter(&raw),
		samples:          make(map[Operation][]int64),
		kernelSamples:    make(map[Operation]int),
		fallbackSamples:  make(map[Operation]int),
		counts:           make(map[Operation]*operationCounts),
		intervalDone:     make(map[int]int),
		intervalStartLag: make(map[int]time.Duration),
		expectedWSSeq:    make(map[uint64]struct{}),
	}
	r.counts[OperationSingleValueWrite] = &operationCounts{}
	request := Request{Operation: OperationSingleValueWrite, IdempotencyKey: SyntheticULID("stable-recipients", 1)}
	result := Result{StatusCode: 200, EventCommitted: true, EventSequence: 42, ExpectedWSRecipients: 1}
	now := time.Now()
	r.recordTarget(OperationSingleValueWrite, request, result, nil, false, 1, 0, 0, now, now, now.Add(time.Millisecond), true)
	if r.expectedWS != 100 {
		t.Fatalf("expected recipients = %d, want configured matrix size 100", r.expectedWS)
	}
	if _, present := r.expectedWSSeq[42]; !present {
		t.Fatalf("committed sequence 42 missing from independent expectation: %v", r.expectedWSSeq)
	}
}

func TestWebSocketRawFailurePropagates(t *testing.T) {
	boom := errors.New("injected WebSocket raw failure")
	var raw bytes.Buffer
	cfg := stableSustainedConfig(&raw, &stableErrorWriter{err: boom})
	cfg.WebSocketClients = 1
	summary, err := RunSustained(context.Background(), cfg, &fakeTarget{}, &fakeRequestFactory{}, stableSocketFactory{openErr: boom})
	if !errors.Is(err, boom) {
		t.Fatalf("RunSustained error = %v, want raw writer failure", err)
	}
	if summary.Checks["raw_websocket_exact"].Status != CheckFail || summary.WebSockets.RawEvents.Included {
		t.Fatalf("partial WebSocket sidecar was accepted: %+v", summary)
	}
}

func TestWebSocketScopeEvidenceRequired(t *testing.T) {
	var raw, rawWS bytes.Buffer
	cfg := stableSustainedConfig(&raw, &rawWS)
	cfg.WebSocketClients = 1
	summary, err := RunSustained(context.Background(), cfg, &fakeTarget{}, &fakeRequestFactory{}, stableSocketFactory{emptyScope: true})
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.WebSockets.ConnectedClients != 0 || summary.WebSockets.AuthorizedClients != 0 || summary.WebSockets.ConnectionErrors != 1 {
		t.Fatalf("empty scope evidence was accepted: %+v", summary.WebSockets)
	}
}

func TestLargeMaintenanceTimeout(t *testing.T) {
	cfg, err := SmokeLargeOperationConfig(LargeOperationCopy)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = "sqlite"
	cfg.Runs = 1
	cfg.MaintenanceTimeout = 5 * time.Millisecond
	var raw bytes.Buffer
	cfg.RawSamples = &raw
	started := time.Now()
	_, err = RunLargeOperation(context.Background(), cfg, &stableSlowVerifyAdapter{}, fakeLargeRequests{}, fakeIdentity("sqlite"))
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("maintenance error = %v, want context deadline", err)
	}
	if elapsed >= 70*time.Millisecond {
		t.Fatalf("5ms maintenance probe took %s; timeout was not enforced", elapsed)
	}
}

func stableSustainedConfig(raw, rawWS io.Writer) SustainedConfig {
	cfg := SmokeSustainedConfig()
	cfg.Backend = "sqlite"
	cfg.Duration = time.Millisecond
	cfg.Interval = time.Millisecond
	cfg.RequestsPerInterval = 3
	cfg.NamespaceReads = 1
	cfg.MetadataReads = 1
	cfg.SingleValueWrites = 1
	cfg.Concurrency = 3
	cfg.WebSocketClients = 0
	cfg.RequestTimeout = 20 * time.Millisecond
	cfg.MaxDispatchLag = time.Second
	cfg.RawSamples = raw
	cfg.RawWebSocketEvents = rawWS
	return cfg
}

func stableAssertTimeoutSummary(t *testing.T, summary SustainedSummary, raw string) {
	t.Helper()
	if summary.TotalOffered != 3 || summary.TotalCompleted != 3 || summary.TotalTimeouts != 3 || summary.TotalErrors != 3 || summary.TotalGood != 0 {
		t.Fatalf("timeout accounting = %+v", summary)
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) != 3 {
		t.Fatalf("raw sample lines = %d, want 3", len(lines))
	}
	for _, line := range lines {
		var sample RawSample
		if err := json.Unmarshal([]byte(line), &sample); err != nil {
			t.Fatalf("decode raw sample: %v", err)
		}
		if !sample.Timeout || sample.Good || sample.Error == "" || sample.ClientDurationNanos <= 0 {
			t.Fatalf("timeout was hidden in raw sample: %+v", sample)
		}
	}
}

type stableFailAfterWriter struct {
	remaining int
	err       error
}

func (w *stableFailAfterWriter) Write(p []byte) (int, error) {
	if w.remaining > 0 {
		w.remaining--
		return len(p), nil
	}
	return 0, w.err
}

type stableErrorWriter struct{ err error }

func (w stableErrorWriter) Write([]byte) (int, error) { return 0, w.err }

type stableCountingTarget struct {
	fakeTarget
	calls atomic.Int64
}

func (t *stableCountingTarget) Do(ctx context.Context, request Request) (Result, error) {
	t.calls.Add(1)
	return t.fakeTarget.Do(ctx, request)
}

type stableBlockingTarget struct {
	fakeTarget
	calls atomic.Int64
}

func (t *stableBlockingTarget) Do(ctx context.Context, _ Request) (Result, error) {
	t.calls.Add(1)
	<-ctx.Done()
	return Result{}, ctx.Err()
}

type stableBlockingFactory struct {
	fakeRequestFactory
	calls atomic.Int64
}

func (f *stableBlockingFactory) NewRequest(ctx context.Context, _ Operation, _ uint64) (Request, error) {
	f.calls.Add(1)
	<-ctx.Done()
	return Request{}, ctx.Err()
}

type stableTimingErrorTarget struct{ fakeTarget }

func (t *stableTimingErrorTarget) Do(ctx context.Context, request Request) (Result, error) {
	result, err := t.fakeTarget.Do(ctx, request)
	result.TimingError = "injected timing probe"
	return result, err
}

type stableSocketFactory struct {
	openErr    error
	emptyScope bool
}

func (f stableSocketFactory) Open(context.Context, WebSocketRequest) (WebSocketConnection, error) {
	if f.openErr != nil {
		return WebSocketConnection{}, f.openErr
	}
	evidence := "synthetic scope"
	if f.emptyScope {
		evidence = ""
	}
	return WebSocketConnection{Client: stableSocketClient{}, Authorized: true, ScopeEvidence: evidence}, nil
}

type stableSocketClient struct{}

func (stableSocketClient) Receive(ctx context.Context) (WebSocketEvent, error) {
	<-ctx.Done()
	return WebSocketEvent{}, ctx.Err()
}
func (stableSocketClient) Close() error { return nil }

type stableSlowVerifyAdapter struct{ fakeLargeAdapter }

func (a *stableSlowVerifyAdapter) VerifyAtomicity(ctx context.Context, _ LargeOperationRequest) (AtomicityEvidence, error) {
	select {
	case <-ctx.Done():
		return AtomicityEvidence{}, ctx.Err()
	case <-time.After(80 * time.Millisecond):
		return AtomicityEvidence{}, errors.New("maintenance probe exceeded its deadline")
	}
}
