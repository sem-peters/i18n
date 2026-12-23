package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

func TestColdExportStabilizationTenHTTP500sRemainSamplesButFail(t *testing.T) {
	fixture := newColdStabilizationFixture()
	fixture.target.do = func(_ context.Context, request Request) (Result, error) {
		result := coldStabilizationValidResult(request)
		result.StatusCode = 500
		return result, nil
	}

	summary, samples := runColdStabilizationReference(t, fixture, time.Second)
	requireColdStabilizationFailure(t, summary, samples, 10, 10)
	if summary.P95Rank != 10 || len(summary.SortedDurationsNanos) != 10 || summary.P95Nanos != summary.SortedDurationsNanos[9] {
		t.Fatalf("failed exports were not retained in nearest-rank samples: %+v", summary)
	}
	if got := summary.Checks["no_reset_request_export_errors"].Status; got != CheckFail {
		t.Fatalf("HTTP 500 error check = %q, want %q", got, CheckFail)
	}
	for i, sample := range samples {
		if !sample.ExportAttempted || !sample.IncludedInPercentile || sample.Good || sample.StatusCode != 500 {
			t.Errorf("sample %d = %+v, want attempted, included, not good, HTTP 500", i+1, sample)
		}
	}
}

func TestColdExportStabilizationInvalidResetAbortsBeforeExport(t *testing.T) {
	tests := []struct {
		name     string
		evidence ColdResetEvidence
		err      error
	}{
		{name: "incomplete evidence", evidence: ColdResetEvidence{}},
		{name: "reset error", evidence: coldStabilizationValidReset(), err: errors.New("injected reset failure")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newColdStabilizationFixture()
			fixture.resetter.evidence = test.evidence
			fixture.resetter.err = test.err

			summary, samples := runColdStabilizationReference(t, fixture, time.Second)
			requireColdStabilizationFailure(t, summary, samples, 0, 0)
			if fixture.target.calls != 0 {
				t.Fatalf("target calls = %d, want no export after invalid reset", fixture.target.calls)
			}
			for i, sample := range samples {
				if sample.ExportAttempted || sample.IncludedInPercentile || sample.ResetError == "" {
					t.Errorf("sample %d = %+v, want reset failure without export or percentile inclusion", i+1, sample)
				}
			}
		})
	}
}

func TestColdExportStabilizationTimeoutRemainsSampleButFails(t *testing.T) {
	fixture := newColdStabilizationFixture()
	fixture.target.do = func(ctx context.Context, _ Request) (Result, error) {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}

	summary, samples := runColdStabilizationReference(t, fixture, time.Millisecond)
	requireColdStabilizationFailure(t, summary, samples, 10, 10)
	if got := summary.Checks["no_timeouts"].Status; got != CheckFail {
		t.Fatalf("timeout check = %q, want %q", got, CheckFail)
	}
	for i, sample := range samples {
		if !sample.Timeout || sample.Good || !sample.IncludedInPercentile {
			t.Errorf("sample %d = %+v, want included timeout that is not good", i+1, sample)
		}
	}
}

func TestColdExportStabilizationMalformedPayloadRemainsSampleButFails(t *testing.T) {
	fixture := newColdStabilizationFixture()
	fixture.target.do = func(_ context.Context, request Request) (Result, error) {
		result := coldStabilizationValidResult(request)
		result.PayloadSHA256 = "malformed-payload"
		return result, nil
	}

	summary, samples := runColdStabilizationReference(t, fixture, time.Second)
	requireColdStabilizationFailure(t, summary, samples, 10, 10)
	if got := summary.Checks["canonical_contract"].Status; got != CheckFail {
		t.Fatalf("canonical contract check = %q, want %q", got, CheckFail)
	}
	for i, sample := range samples {
		if sample.Good || sample.ContractError == "" || !sample.IncludedInPercentile {
			t.Errorf("sample %d = %+v, want included malformed payload that is not good", i+1, sample)
		}
	}
}

