package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRawSampleZeroOrdinalsAndExactHash(t *testing.T) {
	summary, raw := runRawCoverageWrites(t, 1)
	if !summary.Synthetic || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("synthetic run produced an acceptance claim: %+v", summary)
	}
	digest := sha256.Sum256(raw)
	if summary.RawSamples.Records != 1 || !summary.RawSamples.Included || summary.RawSamples.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("raw evidence does not hash exact NDJSON: %+v", summary.RawSamples)
	}
	objects := decodeRawCoverageObjects(t, raw)
	if len(objects) != 1 {
		t.Fatalf("raw object count = %d, want 1", len(objects))
	}
	for field, want := range map[string]string{
		"sequence": "0", "subject": `"0"`, "operation_ordinal": "0",
		"writeOrdinal": "0", "targetWriteOrdinal": "0",
		"targetAttempted": "true", "targetCompleted": "true", "good": "true",
	} {
		if got := string(objects[0][field]); got != want {
			t.Errorf("raw field %s = %s, want %s", field, got, want)
		}
	}
	var sample RawSample
	if err := json.Unmarshal(bytes.TrimSpace(raw), &sample); err != nil {
		t.Fatal(err)
	}
	if sample.Sequence != 0 || sample.Subject != "0" || sample.OperationOrdinal != 0 ||
		sample.WriteOrdinal == nil || *sample.WriteOrdinal != 0 ||
		sample.TargetWriteOrdinal == nil || *sample.TargetWriteOrdinal != 0 ||
		!sample.TargetAttempted || !sample.TargetCompleted || !sample.Good {
		t.Fatalf("zero-ordinal raw sample = %+v", sample)
	}
	writeCoverage := summary.Coverage.WriteOrdinalCoverage
	if writeCoverage.MinGoodOrdinal == nil || *writeCoverage.MinGoodOrdinal != 0 || writeCoverage.MaxGoodOrdinal == nil || *writeCoverage.MaxGoodOrdinal != 0 {
		t.Fatalf("zero good ordinal bounds were not preserved: %+v", writeCoverage.OrdinalCoverage)
	}
	verifyRawCoverage(t, raw, summary.RawSamples, summary.Coverage, summary.SubjectCoverage)
}

func TestRawSampleExposesLegacyWriteOrdinalMismatchWithoutClaim(t *testing.T) {
	var raw, rawWS bytes.Buffer
	cfg := rawCoverageWriteConfig(&raw, &rawWS, 2)
	factory := &rawCoverageZeroWriteFactory{ordinalRecordingFactory: newRawCoverageOrdinalFactory()}
	summary, err := RunSustained(context.Background(), cfg, newRawCoverageOrdinalTarget(), factory, nil)
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.TotalGood != 2 || !summary.Synthetic || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("legacy smoke behavior changed: %+v", summary)
	}
	objects := decodeRawCoverageObjects(t, raw.Bytes())
	var mismatch *RawSample
	for _, object := range objects {
		encoded, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		var sample RawSample
		if err := json.Unmarshal(encoded, &sample); err != nil {
			t.Fatal(err)
		}
		if sample.Sequence == 1 {
			mismatch = &sample
		}
	}
	if mismatch == nil || mismatch.WriteOrdinal == nil || *mismatch.WriteOrdinal != 1 ||
		mismatch.TargetWriteOrdinal == nil || *mismatch.TargetWriteOrdinal != 0 {
		t.Fatalf("assigned/target write ordinal mismatch was hidden: %+v", mismatch)
	}
	assertRawCoverageError(t, raw.Bytes(), summary.RawSamples, summary.Coverage, summary.SubjectCoverage, "differs from assigned ordinal")
}

