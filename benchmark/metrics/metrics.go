// Package metrics provides reproducible benchmark calculations.
//
// Percentiles use the nearest-rank method: for sorted, one-based samples, the
// selected rank is ceil(p*N), where p is a fraction in (0, 1]. In particular,
// p95 over ten samples has rank ceil(0.95*10) = 10 and therefore selects the
// maximum. Summaries sort a copy; callers retain their original raw samples.
package metrics

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Number is the set of numeric sample types supported by this package.
// Samples represent non-negative benchmark measurements such as durations or
// byte counts.
type Number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64
}

// Outcome describes how a benchmark operation ended. Error and timeout samples
// remain in every calculation; their Value is the elapsed time or the applied
// timeout limit supplied by the runner.
type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeError   Outcome = "error"
	OutcomeTimeout Outcome = "timeout"
)

// Sample is one raw operation measurement. Value is always included in summary
// calculations, including when Outcome is error or timeout.
type Sample[T Number] struct {
	Value   T       `json:"value"`
	Outcome Outcome `json:"outcome"`
	Error   string  `json:"error,omitempty"`
}

// OKSample constructs a successful operation sample.
func OKSample[T Number](value T) Sample[T] {
	return Sample[T]{Value: value, Outcome: OutcomeOK}
}

// ErrorSample constructs a failed operation sample. value must be the elapsed
// measurement, not a substitute zero. A nil or empty error is rejected by
// Summarize.
func ErrorSample[T Number](value T, err error) Sample[T] {
	return Sample[T]{Value: value, Outcome: OutcomeError, Error: errorString(err)}
}

