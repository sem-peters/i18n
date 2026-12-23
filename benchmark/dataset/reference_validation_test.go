package dataset

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"
)

// TestPERF001_ReferenceValidationOptIn streams all 20,000,000 reference values
// only when I18N_DATASET_FULL_VALIDATION=1. Set I18N_DATASET_EVIDENCE_OUTPUT to
// a path to write the complete observed histograms and fingerprint as JSON.
func TestPERF001_ReferenceValidationOptIn(t *testing.T) {
	if os.Getenv("I18N_DATASET_FULL_VALIDATION") != "1" {
		t.Skip("set I18N_DATASET_FULL_VALIDATION=1 to run the full PERF-001 validation")
	}
	generator, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := generator.Validate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Complete || !summary.Valid || !summary.AllPresent || !summary.AllNonEmpty || !summary.AllInitialRevision {
		t.Fatalf("reference validation failed: %+v", summary)
	}
	if summary.TotalValues != 20000000 || summary.LogicalKeys != 250000 || summary.UniqueKeys != 250000 ||
		summary.InitialRevisionValues != 20000000 || len(summary.PerApplicationEnvironment) != 100 || len(summary.PerNamespace) != 5000 {
		t.Fatalf("reference counts failed: %+v", summary)
	}
	for _, scope := range summary.PerApplicationEnvironment {
		if scope.Values != 200000 || scope.Keys != 10000 || scope.ExpectedValues != 200000 || scope.ExpectedKeys != 10000 {
			t.Errorf("invalid application-environment scope: %+v", scope)
		}
	}
	for _, scope := range summary.PerNamespace {
		if scope.Values != 4000 || scope.Keys != 200 || scope.ExpectedValues != 4000 || scope.ExpectedKeys != 200 {
			t.Errorf("invalid namespace scope: %+v", scope)
		}
	}
	if summary.MissingValues != 0 || summary.EmptyValues != 0 || summary.InvalidKeys != 0 || summary.InvalidKeySuffixes != 0 ||
		summary.DuplicateKeys != 0 || summary.UnstableKeys != 0 || summary.InvalidUTF8Values != 0 || summary.InvalidRevisionValues != 0 {
		t.Errorf("reference validation findings: %+v", summary)
	}
	if summary.ValueByteSizeHistogram.Count != 20000000 || summary.KeyLengthHistogram.Count != 250000 {
		t.Fatalf("histogram counts = %d/%d", summary.ValueByteSizeHistogram.Count, summary.KeyLengthHistogram.Count)
	}

	// Fresh normative v2 fingerprint. Older numeric-seed/SplitMix fingerprints
	// and the pre-profile-source-identity fingerprint are deliberately stale.
	const wantFingerprint = "70b724a328867363c9a8f1c4e0452ad815ef8225fb4a3b09231c30bd037005d4"
	if summary.ContentFingerprint != wantFingerprint {
		t.Errorf("reference fingerprint = %s, want %s", summary.ContentFingerprint, wantFingerprint)
	}
	const wantRecordFingerprint = "587ed58f88c09ddbc1b8f1dca4667b54b044afc4d1c535bd0469df7f0a0295ea"
	if summary.RecordFingerprint != wantRecordFingerprint {
		t.Errorf("record fingerprint changed across profile-only migration: got %s, want stable %s", summary.RecordFingerprint, wantRecordFingerprint)
	}
	assertHistogramSummary(t, "values", summary.ValueByteSizeHistogram, 32, 1023, 84.26279609999871, 55, 238, 494)
	assertHistogramSummary(t, "keys", summary.KeyLengthHistogram, 8, 96, 16.720895999999943, 13, 46, 75)

	// These are exact observed counts from the pinned full run. The expected
	// probabilities account for byte%100 residue multiplicity over 0..255;
	// they are not the nominal SharePercent labels in the profile table.
	valueCounts := map[[2]int]int64{
		{32, 63}: 13749558, {64, 127}: 3905844, {128, 255}: 1563327,
		{256, 511}: 624139, {512, 1023}: 157132,
	}
	valueProbabilities := map[[2]int]float64{
		{32, 63}: 176.0 / 256.0, {64, 127}: 50.0 / 256.0, {128, 255}: 20.0 / 256.0,
		{256, 511}: 8.0 / 256.0, {512, 1023}: 2.0 / 256.0,
	}
	for lengthRange, want := range valueCounts {
		got := countLengthRange(summary.ValueByteSizeHistogram, lengthRange)
		if got != want {
			t.Errorf("value range %v count = %d, want %d", lengthRange, got, want)
		}
		assertModuloProbability(t, "value", lengthRange, got, summary.TotalValues, valueProbabilities[lengthRange])
	}
	keyCounts := map[[2]int]int64{
		{8, 15}: 191032, {16, 31}: 39181, {32, 63}: 15882, {64, 96}: 3905,
	}
	keyProbabilities := map[[2]int]float64{
		{8, 15}: 196.0 / 256.0, {16, 31}: 40.0 / 256.0,
		{32, 63}: 16.0 / 256.0, {64, 96}: 4.0 / 256.0,
	}
	for lengthRange, want := range keyCounts {
		got := countLengthRange(summary.KeyLengthHistogram, lengthRange)
		if got != want {
			t.Errorf("key range %v count = %d, want %d", lengthRange, got, want)
		}
		assertModuloProbability(t, "key", lengthRange, got, summary.LogicalKeys, keyProbabilities[lengthRange])
	}

	evidence, err := json.Marshal(struct {
		Fingerprint       string    `json:"fingerprint"`
		RecordFingerprint string    `json:"record_fingerprint"`
		Values            Histogram `json:"values"`
		Keys              Histogram `json:"keys"`
	}{
		Fingerprint: summary.ContentFingerprint, RecordFingerprint: summary.RecordFingerprint,
		Values: summary.ValueByteSizeHistogram, Keys: summary.KeyLengthHistogram,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("reference fingerprint=%s record_fingerprint=%s value min/max/mean/p50/p95/p99=%d/%d/%g/%d/%d/%d key=%d/%d/%g/%d/%d/%d",
		summary.ContentFingerprint, summary.RecordFingerprint,
		summary.ValueByteSizeHistogram.Min, summary.ValueByteSizeHistogram.Max, summary.ValueByteSizeHistogram.Mean,
		summary.ValueByteSizeHistogram.P50, summary.ValueByteSizeHistogram.P95, summary.ValueByteSizeHistogram.P99,
		summary.KeyLengthHistogram.Min, summary.KeyLengthHistogram.Max, summary.KeyLengthHistogram.Mean,
		summary.KeyLengthHistogram.P50, summary.KeyLengthHistogram.P95, summary.KeyLengthHistogram.P99)
	if path := os.Getenv("I18N_DATASET_EVIDENCE_OUTPUT"); path != "" {
		if err := os.WriteFile(path, evidence, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertHistogramSummary(t *testing.T, name string, histogram Histogram, min, max int, mean float64, p50, p95, p99 int) {
	t.Helper()
	if histogram.Min != min || histogram.Max != max || math.Abs(histogram.Mean-mean) > 1e-12 ||
		histogram.P50 != p50 || histogram.P95 != p95 || histogram.P99 != p99 || histogram.PercentileMethod != NearestRankMethod {
		t.Errorf("%s histogram summary = %+v", name, histogram)
	}
}

func countLengthRange(histogram Histogram, lengthRange [2]int) int64 {
	var count int64
	for _, bucket := range histogram.Buckets {
		if bucket.Length >= lengthRange[0] && bucket.Length <= lengthRange[1] {
			count += bucket.Count
		}
	}
	return count
}

func assertModuloProbability(t *testing.T, name string, lengthRange [2]int, count, total int64, expected float64) {
	t.Helper()
	actual := float64(count) / float64(total)
	if math.Abs(actual-expected) > 0.002 {
		t.Errorf("%s range %v probability = %.8f, want byte-modulo expectation %.8f", name, lengthRange, actual, expected)
	}
}
