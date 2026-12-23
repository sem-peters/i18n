package memory

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEvaluateLoadActualEvidencePassesAndUsesTenthOfTenAsP95(t *testing.T) {
	values := []uint64{
		2 * BytesPerGiB,
		BytesPerGiB,
		180 * 1024 * 1024,
		190 * 1024 * 1024,
		200 * 1024 * 1024,
		210 * 1024 * 1024,
		220 * 1024 * 1024,
		230 * 1024 * 1024,
		240 * 1024 * 1024,
		250 * 1024 * 1024,
	}
	collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, values)
	evaluation, err := EvaluateLoad(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusPass || !evaluation.Eligible || !evaluation.Passed || evaluation.Provenance != ProvenanceActual {
		t.Fatalf("actual passing evidence evaluated as %+v", evaluation.Evidence)
	}
	if evaluation.P95Rank != 10 || evaluation.P95Bytes == nil || *evaluation.P95Bytes != 2*BytesPerGiB || evaluation.MaxBytes == nil || *evaluation.MaxBytes != 2*BytesPerGiB {
		t.Fatalf("p95 did not select tenth/maximum: %+v", evaluation)
	}
	if evaluation.ActualSamples != 10 || evaluation.SyntheticSamples != 0 || len(evaluation.SortedSamples) != 10 {
		t.Fatalf("unexpected evidence counts: %+v", evaluation)
	}
	encoded, err := json.Marshal(evaluation)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"status":"pass"`, `"eligible":true`, `"passed":true`, `"provenance":"actual"`, `"p95_rank":10`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("evaluation JSON missing %s: %s", fragment, encoded)
		}
	}
}

func TestEvaluateLoadPublishesAndAcceptsSubIntervalSchedulerDelay(t *testing.T) {
	collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(10, BytesPerGiB))
	collection.Samples[0].Timestamp = collection.Samples[0].ScheduledFor.Add(LoadInterval / 2)
	evaluation, err := EvaluateLoad(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusPass || !collection.Samples[0].Timestamp.Equal(collection.Samples[0].ScheduledFor.Add(LoadInterval/2)) {
		t.Fatalf("sub-interval delay evaluation = %+v", evaluation.Evidence)
	}
}

func TestEvaluateLoadStrictP95AndMaximumThresholds(t *testing.T) {
	t.Run("p95 equal to 3 GiB fails", func(t *testing.T) {
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(10, LoadP95LimitBytes))
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusFail || !evaluation.Eligible || evaluation.Passed || evaluation.P95Bytes == nil || *evaluation.P95Bytes != LoadP95LimitBytes {
			t.Fatalf("p95 boundary evaluation = %+v", evaluation)
		}
		if strings.Contains(strings.Join(evaluation.Reasons, ";"), "maximum") {
			t.Fatalf("3 GiB maximum incorrectly failed the 3.5 GiB check: %v", evaluation.Reasons)
		}
	})

	t.Run("maximum equal to 3.5 GiB fails while p95 passes", func(t *testing.T) {
		values := repeatedValues(20, BytesPerGiB)
		values[19] = LoadMaxLimitBytes
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 20, values)
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusFail || !evaluation.Eligible || evaluation.P95Rank != 19 || evaluation.P95Bytes == nil || *evaluation.P95Bytes != BytesPerGiB || evaluation.MaxBytes == nil || *evaluation.MaxBytes != LoadMaxLimitBytes {
			t.Fatalf("maximum boundary evaluation = %+v", evaluation)
		}
		reasons := strings.Join(evaluation.Reasons, ";")
		if !strings.Contains(reasons, "maximum") || strings.Contains(reasons, "p95") {
			t.Fatalf("unexpected threshold reasons: %v", evaluation.Reasons)
		}
	})
}

func TestEvaluateLoadSyntheticEvidenceNeverPassesCertification(t *testing.T) {
	collection := makeCollection(PhaseLoad, ProvenanceSynthetic, testStart, 10, repeatedValues(10, BytesPerGiB))
	evaluation, err := EvaluateLoad(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.Passed || evaluation.Provenance != ProvenanceSynthetic || evaluation.SyntheticSamples != 10 {
		t.Fatalf("synthetic evidence evaluated as %+v", evaluation.Evidence)
	}
	if evaluation.P95Bytes == nil || *evaluation.P95Bytes != BytesPerGiB {
		t.Fatalf("complete synthetic arithmetic should remain inspectable: %+v", evaluation)
	}
	encoded, err := json.Marshal(evaluation)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"status":"not_eligible"`, `"eligible":false`, `"passed":false`, `"provenance":"synthetic"`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("synthetic evaluation JSON missing %s: %s", fragment, encoded)
		}
	}
}