func TestColdExportStabilizationInvalidKernelTimingRemainsSampleButFails(t *testing.T) {
	fixture := newColdStabilizationFixture()
	fixture.target.do = func(_ context.Context, request Request) (Result, error) {
		result := coldStabilizationValidResult(request)
		result.ServerTiming.FinalByteHandedToKernel = false
		return result, nil
	}

	summary, samples := runColdStabilizationReference(t, fixture, time.Second)
	requireColdStabilizationFailure(t, summary, samples, 10, 10)
	if got := summary.Checks["kernel_timing_complete"].Status; got == CheckPass {
		t.Fatal("invalid kernel timing passed the kernel-timing check")
	}
	for i, sample := range samples {
		if sample.Good || !sample.IncludedInPercentile {
			t.Errorf("sample %d = %+v, want included invalid timing that is not good", i+1, sample)
		}
	}
}

// TestColdExportStabilizationValidMechanicsAreNonReference is a positive
// mechanics control only. Its synthetic identity and smoke mode expressly do
// not constitute reference performance evidence.
func TestColdExportStabilizationValidMechanicsAreNonReference(t *testing.T) {
	fixture := newColdStabilizationFixture()
	fixture.target.identity.Synthetic = true
	fixture.target.identity.ServerVersion = "synthetic-mechanics"
	fixture.target.identity.Node = "not-a-reference-node"

	var raw bytes.Buffer
	cfg := SmokeColdExportConfig()
	cfg.Backend = "sqlite"
	cfg.RawSamples = &raw
	cfg.Now = coldStabilizationClock()
	summary, err := RunColdExports(context.Background(), cfg, fixture.target, fixture.requests, fixture.resetter)
	if err != nil {
		t.Fatalf("RunColdExports smoke mechanics: %v", err)
	}
	samples := coldStabilizationDecodeSamples(t, raw.Bytes())
	if summary.Mode != ModeSmoke || !summary.Synthetic || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("smoke mechanics produced a reference claim: %+v", summary)
	}
	if summary.RunsAttempted != 10 || summary.RunsIncluded != 10 || summary.P95Rank != 10 || len(samples) != 10 {
		t.Fatalf("smoke mechanics did not complete ten samples: %+v", summary)
	}
	for _, name := range []string{"cold_export_p95", "kernel_timing_complete", "reference_identity"} {
		if got := summary.Checks[name].Status; got != CheckNotEvaluated {
			t.Errorf("smoke check %q = %q, want %q", name, got, CheckNotEvaluated)
		}
	}
	for i, sample := range samples {
		if !sample.Good || !sample.IncludedInPercentile {
			t.Errorf("valid mechanics sample %d = %+v, want good and included", i+1, sample)
		}
	}
}

type coldStabilizationFixture struct {
	target   *coldStabilizationTarget
	requests *coldStabilizationRequestFactory
	resetter *coldStabilizationResetter
}

func newColdStabilizationFixture() *coldStabilizationFixture {
	dataset := coldStabilizationDataset()
	return &coldStabilizationFixture{
		target: &coldStabilizationTarget{identity: Identity{
			Backend: "sqlite", ServerVersion: "fault-injection", Node: "not-a-real-node",
			Dataset: dataset, Synthetic: false,
		}},
		requests: &coldStabilizationRequestFactory{dataset: dataset},
		resetter: &coldStabilizationResetter{evidence: coldStabilizationValidReset()},
	}
}

// The non-synthetic identity above only lets fault-injection tests reach the
// reference runner. Independent evidence blockers still prevent acceptance.
func coldStabilizationDataset() DatasetIdentity {
	return DatasetIdentity{
		Schema: "cold-stabilization", ProfileSchemaVersion: 1,
		ProfileVersion: ReferenceProfileVersion, ProfileSHA256: ReferenceProfileSHA256,
		Seed: "cold-stabilization", ContentSHA256: "cold-stabilization", Shape: ModeReference,
		TotalValues: 20000000, ApplicationEnvironments: 100, LogicalKeys: 250000,
		NamespaceValueCount: 4000, EnvironmentValueCount: 200000,
	}
}

func coldStabilizationValidReset() ColdResetEvidence {
	started := time.Unix(50, 0).UTC()
	return ColdResetEvidence{
		ServiceRestarted: true, DatabaseRestarted: true, ApplicationCachesEmptied: true,
		ServiceEvidence: "fault-injection", DatabaseEvidence: "fault-injection", CacheEvidence: "fault-injection",
		Procedure: []string{"service", "database", "cache"}, StartedAt: started, EndedAt: started.Add(time.Millisecond),
	}
}

