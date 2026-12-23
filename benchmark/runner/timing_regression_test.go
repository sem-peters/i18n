package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func TestOperationLatencyUsesValidKernelResult(t *testing.T) {
	client := 2 * time.Second
	result := Result{ServerTiming: &ServerTiming{
		Basis: TimingKernelFinalByte, HeadersParsedAt: time.Unix(10, 0), FinalByteAt: time.Unix(10, 25_000_000),
		DurationNanos: 25 * time.Millisecond.Nanoseconds(), FinalByteHandedToKernel: true,
		HeadersParsedEvidence: "header-proof", FinalByteEvidence: "final-byte-proof",
	}}
	duration, basis := operationLatency(result, client)
	if duration != 25*time.Millisecond || basis != TimingKernelFinalByte {
		t.Fatalf("valid kernel operationLatency = %s/%q, want 25ms/%q", duration, basis, TimingKernelFinalByte)
	}
	result.ServerTiming.Synthetic = true
	duration, basis = operationLatency(result, client)
	if duration != client || basis != TimingClientObserved {
		t.Fatalf("synthetic operationLatency = %s/%q, want explicitly client-observed %s", duration, basis, client)
	}
	duration, basis = operationLatency(Result{}, client)
	if duration != client || basis != TimingClientObserved {
		t.Fatalf("missing operationLatency = %s/%q, want explicitly client-observed %s", duration, basis, client)
	}
}

func TestSustainedNamespaceP95CheckUsesServerDistribution(t *testing.T) {
	summary := OperationSummary{
		LatencySamples: 10, KernelTimingSamples: 10,
		P95Nanos:           500 * time.Millisecond.Nanoseconds(),
		ServerLatencyNanos: make([]int64, 10), SortedServerLatencyNanos: make([]int64, 10),
		ServerP95Nanos: 100 * time.Millisecond.Nanoseconds(),
	}
	check := sustainedNamespaceP95Check(true, summary)
	if check.Status != CheckPass || check.Actual != 100*time.Millisecond.Nanoseconds() {
		t.Fatalf("server-basis p95 check = %+v, want pass on 100ms server rather than 500ms client", check)
	}
	summary.ServerP95Nanos = 150 * time.Millisecond.Nanoseconds()
	summary.P95Nanos = time.Millisecond.Nanoseconds()
	if check := sustainedNamespaceP95Check(true, summary); check.Status != CheckFail {
		t.Fatalf("150ms server boundary passed while client time was 1ms: %+v", check)
	}
	summary.KernelTimingSamples = 9
	if check := sustainedNamespaceP95Check(true, summary); check.Status != CheckNotEvaluated {
		t.Fatalf("incomplete kernel distribution was evaluated: %+v", check)
	}
}

func TestColdExportP95CheckUsesServerDistribution(t *testing.T) {
	summary := ColdExportSummary{
		RunsIncluded: 10, P95Nanos: 2 * time.Second.Nanoseconds(),
		ServerDurationsNanos: make([]int64, 10), SortedServerDurationsNanos: make([]int64, 10),
		ServerP95Nanos: 50 * time.Millisecond.Nanoseconds(),
	}
	check := coldExportP95Check(true, summary)
	if check.Status != CheckPass || check.Actual != 50*time.Millisecond.Nanoseconds() {
		t.Fatalf("cold server-basis check = %+v, want pass on 50ms server rather than 2s client", check)
	}
	summary.ServerP95Nanos = time.Second.Nanoseconds()
	summary.P95Nanos = time.Millisecond.Nanoseconds()
	if check := coldExportP95Check(true, summary); check.Status != CheckFail {
		t.Fatalf("1s server boundary passed while client time was 1ms: %+v", check)
	}
	summary.SortedServerDurationsNanos = make([]int64, 9)
	if check := coldExportP95Check(true, summary); check.Status != CheckNotEvaluated {
		t.Fatalf("incomplete cold server distribution was evaluated: %+v", check)
	}
}