func TestEvaluateLoadMissingSamplesAndValuesAreNotFailOrPass(t *testing.T) {
	t.Run("absent raw sample", func(t *testing.T) {
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 11, repeatedValues(10, BytesPerGiB))
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.MissingSamples != 1 || evaluation.ReceivedSamples != 10 || evaluation.P95Bytes != nil {
			t.Fatalf("absent sample evaluation = %+v", evaluation)
		}
	})

	t.Run("null total", func(t *testing.T) {
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(10, BytesPerGiB))
		collection.Samples[4].TotalBytes = nil
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MissingValues != 1 || evaluation.P95Bytes != nil {
			t.Fatalf("null total evaluation = %+v", evaluation)
		}
	})

	t.Run("no raw samples", func(t *testing.T) {
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, nil)
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.Provenance != ProvenanceMissing || evaluation.MissingSamples != 10 || evaluation.P95Bytes != nil {
			t.Fatalf("empty collection evaluation = %+v", evaluation)
		}
	})

	t.Run("extra raw sample", func(t *testing.T) {
		collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(11, BytesPerGiB))
		evaluation, err := EvaluateLoad(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.UnexpectedSamples != 1 || evaluation.InvalidSamples == 0 {
			t.Fatalf("extra sample evaluation = %+v", evaluation)
		}
	})
}

func TestEvaluateLoadRejectsInvalidRawEvidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Collection)
	}{
		{name: "wrong sample phase", mutate: func(c *Collection) { c.Samples[0].Phase = PhaseIdle }},
		{name: "mixed provenance", mutate: func(c *Collection) { c.Samples[0].Provenance = ProvenanceSynthetic }},
		{name: "unknown provenance", mutate: func(c *Collection) { c.Samples[0].Provenance = Provenance("unknown") }},
		{name: "total mismatch", mutate: func(c *Collection) { *c.Samples[0].TotalBytes++ }},
		{name: "nested raw paths", mutate: func(c *Collection) { c.Samples[0].Components[1].CgroupPath = "/cgroup/application/database" }},
		{name: "wrong schedule", mutate: func(c *Collection) { c.Samples[0].ScheduledFor = c.Samples[0].ScheduledFor.Add(time.Nanosecond) }},
		{name: "excessive delay", mutate: func(c *Collection) { c.Samples[0].Timestamp = c.Samples[0].ScheduledFor.Add(LoadInterval) }},
		{name: "zero timestamp", mutate: func(c *Collection) { c.Samples[0].Timestamp = time.Time{} }},
		{name: "sample error", mutate: func(c *Collection) { c.Samples[0].Error = "timeout" }},
		{name: "unknown component", mutate: func(c *Collection) { c.Samples[0].Components[1].Component = "other" }},
		{name: "missing component value", mutate: func(c *Collection) { c.Samples[0].Components[1].Bytes = nil }},
		{name: "component value and error", mutate: func(c *Collection) { c.Samples[0].Components[1].Error = "conflicting error" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(10, BytesPerGiB))
			test.mutate(&collection)
			evaluation, err := EvaluateLoad(collection)
			if err != nil {
				t.Fatal(err)
			}
			if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.InvalidSamples == 0 || evaluation.P95Bytes != nil {
				t.Fatalf("invalid evidence evaluation = %+v", evaluation)
			}
		})
	}
}

