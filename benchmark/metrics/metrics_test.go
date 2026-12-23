package metrics_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/metrics"
)

func TestP95OfTenSelectsTenthSortedMaximum(t *testing.T) {
	raw := []int{7, 2, 10, 4, 1, 9, 3, 8, 5, 6}
	original := append([]int(nil), raw...)

	summary, err := metrics.SummarizeValues(raw, 0.95)
	if err != nil {
		t.Fatalf("SummarizeValues() error = %v", err)
	}
	if summary.PercentileRank != 10 {
		t.Fatalf("rank = %d, want 10", summary.PercentileRank)
	}
	if summary.PercentileValue != 10 || summary.Max != 10 {
		t.Fatalf("p95 = %d, max = %d; want both 10", summary.PercentileValue, summary.Max)
	}
	if want := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !reflect.DeepEqual(summary.SortedSamples, want) {
		t.Fatalf("sorted samples = %v, want %v", summary.SortedSamples, want)
	}
	if summary.Min != 1 || summary.Mean != 5.5 || summary.SampleCount != 10 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if !reflect.DeepEqual(raw, original) {
		t.Fatalf("input mutated: got %v, want %v", raw, original)
	}

	summary.SortedSamples[0] = 999
	if !reflect.DeepEqual(raw, original) {
		t.Fatalf("summary aliases caller input: got %v, want %v", raw, original)
	}
}

func TestNearestRankUsesCeilAndOneBasedRanks(t *testing.T) {
	tests := []struct {
		name      string
		values    []int
		p         float64
		wantRank  int
		wantValue int
	}{
		{name: "one at p95", values: []int{7}, p: 0.95, wantRank: 1, wantValue: 7},
		{name: "ten at p95", values: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, p: 0.95, wantRank: 10, wantValue: 10},
		{name: "twenty at p95", values: makeSequence(20), p: 0.95, wantRank: 19, wantValue: 19},
		{name: "sustained run at p95", values: makeSequence(3600), p: 0.95, wantRank: 3420, wantValue: 3420},
		{name: "three at median", values: []int{4, 8, 15}, p: 0.50, wantRank: 2, wantValue: 8},
		{name: "small positive fraction", values: []int{4, 8, 15}, p: 0.01, wantRank: 1, wantValue: 4},
		{name: "one hundred percent", values: []int{4, 8, 15}, p: 1, wantRank: 3, wantValue: 15},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rank, value, err := metrics.NearestRank(test.values, test.p)
			if err != nil {
				t.Fatalf("NearestRank() error = %v", err)
			}
			if rank != test.wantRank || value != test.wantValue {
				t.Fatalf("NearestRank() = (%d, %d), want (%d, %d)", rank, value, test.wantRank, test.wantValue)
			}
		})
	}
}

func makeSequence(n int) []int {
	values := make([]int, n)
	for i := range values {
		values[i] = i + 1
	}
	return values
}

func TestNearestRankRejectsUnsortedSamples(t *testing.T) {
	if _, _, err := metrics.NearestRank([]int{1, 3, 2}, 0.95); err == nil || !strings.Contains(err.Error(), "sorted ascending") {
		t.Fatalf("NearestRank() error = %v, want ordering error", err)
	}
}

func TestSummarizeRetainsErrorsAndTimeoutsAsSamples(t *testing.T) {
	raw := []metrics.Sample[int]{
		metrics.OKSample(40),
		metrics.ErrorSample(10, errors.New("connection refused")),
		metrics.TimeoutSample(30, context.DeadlineExceeded),
		metrics.OKSample(20),
	}
	original := append([]metrics.Sample[int](nil), raw...)

	summary, err := metrics.Summarize(raw, 0.75)
	if err != nil {
		t.Fatalf("Summarize() error = %v", err)
	}
	if summary.SampleCount != 4 || summary.OKSamples != 2 || summary.ErrorSamples != 1 || summary.TimeoutSamples != 1 {
		t.Fatalf("unexpected outcome counts: %+v", summary)
	}
	if want := []int{10, 20, 30, 40}; !reflect.DeepEqual(summary.SortedSamples, want) {
		t.Fatalf("sorted samples = %v, want all outcomes %v", summary.SortedSamples, want)
	}
	if summary.PercentileRank != 3 || summary.PercentileValue != 30 {
		t.Fatalf("p75 rank/value = %d/%d, want timeout sample at 3/30", summary.PercentileRank, summary.PercentileValue)
	}
	if summary.Min != 10 || summary.Max != 40 || summary.Mean != 25 {
		t.Fatalf("min/max/mean = %d/%d/%v, want 10/40/25", summary.Min, summary.Max, summary.Mean)
	}
	if !reflect.DeepEqual(raw, original) {
		t.Fatalf("raw samples mutated: got %+v, want %+v", raw, original)
	}

	rawJSON, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("json.Marshal(raw) error = %v", err)
	}
	for _, fragment := range []string{`"outcome":"error"`, `"outcome":"timeout"`, `"error":"connection refused"`, `"error":"context deadline exceeded"`} {
		if !strings.Contains(string(rawJSON), fragment) {
			t.Errorf("raw JSON %s does not contain %s", rawJSON, fragment)
		}
	}
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(summary) error = %v", err)
	}
	for _, fragment := range []string{`"sample_count":4`, `"percentile_rank":3`, `"percentile_value":30`, `"error_samples":1`, `"timeout_samples":1`} {
		if !strings.Contains(string(summaryJSON), fragment) {
			t.Errorf("summary JSON %s does not contain %s", summaryJSON, fragment)
		}
	}
}

