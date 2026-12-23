package memory

import (
	"fmt"
	"math/big"
	"time"

	"github.com/sempeters/i18n/benchmark/metrics"
)

// Status distinguishes an eligible measurement failure from evidence that cannot
// be used for certification at all.
type Status string

const (
	StatusPass        Status = "pass"
	StatusFail        Status = "fail"
	StatusNotEligible Status = "not_eligible"
)

// Evidence is embedded in load and idle evaluations. Passed is true only for
// StatusPass. Eligible means the collection is complete, actual, and valid; an
// eligible collection can still fail a threshold. MissingSamples counts absent
// raw samples, MissingValues counts null total_bytes values, and
// InvalidSamples counts structural/timing failures; diagnostics can overlap.
type Evidence struct {
	Status            Status     `json:"status"`
	Eligible          bool       `json:"eligible"`
	Passed            bool       `json:"passed"`
	Provenance        Provenance `json:"provenance"`
	ExpectedSamples   int        `json:"expected_samples"`
	ReceivedSamples   int        `json:"received_samples"`
	MissingSamples    int        `json:"missing_samples"`
	UnexpectedSamples int        `json:"unexpected_samples"`
	MissingValues     int        `json:"missing_values"`
	InvalidSamples    int        `json:"invalid_samples"`
	ActualSamples     int        `json:"actual_samples"`
	SyntheticSamples  int        `json:"synthetic_samples"`
	Reasons           []string   `json:"reasons,omitempty"`
}

// LoadEvaluation contains nearest-rank p95 and maximum calculations when the
// raw value set is complete. Values are still calculated for complete synthetic
// collections, but their status remains not_eligible.
type LoadEvaluation struct {
	Evidence
	P95Bytes      *uint64  `json:"p95_bytes,omitempty"`
	P95Rank       int      `json:"p95_rank,omitempty"`
	MaxBytes      *uint64  `json:"max_bytes,omitempty"`
	SortedSamples []uint64 `json:"sorted_samples,omitempty"`
}

// IdleEvaluation contains the arithmetic mean over exactly 15 one-minute
// samples. SumBytes is the exact decimal sum, avoiding integer overflow and
// making the strict mean comparison reproducible even if MeanBytes rounds.
type IdleEvaluation struct {
	Evidence
	MeanBytes     *float64 `json:"mean_bytes,omitempty"`
	SumBytes      string   `json:"sum_bytes,omitempty"`
	SortedSamples []uint64 `json:"sorted_samples,omitempty"`
}

// EvaluateLoad applies the strict PERF-004 thresholds: nearest-rank p95 < 3
// GiB and maximum < 3.5 GiB. The collection must use one-second slots and actual
// provenance to be eligible.
func EvaluateLoad(collection Collection) (LoadEvaluation, error) {
	var evaluation LoadEvaluation
	if collection.Phase != PhaseLoad {
		return evaluation, fmt.Errorf("memory: EvaluateLoad requires phase %q, got %q", PhaseLoad, collection.Phase)
	}
	if collection.ExpectedSamples <= 0 {
		return evaluation, fmt.Errorf("memory: load expected sample count must be positive, got %d", collection.ExpectedSamples)
	}

	analysis := analyzeCollection(collection, PhaseLoad, collection.ExpectedSamples, LoadInterval)
	evaluation.Evidence = analysis.evidence
	thresholdPass := false
	var thresholdReasons []string
	if analysis.completeValues {
		summary, err := metrics.SummarizeValues(analysis.values, 0.95)
		if err != nil {
			return LoadEvaluation{}, fmt.Errorf("memory: calculate load percentile: %w", err)
		}
		p95, maximum := summary.PercentileValue, summary.Max
		evaluation.P95Bytes = &p95
		evaluation.P95Rank = summary.PercentileRank
		evaluation.MaxBytes = &maximum
		evaluation.SortedSamples = summary.SortedSamples
		thresholdPass = p95 < LoadP95LimitBytes && maximum < LoadMaxLimitBytes
		if p95 >= LoadP95LimitBytes {
			thresholdReasons = append(thresholdReasons, fmt.Sprintf("load p95 %d bytes is not below %d", p95, LoadP95LimitBytes))
		}
		if maximum >= LoadMaxLimitBytes {
			thresholdReasons = append(thresholdReasons, fmt.Sprintf("load maximum %d bytes is not below %d", maximum, LoadMaxLimitBytes))
		}
	}
	finalizeEvidence(&evaluation.Evidence, analysis.eligible, thresholdPass, thresholdReasons)
	return evaluation, nil
}