func TestEvaluateLoadRejectsInvalidCollectionMetadata(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Collection)
	}{
		{name: "wrong interval", mutate: func(c *Collection) { c.IntervalNanos = int64(2 * time.Second) }},
		{name: "load cooldown", mutate: func(c *Collection) { c.CooldownNanos = int64(IdleCooldown) }},
		{name: "different sampling start", mutate: func(c *Collection) { c.SamplingStartedAt = c.SamplingStartedAt.Add(time.Second) }},
		{name: "nested collection boundaries", mutate: func(c *Collection) { c.Boundaries[1].CgroupPath = "/cgroup/application/database" }},
		{name: "collection error", mutate: func(c *Collection) { c.Error = "collection aborted" }},
		{name: "load cooldown reset", mutate: func(c *Collection) { c.CooldownResets = 1 }},
		{name: "zero start", mutate: func(c *Collection) { c.StartedAt = time.Time{} }},
		{name: "invalid provenance", mutate: func(c *Collection) { c.Provenance = ProvenanceMixed }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 10, repeatedValues(10, BytesPerGiB))
			test.mutate(&collection)
			evaluation, err := EvaluateLoad(collection)
			if err != nil {
				t.Fatal(err)
			}
			if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.P95Bytes != nil || len(evaluation.Reasons) == 0 {
				t.Fatalf("invalid metadata evaluation = %+v", evaluation)
			}
		})
	}
}

func TestEvaluateLoadCallValidation(t *testing.T) {
	collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB))
	if _, err := EvaluateLoad(collection); err == nil {
		t.Error("EvaluateLoad accepted idle collection")
	}
	collection = makeCollection(PhaseLoad, ProvenanceActual, testStart, 0, nil)
	if _, err := EvaluateLoad(collection); err == nil {
		t.Error("EvaluateLoad accepted zero expected samples")
	}
}

func TestEvaluateIdleUsesArithmeticMeanNotMaximum(t *testing.T) {
	values := repeatedValues(IdleSampleCount, 0)
	values[14] = 14 * BytesPerGiB
	collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, values)
	evaluation, err := EvaluateIdle(collection)
	if err != nil {
		t.Fatal(err)
	}
	wantMean := float64(14*BytesPerGiB) / 15
	if evaluation.Status != StatusPass || !evaluation.Eligible || !evaluation.Passed || evaluation.MeanBytes == nil || *evaluation.MeanBytes != wantMean {
		t.Fatalf("idle arithmetic mean evaluation = %+v, want mean %v", evaluation, wantMean)
	}
	if evaluation.SumBytes != strconv.FormatUint(14*BytesPerGiB, 10) {
		t.Fatalf("sum = %q", evaluation.SumBytes)
	}
}

func TestEvaluateIdleStrictMeanBoundary(t *testing.T) {
	tests := []struct {
		name       string
		last       uint64
		wantStatus Status
	}{
		{name: "one byte below limit sum passes", last: BytesPerGiB - 1, wantStatus: StatusPass},
		{name: "equal mean fails", last: BytesPerGiB, wantStatus: StatusFail},
		{name: "one byte above limit sum fails", last: BytesPerGiB + 1, wantStatus: StatusFail},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := repeatedValues(IdleSampleCount, BytesPerGiB)
			values[14] = test.last
			collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, values)
			evaluation, err := EvaluateIdle(collection)
			if err != nil {
				t.Fatal(err)
			}
			if evaluation.Status != test.wantStatus || !evaluation.Eligible || evaluation.MeanBytes == nil {
				t.Fatalf("idle boundary evaluation = %+v, want status %s", evaluation, test.wantStatus)
			}
			if test.wantStatus == StatusPass && !evaluation.Passed {
				t.Fatalf("passing idle evidence marked failed: %+v", evaluation.Evidence)
			}
			if test.wantStatus == StatusFail && evaluation.Passed {
				t.Fatalf("failing idle evidence marked passed: %+v", evaluation.Evidence)
			}
		})
	}
}