func coldStabilizationValidResult(request Request) Result {
	headers := time.Unix(100, 0).UTC()
	duration := time.Millisecond
	return Result{
		StatusCode: 200, BytesReceived: 1, PayloadSHA256: request.ExpectedPayloadSHA256,
		ValueCount: request.ExpectedValueCount, AllPresentNonEmpty: true,
		Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity,
		ServerTiming: &ServerTiming{
			Basis: TimingKernelFinalByte, HeadersParsedAt: headers, FinalByteAt: headers.Add(duration),
			DurationNanos: duration.Nanoseconds(), FinalByteHandedToKernel: true,
			HeadersParsedEvidence: "fault-injection", FinalByteEvidence: "fault-injection",
		},
	}
}

func coldStabilizationClock() func() time.Time {
	current := time.Unix(1000, 0).UTC()
	return func() time.Time {
		now := current
		current = current.Add(time.Millisecond)
		return now
	}
}

func runColdStabilizationReference(t *testing.T, fixture *coldStabilizationFixture, requestTimeout time.Duration) (ColdExportSummary, []RawColdExportSample) {
	t.Helper()
	var raw bytes.Buffer
	cfg := ReferenceColdExportConfig()
	cfg.Backend = "sqlite"
	cfg.RawSamples = &raw
	cfg.RequestTimeout = requestTimeout
	cfg.Now = coldStabilizationClock()
	summary, err := RunColdExports(context.Background(), cfg, fixture.target, fixture.requests, fixture.resetter)
	if err != nil {
		t.Fatalf("RunColdExports reference fault injection: %v", err)
	}
	return summary, coldStabilizationDecodeSamples(t, raw.Bytes())
}

func requireColdStabilizationFailure(t *testing.T, summary ColdExportSummary, samples []RawColdExportSample, attempts, included int) {
	t.Helper()
	if summary.AcceptanceEligible || summary.PerformanceStatus != CheckFail {
		t.Fatalf("failed reference run produced status/eligibility %q/%t", summary.PerformanceStatus, summary.AcceptanceEligible)
	}
	if got := summary.Checks["ten_successful_exports"].Status; got != CheckFail {
		t.Fatalf("ten-successful-exports check = %q, want %q", got, CheckFail)
	}
	if summary.RunsAttempted != attempts || summary.RunsIncluded != included || len(summary.DurationsNanos) != included {
		t.Fatalf("attempts/included/durations = %d/%d/%d, want %d/%d/%d", summary.RunsAttempted, summary.RunsIncluded, len(summary.DurationsNanos), attempts, included, included)
	}
	if len(samples) != 10 {
		t.Fatalf("raw samples = %d, want 10", len(samples))
	}
}

func coldStabilizationDecodeSamples(t *testing.T, data []byte) []RawColdExportSample {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	var samples []RawColdExportSample
	for {
		var sample RawColdExportSample
		err := decoder.Decode(&sample)
		if errors.Is(err, io.EOF) {
			return samples
		}
		if err != nil {
			t.Fatalf("decode raw cold-export sample: %v", err)
		}
		samples = append(samples, sample)
	}
}

type coldStabilizationTarget struct {
	identity Identity
	do       func(context.Context, Request) (Result, error)
	calls    int
}

func (t *coldStabilizationTarget) BenchmarkIdentity(context.Context) (Identity, error) {
	return t.identity, nil
}

func (t *coldStabilizationTarget) Do(ctx context.Context, request Request) (Result, error) {
	t.calls++
	if t.do != nil {
		return t.do(ctx, request)
	}
	return coldStabilizationValidResult(request), nil
}

type coldStabilizationRequestFactory struct {
	dataset DatasetIdentity
}

func (f *coldStabilizationRequestFactory) DatasetIdentity() DatasetIdentity {
	return f.dataset
}

func (f *coldStabilizationRequestFactory) NewRequest(_ context.Context, operation Operation, sequence uint64) (Request, error) {
	return Request{
		Operation: operation, Sequence: sequence, Application: "app00", Environment: "development",
		Format: FormatCanonicalJSON, ContentEncoding: EncodingIdentity,
		ExpectedPayloadSHA256: "expected-canonical-payload", ExpectedValueCount: 200000,
		ExpectAllPresentNonEmpty: true,
	}, nil
}

type coldStabilizationResetter struct {
	evidence ColdResetEvidence
	err      error
	calls    int
}

func (r *coldStabilizationResetter) ColdReset(context.Context) (ColdResetEvidence, error) {
	r.calls++
	return r.evidence, r.err
}