// EvaluateIdle applies the strict arithmetic-mean < 1 GiB threshold to exactly
// 15 one-minute samples after a cooldown of at least 30 minutes without
// traffic. Synthetic, partial, reset-incomplete, or otherwise invalid evidence
// is not_eligible rather than pass or fail.
func EvaluateIdle(collection Collection) (IdleEvaluation, error) {
	var evaluation IdleEvaluation
	if collection.Phase != PhaseIdle {
		return evaluation, fmt.Errorf("memory: EvaluateIdle requires phase %q, got %q", PhaseIdle, collection.Phase)
	}

	analysis := analyzeCollection(collection, PhaseIdle, IdleSampleCount, IdleInterval)
	evaluation.Evidence = analysis.evidence
	thresholdPass := false
	var thresholdReasons []string
	if analysis.completeValues {
		summary, err := metrics.SummarizeValues(analysis.values, 1)
		if err != nil {
			return IdleEvaluation{}, fmt.Errorf("memory: sort idle samples: %w", err)
		}
		evaluation.SortedSamples = summary.SortedSamples

		sum := new(big.Int)
		term := new(big.Int)
		for _, value := range analysis.values {
			sum.Add(sum, term.SetUint64(value))
		}
		count := big.NewInt(int64(len(analysis.values)))
		limitSum := new(big.Int).Mul(big.NewInt(int64(IdleMeanLimitBytes)), count)
		thresholdPass = sum.Cmp(limitSum) < 0
		mean, _ := new(big.Rat).SetFrac(sum, count).Float64()
		evaluation.MeanBytes = &mean
		evaluation.SumBytes = sum.String()
		if !thresholdPass {
			thresholdReasons = append(thresholdReasons, fmt.Sprintf("idle mean %s/%d bytes is not below %d", sum.String(), len(analysis.values), IdleMeanLimitBytes))
		}
	}
	finalizeEvidence(&evaluation.Evidence, analysis.eligible, thresholdPass, thresholdReasons)
	return evaluation, nil
}

type collectionAnalysis struct {
	evidence       Evidence
	values         []uint64
	completeValues bool
	eligible       bool
}