func TestSustainedRawAndSortedTimingBasesRemainSeparate(t *testing.T) {
	var raw bytes.Buffer
	r := newTimingRegressionRunner(&raw)
	op := OperationNamespaceRead
	sequence := uint64(0)
	scheduled := time.Unix(1_000, 0).UTC()
	started := scheduled.Add(time.Second)
	ended := scheduled.Add(2 * time.Second)
	request := Request{
		Operation: op, Sequence: sequence, Subject: "0", Application: "app", Environment: "env", Namespace: "ns",
		Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity,
		ExpectedPayloadSHA256: "payload", ExpectedValueCount: 4, ExpectAllPresentNonEmpty: true,
	}
	headers := scheduled.Add(500 * time.Millisecond)
	result := Result{
		StatusCode: 200, Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity,
		PayloadSHA256: "payload", ValueCount: 4, AllPresentNonEmpty: true,
		ServerTiming: &ServerTiming{
			Basis: TimingKernelFinalByte, HeadersParsedAt: headers, FinalByteAt: headers.Add(25 * time.Millisecond),
			DurationNanos: 25 * time.Millisecond.Nanoseconds(), FinalByteHandedToKernel: true,
			HeadersParsedEvidence: "header-proof", FinalByteEvidence: "final-byte-proof",
		},
	}
	if err := r.coverage.offer(op, sequence, 0); err != nil {
		t.Fatal(err)
	}
	if err := r.coverage.attempt(request, op, sequence, 0); err != nil {
		t.Fatal(err)
	}
	r.recordTarget(op, request, result, nil, false, sequence, 0, 0, scheduled, started, ended, true)
	summary := r.summary(Identity{Synthetic: true}, nil, scheduled, ended, nil)
	operation := summary.Operations[string(op)]
	if operation.P95Nanos != 2*time.Second.Nanoseconds() || operation.LatencyBasis != TimingClientObserved ||
		operation.ServerP95Nanos != 25*time.Millisecond.Nanoseconds() || operation.ServerLatencyBasis != TimingKernelFinalByte {
		t.Fatalf("timing distributions were mixed: %+v", operation)
	}
	if len(operation.SortedLatencyNanos) != 1 || operation.SortedLatencyNanos[0] != 2*time.Second.Nanoseconds() ||
		len(operation.ServerLatencyNanos) != 1 || operation.ServerLatencyNanos[0] != 25*time.Millisecond.Nanoseconds() ||
		len(operation.SortedServerLatencyNanos) != 1 || operation.SortedServerLatencyNanos[0] != 25*time.Millisecond.Nanoseconds() {
		t.Fatalf("raw/sorted durations were not published: %+v", operation)
	}
	encoded, err := json.Marshal(operation)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"sorted_latency_nanos":[2000000000]`, `"sorted_server_latency_nanos":[25000000]`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("operation JSON missing %s: %s", fragment, encoded)
		}
	}
	var sample RawSample
	if err := json.Unmarshal(bytes.TrimSpace(raw.Bytes()), &sample); err != nil {
		t.Fatal(err)
	}
	if sample.ClientDurationNanos != 2*time.Second.Nanoseconds() || sample.LatencyBasis != TimingClientObserved ||
		sample.ServerDurationNanos == nil || *sample.ServerDurationNanos != 25*time.Millisecond.Nanoseconds() ||
		sample.ServerDurationBasis != TimingKernelFinalByte {
		t.Fatalf("raw timing bases = %+v", sample)
	}
	if summary.Synthetic != true || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("timing mechanics produced an acceptance claim: %+v", summary)
	}
	verifyRawCoverage(t, raw.Bytes(), summary.RawSamples, summary.Coverage, summary.SubjectCoverage)
}

func newTimingRegressionRunner(raw *bytes.Buffer) *sustainedRunner {
	counts := make(map[Operation]*operationCounts)
	for _, op := range []Operation{OperationNamespaceRead, OperationMetadataRead, OperationSingleValueWrite} {
		counts[op] = &operationCounts{}
	}
	counts[OperationNamespaceRead].scheduled = 1
	counts[OperationNamespaceRead].offered = 1
	counts[OperationNamespaceRead].dispatched = 1
	counts[OperationNamespaceRead].started = 1
	return &sustainedRunner{
		cfg: SustainedConfig{
			Mode: ModeSmoke, Backend: "sqlite", Duration: time.Second, Interval: time.Second,
			RequestsPerInterval: 1, NamespaceReads: 1, MaxDispatchLag: 2 * time.Second,
		},
		raw: NewRawWriter(raw), rawWS: NewRawWriter(io.Discard),
		samples: make(map[Operation][]int64), serverSamples: make(map[Operation][]int64),
		kernelSamples: make(map[Operation]int), fallbackSamples: make(map[Operation]int), counts: counts,
		intervals:    []IntervalEvidence{{Interval: 0, Scheduled: 1, Offered: 1, Dispatched: 1, Started: 1}},
		intervalDone: make(map[int]int), intervalCounts: map[int]*sustainedIntervalCounts{0: {}},
		intervalStartLag: make(map[int]time.Duration), idempotencyKeys: make(map[string]struct{}),
		wsLastSequence: make(map[int]uint64), wsSeenSequences: make(map[int]map[uint64]struct{}),
		wsConnected: make(map[int]bool), wsAuthorized: make(map[int]bool), expectedWSSeq: make(map[uint64]struct{}),
		coverage: newCoverageTracker(),
	}
}