func TestErrorAloneChangesSelectedPercentile(t *testing.T) {
	withError := []metrics.Sample[int]{
		metrics.OKSample(100),
		metrics.ErrorSample(1, errors.New("failed")),
		metrics.OKSample(200),
		metrics.OKSample(300),
	}
	summary, err := metrics.Summarize(withError, 0.25)
	if err != nil {
		t.Fatalf("Summarize() error = %v", err)
	}
	if summary.PercentileValue != 1 || summary.PercentileRank != 1 {
		t.Fatalf("p25 = rank %d value %d, want failed sample rank 1 value 1", summary.PercentileRank, summary.PercentileValue)
	}
}

func TestSummarizeInputValidation(t *testing.T) {
	invalidPercentiles := []float64{0, -0.1, 1.01, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, p := range invalidPercentiles {
		if _, err := metrics.SummarizeValues([]float64{1}, p); err == nil {
			t.Errorf("SummarizeValues(p=%v) unexpectedly succeeded", p)
		}
		if _, _, err := metrics.NearestRank([]float64{1}, p); err == nil {
			t.Errorf("NearestRank(p=%v) unexpectedly succeeded", p)
		}
	}

	if _, err := metrics.SummarizeValues([]float64(nil), 0.95); err == nil {
		t.Error("empty values unexpectedly succeeded")
	}
	if _, err := metrics.Summarize([]metrics.Sample[int](nil), 0.95); err == nil {
		t.Error("empty samples unexpectedly succeeded")
	}
	if _, _, err := metrics.NearestRank([]int(nil), 0.95); err == nil {
		t.Error("NearestRank empty input unexpectedly succeeded")
	}

	invalidValues := []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, value := range invalidValues {
		if _, err := metrics.SummarizeValues([]float64{value}, 0.95); err == nil {
			t.Errorf("value %v unexpectedly succeeded", value)
		}
	}

	invalidSamples := []metrics.Sample[int]{
		{Value: 1, Outcome: metrics.OutcomeOK, Error: "unexpected"},
		metrics.ErrorSample(1, nil),
		metrics.TimeoutSample(1, nil),
		metrics.ErrorSample(1, errors.New("   ")),
		{Value: 1, Outcome: "cancelled"},
		{Value: -1, Outcome: metrics.OutcomeOK},
	}
	for i, sample := range invalidSamples {
		if _, err := metrics.Summarize([]metrics.Sample[int]{sample}, 0.95); err == nil {
			t.Errorf("invalid sample %d unexpectedly succeeded: %+v", i, sample)
		}
	}
}

func TestSummarizeUint64DoesNotOverflowOrLosePercentileValue(t *testing.T) {
	const large = uint64(1 << 63)
	summary, err := metrics.SummarizeValues([]uint64{large, large}, 0.95)
	if err != nil {
		t.Fatalf("SummarizeValues() error = %v", err)
	}
	if summary.PercentileRank != 2 || summary.PercentileValue != large || summary.Max != large {
		t.Fatalf("unexpected large-integer summary: %+v", summary)
	}
	if summary.Mean != float64(large) {
		t.Fatalf("mean = %v, want %v", summary.Mean, float64(large))
	}
}

func TestSummarizeSupportsOtherNumericTypes(t *testing.T) {
	floatSummary, err := metrics.SummarizeValues([]float32{1.5, 2.5, 3.5}, 0.5)
	if err != nil {
		t.Fatalf("float32 SummarizeValues() error = %v", err)
	}
	if floatSummary.PercentileRank != 2 || floatSummary.PercentileValue != float32(2.5) {
		t.Fatalf("unexpected float32 summary: %+v", floatSummary)
	}

	intSummary, err := metrics.SummarizeValues([]int64{4, 8}, 1)
	if err != nil {
		t.Fatalf("int64 SummarizeValues() error = %v", err)
	}
	if intSummary.PercentileValue != int64(8) || intSummary.Mean != 6 {
		t.Fatalf("unexpected int64 summary: %+v", intSummary)
	}
}