func TestEvaluateIdleSyntheticMissingAndInvalidWindowsAreIneligible(t *testing.T) {
	t.Run("synthetic", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceSynthetic, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.Passed || evaluation.MeanBytes == nil || evaluation.SyntheticSamples != IdleSampleCount {
			t.Fatalf("synthetic idle evaluation = %+v", evaluation)
		}
	})

	t.Run("missing sample", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount-1, BytesPerGiB/2))
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MissingSamples != 1 || evaluation.MeanBytes != nil {
			t.Fatalf("missing idle sample evaluation = %+v", evaluation)
		}
	})

	t.Run("null value", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		collection.Samples[0].TotalBytes = nil
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MissingValues != 1 || evaluation.MeanBytes != nil {
			t.Fatalf("null idle value evaluation = %+v", evaluation)
		}
	})

	t.Run("short cooldown", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		collection.SamplingStartedAt = collection.StartedAt.Add(29 * time.Minute)
		for i := range collection.Samples {
			slot := collection.SamplingStartedAt.Add(time.Duration(i+1) * IdleInterval)
			collection.Samples[i].ScheduledFor = slot
			collection.Samples[i].Timestamp = slot
		}
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MeanBytes != nil || !strings.Contains(strings.Join(evaluation.Reasons, ";"), "before 30 minutes") {
			t.Fatalf("short cooldown evaluation = %+v", evaluation)
		}
	})

	t.Run("traffic aborted collection", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		collection.Error = ErrTrafficDuringCollection.Error()
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MeanBytes != nil {
			t.Fatalf("aborted idle collection evaluation = %+v", evaluation)
		}
	})

	t.Run("wrong expected count", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount-1, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MeanBytes != nil {
			t.Fatalf("wrong idle count evaluation = %+v", evaluation)
		}
	})

	t.Run("wrong interval", func(t *testing.T) {
		collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, BytesPerGiB/2))
		collection.IntervalNanos = int64(time.Second)
		evaluation, err := EvaluateIdle(collection)
		if err != nil {
			t.Fatal(err)
		}
		if evaluation.Status != StatusNotEligible || evaluation.MeanBytes != nil {
			t.Fatalf("wrong idle interval evaluation = %+v", evaluation)
		}
	})
}

func TestEvaluateIdleExactSumDoesNotOverflow(t *testing.T) {
	collection := makeCollection(PhaseIdle, ProvenanceActual, testStart, IdleSampleCount, repeatedValues(IdleSampleCount, math.MaxUint64))
	evaluation, err := EvaluateIdle(collection)
	if err != nil {
		t.Fatal(err)
	}
	wantSum := new(big.Int).Mul(big.NewInt(IdleSampleCount), new(big.Int).SetUint64(math.MaxUint64))
	if evaluation.Status != StatusFail || !evaluation.Eligible || evaluation.SumBytes != wantSum.String() || evaluation.MeanBytes == nil {
		t.Fatalf("large idle sum evaluation = %+v, want sum %s", evaluation, wantSum.String())
	}
}

func TestEvaluateIdleCallValidation(t *testing.T) {
	collection := makeCollection(PhaseLoad, ProvenanceActual, testStart, 1, []uint64{1})
	if _, err := EvaluateIdle(collection); err == nil {
		t.Error("EvaluateIdle accepted load collection")
	}
}

func TestStatusFailRequiresEligibleActualEvidence(t *testing.T) {
	// A synthetic collection over a threshold is still not an actual hardware
	// failure; it is simply ineligible evidence.
	collection := makeCollection(PhaseLoad, ProvenanceSynthetic, testStart, 10, repeatedValues(10, LoadMaxLimitBytes))
	evaluation, err := EvaluateLoad(collection)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Status != StatusNotEligible || evaluation.Eligible || evaluation.Passed {
		t.Fatalf("synthetic threshold result = %+v", evaluation.Evidence)
	}
}