func TestRawSampleFailureAndTimeoutOutcomes(t *testing.T) {
	boom := errors.New("injected raw coverage failure")
	tests := []struct {
		name          string
		factory       func() RequestFactory
		target        func() Target
		timeout       time.Duration
		wantAttempted bool
		wantCompleted bool
		wantTimeout   bool
	}{
		{
			name: "construction failure",
			factory: func() RequestFactory {
				return &rawCoverageErrorFactory{err: boom}
			},
			target: func() Target { return &stableCountingTarget{} },
		},
		{
			name:    "target failure",
			factory: func() RequestFactory { return newRawCoverageOrdinalFactory() },
			target: func() Target {
				return &rawCoverageErrorTarget{err: boom}
			},
			wantAttempted: true,
			wantCompleted: true,
		},
		{
			name: "construction timeout",
			factory: func() RequestFactory {
				return &stableBlockingFactory{}
			},
			target:      func() Target { return &stableCountingTarget{} },
			timeout:     10 * time.Millisecond,
			wantTimeout: true,
		},
		{
			name:          "target timeout",
			factory:       func() RequestFactory { return newRawCoverageOrdinalFactory() },
			target:        func() Target { return &stableBlockingTarget{} },
			timeout:       10 * time.Millisecond,
			wantAttempted: true,
			wantCompleted: true,
			wantTimeout:   true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var raw, rawWS bytes.Buffer
			cfg := rawCoverageWriteConfig(&raw, &rawWS, 1)
			if test.timeout > 0 {
				cfg.RequestTimeout = test.timeout
			}
			summary, err := RunSustained(context.Background(), cfg, test.target(), test.factory(), nil)
			if err != nil {
				t.Fatalf("RunSustained: %v", err)
			}
			if !summary.Synthetic || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
				t.Fatalf("synthetic failure produced an acceptance claim: %+v", summary)
			}
			wantTimeouts := int64(0)
			if test.wantTimeout {
				wantTimeouts = 1
			}
			if summary.TotalOffered != 1 || summary.TotalCompleted != 1 || summary.TotalGood != 0 ||
				summary.TotalFailed != 1 || summary.TotalErrors != 1 || summary.TotalTimeouts != wantTimeouts {
				t.Fatalf("failure/timeout accounting changed: %+v", summary)
			}
			operation := summary.Operations[string(OperationSingleValueWrite)]
			if operation.Completed != 1 || operation.Failed != 1 || operation.Errors != 1 ||
				operation.Timeouts != wantTimeouts || operation.LatencySamples != 1 || operation.SaturationFailures != 0 {
				t.Fatalf("operation failure/timeout accounting = %+v", operation)
			}
			wantTargetCount := uint64(0)
			if test.wantAttempted {
				wantTargetCount = 1
			}
			wantCompletedCount := uint64(0)
			if test.wantCompleted {
				wantCompletedCount = 1
			}
			coverage := summary.Coverage
			if coverage.OfferedWriteCount != 1 || coverage.AttemptedWriteCount != wantTargetCount ||
				coverage.CompletedWriteCount != wantCompletedCount || coverage.GoodWriteCount != 0 {
				t.Fatalf("target coverage = %+v", coverage)
			}
			sample := decodeSingleRawCoverageSample(t, raw)
			if sample.TargetAttempted != test.wantAttempted || sample.TargetCompleted != test.wantCompleted ||
				sample.Timeout != test.wantTimeout || sample.Good || sample.Error == "" {
				t.Fatalf("raw failure/timeout outcome = %+v", sample)
			}
			if sample.WriteOrdinal == nil || *sample.WriteOrdinal != 0 {
				t.Fatalf("assigned zero write ordinal missing on failure: %+v", sample)
			}
			if test.wantAttempted {
				if sample.TargetWriteOrdinal == nil || *sample.TargetWriteOrdinal != 0 {
					t.Fatalf("target zero write ordinal missing on failure: %+v", sample)
				}
			} else if sample.TargetWriteOrdinal != nil {
				t.Fatalf("pre-target failure contains a target write ordinal: %+v", sample)
			}
			verifyRawCoverage(t, raw.Bytes(), summary.RawSamples, summary.Coverage, summary.SubjectCoverage)
		})
	}
}

func TestRawCoverageReconciliationIgnoresCompletionOrder(t *testing.T) {
	summary, raw := runRawCoverageWrites(t, 8)
	verifyRawCoverage(t, raw, summary.RawSamples, summary.Coverage, summary.SubjectCoverage)
	objects := decodeRawCoverageObjects(t, raw)
	for left, right := 0, len(objects)-1; left < right; left, right = left+1, right-1 {
		objects[left], objects[right] = objects[right], objects[left]
	}
	reversed := encodeRawCoverageObjects(t, objects)
	if bytes.Equal(raw, reversed) {
		t.Fatal("test did not change completion order")
	}
	reversedEvidence := rawCoverageEvidenceForBytes(reversed)
	if reversedEvidence.SHA256 == summary.RawSamples.SHA256 {
		t.Fatal("reordered sidecar unexpectedly retained its old hash")
	}
	verifyRawCoverage(t, reversed, reversedEvidence, summary.Coverage, summary.SubjectCoverage)
}