// TimeoutSample constructs a timed-out operation sample. value must be the
// elapsed measurement or applied timeout limit, not a substitute zero. A nil or
// empty error is rejected by Summarize.
func TimeoutSample[T Number](value T, err error) Sample[T] {
	return Sample[T]{Value: value, Outcome: OutcomeTimeout, Error: errorString(err)}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Summary contains a reproducible calculation over all supplied samples. The
// input slice is never sorted or modified; SortedSamples is an independent
// ascending copy. Rank is one-based.
type Summary[T Number] struct {
	SampleCount     int     `json:"sample_count"`
	SortedSamples   []T     `json:"sorted_samples"`
	Percentile      float64 `json:"percentile"`
	PercentileRank  int     `json:"percentile_rank"`
	PercentileValue T       `json:"percentile_value"`
	Min             T       `json:"min"`
	Max             T       `json:"max"`
	Mean            float64 `json:"mean"`
	OKSamples       int     `json:"ok_samples"`
	ErrorSamples    int     `json:"error_samples"`
	TimeoutSamples  int     `json:"timeout_samples"`
}

// NearestRank returns the one-based rank and value at percentile p from an
// already sorted ascending slice. It validates the ordering rather than
// silently sorting caller-owned data. Use SummarizeValues to sort a copy.
func NearestRank[T Number](sortedSamples []T, p float64) (rank int, value T, err error) {
	if err := validatePercentile(p); err != nil {
		return 0, value, err
	}
	if len(sortedSamples) == 0 {
		return 0, value, fmt.Errorf("metrics: at least one sample is required")
	}
	for i, sample := range sortedSamples {
		if err := validateValue(sample); err != nil {
			return 0, value, fmt.Errorf("metrics: sample %d: %w", i, err)
		}
		if i > 0 && sortedSamples[i-1] > sample {
			return 0, value, fmt.Errorf("metrics: samples must be sorted ascending at index %d", i)
		}
	}
	return nearestRankSorted(sortedSamples, p)
}

func nearestRankSorted[T Number](sortedSamples []T, p float64) (rank int, value T, err error) {
	rank = int(math.Ceil(p * float64(len(sortedSamples))))
	if rank < 1 || rank > len(sortedSamples) {
		return 0, value, fmt.Errorf("metrics: calculated rank %d is outside 1..%d", rank, len(sortedSamples))
	}
	return rank, sortedSamples[rank-1], nil
}

// SummarizeValues calculates a summary over successful numeric values. It sorts
// a copy and leaves values unchanged.
func SummarizeValues[T Number](values []T, p float64) (Summary[T], error) {
	var summary Summary[T]
	if err := validatePercentile(p); err != nil {
		return summary, err
	}
	if len(values) == 0 {
		return summary, fmt.Errorf("metrics: at least one sample is required")
	}
	sorted := append([]T(nil), values...)
	for i, value := range sorted {
		if err := validateValue(value); err != nil {
			return summary, fmt.Errorf("metrics: sample %d: %w", i, err)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return newSummary(sorted, p, len(values), 0, 0)
}

// Summarize calculates a summary over raw operation samples. Errors and
// timeouts are validated, counted, and included in sorted samples, percentile,
// minimum, maximum, and mean; they are never discarded.
func Summarize[T Number](samples []Sample[T], p float64) (Summary[T], error) {
	var summary Summary[T]
	if err := validatePercentile(p); err != nil {
		return summary, err
	}
	if len(samples) == 0 {
		return summary, fmt.Errorf("metrics: at least one sample is required")
	}

	values := make([]T, len(samples))
	for i, sample := range samples {
		if err := validateValue(sample.Value); err != nil {
			return summary, fmt.Errorf("metrics: sample %d: %w", i, err)
		}
		switch sample.Outcome {
		case OutcomeOK:
			summary.OKSamples++
			if sample.Error != "" {
				return summary, fmt.Errorf("metrics: sample %d: successful sample has an error", i)
			}
		case OutcomeError:
			summary.ErrorSamples++
			if strings.TrimSpace(sample.Error) == "" {
				return summary, fmt.Errorf("metrics: sample %d: error sample requires an error description", i)
			}
		case OutcomeTimeout:
			summary.TimeoutSamples++
			if strings.TrimSpace(sample.Error) == "" {
				return summary, fmt.Errorf("metrics: sample %d: timeout sample requires an error description", i)
			}
		default:
			return summary, fmt.Errorf("metrics: sample %d: unknown outcome %q", i, sample.Outcome)
		}
		values[i] = sample.Value
	}

	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	return newSummary(values, p, summary.OKSamples, summary.ErrorSamples, summary.TimeoutSamples)
}

func newSummary[T Number](sorted []T, p float64, okSamples, errorSamples, timeoutSamples int) (Summary[T], error) {
	rank, percentileValue, err := nearestRankSorted(sorted, p)
	if err != nil {
		return Summary[T]{}, err
	}
	return Summary[T]{
		SampleCount:     len(sorted),
		SortedSamples:   sorted,
		Percentile:      p,
		PercentileRank:  rank,
		PercentileValue: percentileValue,
		Min:             sorted[0],
		Max:             sorted[len(sorted)-1],
		Mean:            arithmeticMean(sorted),
		OKSamples:       okSamples,
		ErrorSamples:    errorSamples,
		TimeoutSamples:  timeoutSamples,
	}, nil
}

func arithmeticMean[T Number](sortedSamples []T) float64 {
	// Incremental mean avoids overflowing an integer sum and avoids a large
	// floating-point sum for long benchmark runs.
	mean := 0.0
	for i, sample := range sortedSamples {
		value := float64(sample)
		mean += (value - mean) / float64(i+1)
	}
	return mean
}

func validatePercentile(p float64) error {
	if math.IsNaN(p) || math.IsInf(p, 0) {
		return fmt.Errorf("metrics: percentile must be finite, got %v", p)
	}
	if p <= 0 || p > 1 {
		return fmt.Errorf("metrics: percentile must be in (0, 1], got %v", p)
	}
	return nil
}

func validateValue[T Number](value T) error {
	asFloat := float64(value)
	if math.IsNaN(asFloat) || math.IsInf(asFloat, 0) {
		return fmt.Errorf("value must be finite, got %v", value)
	}
	if value < 0 {
		return fmt.Errorf("value must be non-negative, got %v", value)
	}
	return nil
}