func analyzeCollection(collection Collection, phase Phase, expected int, interval time.Duration) collectionAnalysis {
	analysis := collectionAnalysis{
		evidence: Evidence{
			Provenance:      ProvenanceMissing,
			ExpectedSamples: expected,
			ReceivedSamples: len(collection.Samples),
			ActualSamples:   0,
		},
		values: make([]uint64, 0, len(collection.Samples)),
	}
	metadataValid := true
	if len(collection.Samples) < expected {
		analysis.evidence.MissingSamples = expected - len(collection.Samples)
		addReason(&analysis.evidence, fmt.Sprintf("missing %d raw samples", analysis.evidence.MissingSamples))
	} else if len(collection.Samples) > expected {
		analysis.evidence.UnexpectedSamples = len(collection.Samples) - expected
		addReason(&analysis.evidence, fmt.Sprintf("received %d unexpected raw samples", analysis.evidence.UnexpectedSamples))
	}
	if collection.Error != "" {
		metadataValid = false
		addReason(&analysis.evidence, "collection error: "+collection.Error)
	}
	if collection.Provenance != ProvenanceActual && collection.Provenance != ProvenanceSynthetic {
		metadataValid = false
		addReason(&analysis.evidence, fmt.Sprintf("invalid collection provenance %q", collection.Provenance))
	}
	if err := validateApplicationDatabaseBoundaries(collection.Boundaries); err != nil {
		metadataValid = false
		addReason(&analysis.evidence, "invalid collection boundaries: "+err.Error())
	}
	if collection.IntervalNanos != int64(interval) {
		metadataValid = false
		addReason(&analysis.evidence, fmt.Sprintf("interval_nanos = %d, want %d", collection.IntervalNanos, int64(interval)))
	}
	if collection.CooldownResets < 0 || (phase == PhaseLoad && collection.CooldownResets != 0) {
		metadataValid = false
		addReason(&analysis.evidence, fmt.Sprintf("invalid cooldown reset count %d", collection.CooldownResets))
	}
	validateCollectionTimes(collection, phase, interval, &metadataValid, &analysis.evidence)

	for i, sample := range collection.Samples {
		invalid := false
		switch sample.Provenance {
		case ProvenanceActual:
			analysis.evidence.ActualSamples++
		case ProvenanceSynthetic:
			analysis.evidence.SyntheticSamples++
		default:
			invalid = true
		}
		if sample.Provenance != collection.Provenance {
			invalid = true
		}
		if sample.Phase != phase {
			invalid = true
		}
		if sample.Error != "" {
			invalid = true
		}
		if sample.Timestamp.IsZero() || sample.ScheduledFor.IsZero() {
			invalid = true
		}
		if i >= expected {
			invalid = true
		} else if !collection.SamplingStartedAt.IsZero() {
			expectedSlot := collection.SamplingStartedAt.Add(time.Duration(i+1) * interval)
			if !sample.ScheduledFor.Equal(expectedSlot) {
				invalid = true
			}
			delay := sample.Timestamp.Sub(sample.ScheduledFor)
			if delay < 0 || delay >= interval {
				invalid = true
			}
		}

		sum, componentsComplete, componentsValid := validateRawComponents(sample, collection.Boundaries)
		if !componentsValid {
			invalid = true
		}
		if sample.TotalBytes == nil {
			analysis.evidence.MissingValues++
		} else {
			analysis.values = append(analysis.values, *sample.TotalBytes)
			if !componentsComplete || !componentsValid || *sample.TotalBytes != sum {
				invalid = true
			}
		}
		if invalid {
			analysis.evidence.InvalidSamples++
		}
	}
	if analysis.evidence.MissingValues > 0 {
		addReason(&analysis.evidence, fmt.Sprintf("%d raw samples have null total_bytes", analysis.evidence.MissingValues))
	}
	if analysis.evidence.InvalidSamples > 0 {
		addReason(&analysis.evidence, fmt.Sprintf("%d raw samples are invalid", analysis.evidence.InvalidSamples))
	}

	analysis.evidence.Provenance = collectionProvenance(collection)
	if analysis.evidence.Provenance != ProvenanceActual {
		addReason(&analysis.evidence, fmt.Sprintf("provenance %q is not eligible for actual hardware certification", analysis.evidence.Provenance))
	}
	analysis.completeValues = metadataValid &&
		len(collection.Samples) == expected &&
		analysis.evidence.MissingSamples == 0 &&
		analysis.evidence.UnexpectedSamples == 0 &&
		analysis.evidence.MissingValues == 0 &&
		analysis.evidence.InvalidSamples == 0 &&
		len(analysis.values) == expected
	analysis.eligible = analysis.completeValues && analysis.evidence.Provenance == ProvenanceActual
	analysis.evidence.Eligible = analysis.eligible
	return analysis
}