func TestRawCoverageRejectsTamperingAndMissingFields(t *testing.T) {
	summary, raw := runRawCoverageWrites(t, 2)
	t.Run("exact hash", func(t *testing.T) {
		objects := decodeRawCoverageObjects(t, raw)
		setRawCoverageField(t, objects[0], "good", false)
		setRawCoverageField(t, objects[0], "error", "tampered outcome")
		mutated := encodeRawCoverageObjects(t, objects)
		assertRawCoverageError(t, mutated, summary.RawSamples, summary.Coverage, summary.SubjectCoverage, "SHA-256")
	})
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, []map[string]json.RawMessage)
		want   string
	}{
		{
			name: "missing zero write ordinal",
			mutate: func(_ *testing.T, objects []map[string]json.RawMessage) {
				delete(objects[0], "writeOrdinal")
			},
			want: `"writeOrdinal"`,
		},
		{
			name: "missing target completed",
			mutate: func(_ *testing.T, objects []map[string]json.RawMessage) {
				delete(objects[0], "targetCompleted")
			},
			want: `"targetCompleted"`,
		},
		{
			name: "missing zero sequence",
			mutate: func(_ *testing.T, objects []map[string]json.RawMessage) {
				delete(objects[0], "sequence")
			},
			want: `"sequence"`,
		},
		{
			name: "repeated write ordinal",
			mutate: func(t *testing.T, objects []map[string]json.RawMessage) {
				// Round-3 Tests minor 2 (pre-existing flake): the raw stream is in
				// completion order, which is nondeterministic under CPU saturation,
				// so objects[0] is not guaranteed to hold write ordinal 0. Hardcoding
				// 0 made this a no-op whenever objects[1] already held ordinal 0.
				// Copy objects[0]'s ordinal identity fields onto objects[1] to force a
				// duplicate write ordinal regardless of stream order.
				for _, field := range []string{"operation_ordinal", "writeOrdinal", "targetWriteOrdinal"} {
					value, ok := objects[0][field]
					if !ok {
						t.Fatalf("objects[0] missing ordinal field %q", field)
					}
					objects[1][field] = value
				}
			},
			want: "WriteOrdinalCoverage",
		},
		{
			name: "good outcome",
			mutate: func(t *testing.T, objects []map[string]json.RawMessage) {
				setRawCoverageField(t, objects[0], "good", false)
				setRawCoverageField(t, objects[0], "error", "tampered outcome")
			},
			want: "GoodWriteCount",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := decodeRawCoverageObjects(t, raw)
			test.mutate(t, objects)
			mutated := encodeRawCoverageObjects(t, objects)
			evidence := rawCoverageEvidenceForBytes(mutated)
			assertRawCoverageError(t, mutated, evidence, summary.Coverage, summary.SubjectCoverage, test.want)
		})
	}
	t.Run("missing record", func(t *testing.T) {
		objects := decodeRawCoverageObjects(t, raw)
		mutated := encodeRawCoverageObjects(t, objects[:1])
		assertRawCoverageError(t, mutated, summary.RawSamples, summary.Coverage, summary.SubjectCoverage, "record count")
	})
	t.Run("coverage hash", func(t *testing.T) {
		tampered := summary.Coverage
		tampered.CoordinateHash = strings.Repeat("0", sha256.Size*2)
		assertRawCoverageError(t, raw, summary.RawSamples, tampered, summary.SubjectCoverage, "CoordinateHash")
	})
	t.Run("coverage missing map", func(t *testing.T) {
		missing := coverageWithoutField(t, summary.Coverage, "localeAttemptCounts")
		assertRawCoverageError(t, raw, summary.RawSamples, missing, summary.SubjectCoverage, "locale attempted/completed count maps are missing")
	})
	t.Run("coverage missing nonzero scalar", func(t *testing.T) {
		missing := coverageWithoutField(t, summary.Coverage, "goodWriteCount")
		assertRawCoverageError(t, raw, summary.RawSamples, missing, summary.SubjectCoverage, "top-level and nested write counts differ")
	})
}

func runRawCoverageWrites(t *testing.T, writes int) (SustainedSummary, []byte) {
	t.Helper()
	var raw, rawWS bytes.Buffer
	cfg := rawCoverageWriteConfig(&raw, &rawWS, writes)
	summary, err := RunSustained(context.Background(), cfg, newRawCoverageOrdinalTarget(), newRawCoverageOrdinalFactory(), nil)
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.TotalOffered != int64(writes) || summary.TotalCompleted != int64(writes) || summary.TotalGood != int64(writes) {
		t.Fatalf("write run accounting = %+v", summary)
	}
	if !summary.Synthetic || summary.AcceptanceEligible || summary.PerformanceStatus != "not_measured" {
		t.Fatalf("synthetic write run produced an acceptance claim: %+v", summary)
	}
	return summary, append([]byte(nil), raw.Bytes()...)
}

func rawCoverageWriteConfig(raw, rawWS *bytes.Buffer, writes int) SustainedConfig {
	cfg := stableSustainedConfig(raw, rawWS)
	cfg.RequestsPerInterval = writes
	cfg.NamespaceReads = 0
	cfg.MetadataReads = 0
	cfg.SingleValueWrites = writes
	cfg.Concurrency = writes
	cfg.RequestTimeout = time.Second
	cfg.Wait = func(context.Context, time.Duration) error { return nil }
	return cfg
}

func newRawCoverageOrdinalFactory() *ordinalRecordingFactory {
	return &ordinalRecordingFactory{
		specs: make(map[uint64]OperationSequence), operations: make(map[uint64]Operation),
	}
}

func newRawCoverageOrdinalTarget() *ordinalRecordingTarget {
	return &ordinalRecordingTarget{
		subjects: make(map[uint64]string), writeOrdinals: make(map[uint64]uint64),
	}
}

type rawCoverageZeroWriteFactory struct {
	*ordinalRecordingFactory
}

func (f *rawCoverageZeroWriteFactory) NewRequestAtOrdinal(ctx context.Context, op Operation, sequence OperationSequence) (Request, error) {
	request, err := f.ordinalRecordingFactory.NewRequestAtOrdinal(ctx, op, sequence)
	request.WriteOrdinal = 0
	return request, err
}

type rawCoverageErrorFactory struct {
	fakeRequestFactory
	err error
}

func (f *rawCoverageErrorFactory) NewRequest(context.Context, Operation, uint64) (Request, error) {
	return Request{}, f.err
}

type rawCoverageErrorTarget struct {
	fakeTarget
	err error
}

func (t *rawCoverageErrorTarget) Do(context.Context, Request) (Result, error) {
	return Result{}, t.err
}

func decodeSingleRawCoverageSample(t *testing.T, raw bytes.Buffer) RawSample {
	t.Helper()
	objects := decodeRawCoverageObjects(t, raw.Bytes())
	if len(objects) != 1 {
		t.Fatalf("raw record count = %d, want 1", len(objects))
	}
	encoded := encodeRawCoverageObjects(t, objects)
	var sample RawSample
	if err := json.Unmarshal(bytes.TrimSpace(encoded), &sample); err != nil {
		t.Fatalf("decode raw sample: %v", err)
	}
	return sample
}

func decodeRawCoverageObjects(t *testing.T, raw []byte) []map[string]json.RawMessage {
	t.Helper()
	trimmed := bytes.TrimSuffix(raw, []byte("\n"))
	lines := bytes.Split(trimmed, []byte("\n"))
	objects := make([]map[string]json.RawMessage, 0, len(lines))
	for i, line := range lines {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(line, &object); err != nil {
			t.Fatalf("decode raw line %d: %v", i+1, err)
		}
		objects = append(objects, object)
	}
	return objects
}

func encodeRawCoverageObjects(t *testing.T, objects []map[string]json.RawMessage) []byte {
	t.Helper()
	var output []byte
	for i, object := range objects {
		line, err := json.Marshal(object)
		if err != nil {
			t.Fatalf("encode raw line %d: %v", i+1, err)
		}
		output = append(output, line...)
		output = append(output, '\n')
	}
	return output
}

func setRawCoverageField(t *testing.T, object map[string]json.RawMessage, field string, value any) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode field %s: %v", field, err)
	}
	object[field] = encoded
}

func rawCoverageEvidenceForBytes(raw []byte) RawEvidence {
	digest := sha256.Sum256(raw)
	return RawEvidence{
		Records: uint64(bytes.Count(raw, []byte("\n"))), SHA256: hex.EncodeToString(digest[:]),
		Format: "ndjson", Included: true,
	}
}

func coverageWithoutField(t *testing.T, coverage CoverageEvidence, field string) CoverageEvidence {
	t.Helper()
	encoded, err := json.Marshal(coverage)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatal(err)
	}
	delete(object, field)
	encoded, err = json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	var missing CoverageEvidence
	if err := json.Unmarshal(encoded, &missing); err != nil {
		t.Fatal(err)
	}
	return missing
}

func verifyRawCoverage(t *testing.T, raw []byte, evidence RawEvidence, coverage CoverageEvidence, subjects []SubjectOperationCoverage) {
	t.Helper()
	if err := VerifyRawCoverageNDJSON(bytes.NewReader(raw), evidence, coverage, subjects); err != nil {
		t.Fatalf("VerifyRawCoverageNDJSON: %v", err)
	}
}

func assertRawCoverageError(t *testing.T, raw []byte, evidence RawEvidence, coverage CoverageEvidence, subjects []SubjectOperationCoverage, want string) {
	t.Helper()
	err := VerifyRawCoverageNDJSON(bytes.NewReader(raw), evidence, coverage, subjects)
	if err == nil {
		t.Fatal("tampered/missing raw coverage evidence was accepted")
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("verification error = %q, want substring %q", err, want)
	}
}