func validateCollectionTimes(collection Collection, phase Phase, interval time.Duration, valid *bool, evidence *Evidence) {
	if collection.StartedAt.IsZero() || collection.SamplingStartedAt.IsZero() {
		*valid = false
		addReason(evidence, "collection start timestamps must be non-zero")
		return
	}
	const maxDuration = time.Duration(1<<63 - 1)
	if uint64(collection.ExpectedSamples) > uint64(maxDuration/interval) {
		*valid = false
		addReason(evidence, "expected sample count overflows the scheduling duration")
	}
	switch phase {
	case PhaseLoad:
		if collection.CooldownNanos != 0 {
			*valid = false
			addReason(evidence, fmt.Sprintf("load cooldown_nanos = %d, want 0", collection.CooldownNanos))
		}
		if !collection.SamplingStartedAt.Equal(collection.StartedAt) {
			*valid = false
			addReason(evidence, "load sampling start must equal load start")
		}
	case PhaseIdle:
		if collection.ExpectedSamples != IdleSampleCount {
			*valid = false
			addReason(evidence, fmt.Sprintf("idle expected_samples = %d, want %d", collection.ExpectedSamples, IdleSampleCount))
		}
		if collection.CooldownNanos != int64(IdleCooldown) {
			*valid = false
			addReason(evidence, fmt.Sprintf("idle cooldown_nanos = %d, want %d", collection.CooldownNanos, int64(IdleCooldown)))
		}
		if collection.SamplingStartedAt.Sub(collection.StartedAt) < IdleCooldown {
			*valid = false
			addReason(evidence, "idle sampling began before 30 minutes without traffic")
		}
	}
}

func validateRawComponents(sample Sample, boundaries []Boundary) (sum uint64, complete bool, valid bool) {
	valid = true
	complete = true
	if len(sample.Components) != len(boundaries) {
		valid = false
	}
	seen := make(map[string]int, len(sample.Components))
	rawBoundaries := make([]Boundary, 0, len(sample.Components))
	for _, component := range sample.Components {
		seen[component.Component]++
		if component.Component != ComponentApplication && component.Component != ComponentDatabase {
			valid = false
		}
		if component.CgroupPath == "" {
			valid = false
		} else {
			rawBoundaries = append(rawBoundaries, Boundary{Component: component.Component, CgroupPath: component.CgroupPath})
		}
		if component.Bytes == nil {
			complete = false
			if component.Error == "" {
				valid = false
			}
			continue
		}
		if component.Error != "" {
			valid = false
			complete = false
			continue
		}
		if ^uint64(0)-sum < *component.Bytes {
			valid = false
			complete = false
			continue
		}
		sum += *component.Bytes
	}
	for _, boundary := range boundaries {
		if seen[boundary.Component] != 1 {
			valid = false
		}
	}
	if len(seen) != len(boundaries) {
		valid = false
	}
	if err := validateApplicationDatabaseBoundaries(rawBoundaries); err != nil {
		valid = false
	}
	return sum, complete, valid
}

func collectionProvenance(collection Collection) Provenance {
	if len(collection.Samples) == 0 {
		return ProvenanceMissing
	}
	provenance := collection.Provenance
	if provenance != ProvenanceActual && provenance != ProvenanceSynthetic {
		return ProvenanceMixed
	}
	for _, sample := range collection.Samples {
		if sample.Provenance != provenance {
			return ProvenanceMixed
		}
	}
	return provenance
}

func finalizeEvidence(evidence *Evidence, eligible, thresholdPass bool, thresholdReasons []string) {
	evidence.Eligible = eligible
	switch {
	case !eligible:
		evidence.Status = StatusNotEligible
		evidence.Passed = false
	case thresholdPass:
		evidence.Status = StatusPass
		evidence.Passed = true
	default:
		evidence.Status = StatusFail
		evidence.Passed = false
		for _, reason := range thresholdReasons {
			addReason(evidence, reason)
		}
	}
}

func addReason(evidence *Evidence, reason string) {
	for _, existing := range evidence.Reasons {
		if existing == reason {
			return
		}
	}
	evidence.Reasons = append(evidence.Reasons, reason)
}
