package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/sempeters/i18n/benchmark/metrics"
)

// ColdResetEvidence attests the required cache/restart procedure for one run.
type ColdResetEvidence struct {
	ServiceRestarted         bool      `json:"service_restarted"`
	DatabaseRestarted        bool      `json:"database_restarted"`
	ApplicationCachesEmptied bool      `json:"application_caches_emptied"`
	ServiceEvidence          string    `json:"service_evidence,omitempty"`
	DatabaseEvidence         string    `json:"database_evidence,omitempty"`
	CacheEvidence            string    `json:"cache_evidence,omitempty"`
	Procedure                []string  `json:"procedure"`
	StartedAt                time.Time `json:"started_at"`
	EndedAt                  time.Time `json:"ended_at"`
	Synthetic                bool      `json:"synthetic"`
}

// ValidForReference checks that every required cold-start step has evidence.
func (e ColdResetEvidence) ValidForReference() bool {
	return !e.Synthetic && e.ServiceRestarted && e.DatabaseRestarted && e.ApplicationCachesEmptied &&
		e.ServiceEvidence != "" && e.DatabaseEvidence != "" && e.CacheEvidence != "" &&
		len(e.Procedure) >= 3 && !e.StartedAt.IsZero() && !e.EndedAt.IsZero() && !e.EndedAt.Before(e.StartedAt)
}

// ColdResetter restarts both service and database and empties application
// caches. A real implementation must record how each step was verified.
type ColdResetter interface {
	ColdReset(context.Context) (ColdResetEvidence, error)
}

// ColdExportConfig controls the repeated cold full-environment export run.
type ColdExportConfig struct {
	Mode            string           `json:"mode"`
	Backend         string           `json:"backend"`
	ProfileVersion  string           `json:"profile_version"`
	ProfileSHA256   string           `json:"profile_sha256"`
	First1000SHA256 string           `json:"first_1000_sha256"`
	Runs            int              `json:"runs"`
	RequestTimeout  time.Duration    `json:"request_timeout"`
	ResetTimeout    time.Duration    `json:"reset_timeout"`
	RawSamples      io.Writer        `json:"-"`
	Now             func() time.Time `json:"-"`
}

// ReferenceColdExportConfig returns the ten-run PERF-003 configuration.
func ReferenceColdExportConfig() ColdExportConfig {
	return ColdExportConfig{
		Mode:           ModeReference,
		ProfileVersion: ReferenceProfileVersion, ProfileSHA256: ReferenceProfileSHA256,
		First1000SHA256: ReferenceFirst1000SHA256,
		Runs:            10, RequestTimeout: 30 * time.Second, ResetTimeout: 10 * time.Minute,
	}
}

// SmokeColdExportConfig retains ten runs so smoke tests exercise the required
// tenth-sorted-duration p95 calculation using a small dataset.
func SmokeColdExportConfig() ColdExportConfig {
	cfg := ReferenceColdExportConfig()
	cfg.Mode = ModeSmoke
	cfg.RequestTimeout = 5 * time.Second
	cfg.ResetTimeout = 5 * time.Second
	return cfg
}

// Validate checks cold-run configuration.
func (c ColdExportConfig) Validate() error {
	if c.Mode != ModeReference && c.Mode != ModeSmoke {
		return fmt.Errorf("unknown benchmark mode %q", c.Mode)
	}
	if c.Runs <= 0 || c.RequestTimeout <= 0 || c.ResetTimeout <= 0 || c.RawSamples == nil {
		return errors.New("runs and timeouts must be positive and raw samples are required")
	}
	if c.Mode == ModeReference {
		if err := validateReferenceProfile(c.ProfileVersion, c.ProfileSHA256, c.First1000SHA256); err != nil {
			return err
		}
		if c.Runs != 10 {
			return errors.New("reference cold export requires exactly 10 runs")
		}
	}
	return nil
}

// RawColdExportSample records one reset/export attempt.
type RawColdExportSample struct {
	RecordType           string            `json:"record_type"`
	Mode                 string            `json:"mode"`
	Backend              string            `json:"backend"`
	Run                  int               `json:"run"`
	Reset                ColdResetEvidence `json:"reset"`
	ResetError           string            `json:"reset_error,omitempty"`
	ExportAttempted      bool              `json:"export_attempted"`
	IncludedInPercentile bool              `json:"included_in_percentile"`
	ExclusionReason      string            `json:"exclusion_reason,omitempty"`
	Application          string            `json:"application,omitempty"`
	Environment          string            `json:"environment,omitempty"`
	StartedAt            time.Time         `json:"started_at"`
	EndedAt              time.Time         `json:"ended_at"`
	ClientDurationNanos  int64             `json:"client_duration_nanos"`
	DurationNanos        int64             `json:"duration_nanos"`
	DurationBasis        string            `json:"duration_basis"`
	ServerTiming         *ServerTiming     `json:"server_timing,omitempty"`
	StatusCode           int               `json:"status_code"`
	BytesReceived        int64             `json:"bytes_received"`
	PayloadSHA256        string            `json:"payload_sha256,omitempty"`
	ExpectedSHA256       string            `json:"expected_sha256,omitempty"`
	ValueCount           int64             `json:"value_count"`
	ExpectedValueCount   int64             `json:"expected_value_count"`
	AllPresentNonEmpty   bool              `json:"all_present_non_empty"`
	Format               string            `json:"format,omitempty"`
	ContentEncoding      string            `json:"content_encoding,omitempty"`
	Good                 bool              `json:"good"`
	Error                string            `json:"error,omitempty"`
	ContractError        string            `json:"contract_error,omitempty"`
	Timeout              bool              `json:"timeout"`
}

// ColdExportSummary publishes every duration and the exact p95 selection.
type ColdExportSummary struct {
	Suite                      string           `json:"suite"`
	RequirementIDs             []string         `json:"requirement_ids"`
	Mode                       string           `json:"mode"`
	Synthetic                  bool             `json:"synthetic"`
	AcceptanceEligible         bool             `json:"acceptance_eligible"`
	PerformanceStatus          string           `json:"performance_status"`
	Identity                   Identity         `json:"identity"`
	Config                     ColdExportConfig `json:"config"`
	RunsAttempted              int              `json:"runs_attempted"`
	RunsIncluded               int              `json:"runs_included"`
	DurationsNanos             []int64          `json:"durations_nanos"`
	SortedDurationsNanos       []int64          `json:"sorted_durations_nanos"`
	DurationBasis              string           `json:"duration_basis"`
	P95Nanos                   int64            `json:"p95_nanos"`
	P95Rank                    int              `json:"p95_rank"`
	ClientDurationsNanos       []int64          `json:"client_durations_nanos"`
	SortedClientDurationsNanos []int64          `json:"sorted_client_durations_nanos"`
	ClientP95Nanos             int64            `json:"client_p95_nanos"`
	ClientP95Rank              int              `json:"client_p95_rank"`
	ServerDurationsNanos       []int64          `json:"server_durations_nanos"`
	SortedServerDurationsNanos []int64          `json:"sorted_server_durations_nanos"`
	ServerP95Nanos             int64            `json:"server_p95_nanos"`
	ServerP95Rank              int              `json:"server_p95_rank"`
	ServerDurationBasis        string           `json:"server_duration_basis"`
	P95Formula                 string           `json:"p95_formula"`
	RawSamples                 RawEvidence      `json:"raw_samples"`
	Checks                     map[string]Check `json:"checks"`
	Limitations                []string         `json:"limitations,omitempty"`
}

// RunColdExports performs reset before every export, including snapshot
// materialization and final-kernel-byte server timing in each measurement.
func RunColdExports(ctx context.Context, cfg ColdExportConfig, target Target, requests RequestFactory, resetter ColdResetter) (ColdExportSummary, error) {
	if target == nil || requests == nil || resetter == nil {
		return ColdExportSummary{}, errors.New("target, request factory, and cold resetter are required")
	}
	if err := cfg.Validate(); err != nil {
		return ColdExportSummary{}, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	raw := NewRawWriter(cfg.RawSamples)
	identity, identityErr := identifyTarget(ctx, target, cfg.Backend, requests.DatasetIdentity())
	if cfg.Mode == ModeReference {
		if err := ValidateReferenceIdentity(identity, identityErr); err != nil {
			return ColdExportSummary{}, err
		}
	}
	s := ColdExportSummary{
		Suite: "cold_full_environment_export", RequirementIDs: []string{"PERF-003", "PERF-005", "API-003"},
		Mode: cfg.Mode, Synthetic: identity.Synthetic, Identity: identity, Config: cfg,
		P95Formula: "rank=ceil(0.95*N); duration=sorted[rank-1]",
		RawSamples: RawEvidence{Format: "ndjson"}, Checks: make(map[string]Check), PerformanceStatus: "not_measured",
	}
	if identityErr != nil {
		s.Limitations = append(s.Limitations, identityErr.Error())
	}
	allResetValid := true
	allRequestsValid := true
	allContractsValid := true
	allKernelTiming := true
	allExportsGood := true
	metricsValid := true
	selectedBasis := ""
	selectedBasisMixed := false
	var successfulRuns, resetErrors, requestErrors, exportErrors, timeoutRuns int
	var rawAttempts int
	var runErr error
	writeSample := func(sample RawColdExportSample) bool {
		rawAttempts++
		if err := raw.Write(sample); err != nil {
			runErr = errors.Join(runErr, err)
			return false
		}
		return true
	}

	for run := 0; run < cfg.Runs; run++ {
		resetCtx, cancelReset := context.WithTimeout(ctx, cfg.ResetTimeout)
		reset, resetErr := resetter.ColdReset(resetCtx)
		cancelReset()
		resetEvidenceInvalid := resetErr == nil && cfg.Mode == ModeReference && !reset.ValidForReference()
		if resetErr != nil {
			resetErrors++
			allResetValid = false
		}
		if resetEvidenceInvalid {
			allResetValid = false
		}
		sample := RawColdExportSample{
			RecordType: "cold_export", Mode: cfg.Mode, Backend: cfg.Backend, Run: run + 1,
			Reset: reset, ResetError: ErrorString(resetErr),
		}
		if resetErr != nil || resetEvidenceInvalid {
			sample.ExclusionReason = "cold reset failed or lacked reference evidence; no export was attempted"
			if resetEvidenceInvalid {
				sample.ResetError = "cold reset evidence is incomplete"
			}
			if !writeSample(sample) {
				break
			}
			continue
		}

		request, err := requests.NewRequest(ctx, OperationFullEnvironmentRead, uint64(run))
		if err != nil {
			requestErrors++
			allRequestsValid = false
			sample.Error = ErrorString(err)
			sample.ExclusionReason = "request construction failed; no export was attempted"
			if !writeSample(sample) {
				break
			}
			continue
		}
		request.Operation = OperationFullEnvironmentRead
		request.Sequence = uint64(run)
		sample.ExportAttempted = true
		sample.IncludedInPercentile = true
		sample.Application = request.Application
		sample.Environment = request.Environment
		sample.ExpectedSHA256 = request.ExpectedPayloadSHA256
		sample.ExpectedValueCount = request.ExpectedValueCount
		s.RunsAttempted++
		started := now()
		requestCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
		result, callErr := target.Do(requestCtx, request)
		ended := now()
		timedOut := IsTimeout(requestCtx, callErr)
		cancel()
		clientDuration := ended.Sub(started)
		if clientDuration < 0 {
			clientDuration = 0
			runErr = errors.Join(runErr, fmt.Errorf("cold export run %d clock moved backwards", run+1))
		}
		duration, basis := operationLatency(result, clientDuration)
		if selectedBasis == "" {
			selectedBasis = basis
		} else if selectedBasis != basis {
			selectedBasisMixed = true
		}
		s.ClientDurationsNanos = append(s.ClientDurationsNanos, clientDuration.Nanoseconds())
		contractErr := validateResultContract(request, result, callErr)
		statusGood := result.StatusCode >= 200 && result.StatusCode < 300
		if callErr != nil || !statusGood || contractErr != "" {
			allContractsValid = false
		}
		kernelTimingValid := result.ServerTiming.ValidForReference()
		if kernelTimingValid {
			s.ServerDurationsNanos = append(s.ServerDurationsNanos, result.ServerTiming.DurationNanos)
		} else {
			allKernelTiming = false
		}
		// Smoke may exercise mechanics with synthetic timing. A reference
		// export is good only when its kernel-final-byte evidence is valid too.
		good := !timedOut && callErr == nil && statusGood && contractErr == "" &&
			(cfg.Mode != ModeReference || kernelTimingValid)
		if good {
			successfulRuns++
		} else {
			allExportsGood = false
			exportErrors++
		}
		if timedOut {
			timeoutRuns++
		}
		sample.StartedAt = started
		sample.EndedAt = ended
		sample.ClientDurationNanos = clientDuration.Nanoseconds()
		sample.DurationNanos = duration.Nanoseconds()
		sample.DurationBasis = basis
		sample.ServerTiming = result.ServerTiming
		sample.StatusCode = result.StatusCode
		sample.BytesReceived = result.BytesReceived
		sample.PayloadSHA256 = result.PayloadSHA256
		sample.ValueCount = result.ValueCount
		sample.AllPresentNonEmpty = result.AllPresentNonEmpty
		sample.Format = result.Format
		sample.ContentEncoding = result.ContentEncoding
		sample.Good = good
		sample.Error = ErrorString(callErr)
		if sample.Error == "" && timedOut {
			sample.Error = context.DeadlineExceeded.Error()
		}
		if sample.Error == "" && !statusGood {
			sample.Error = fmt.Sprintf("HTTP status %d", result.StatusCode)
		}
		sample.ContractError = contractErr
		sample.Timeout = timedOut
		s.DurationsNanos = append(s.DurationsNanos, duration.Nanoseconds())
		if !writeSample(sample) {
			break
		}
	}
	s.RunsIncluded = len(s.DurationsNanos)
	if len(s.DurationsNanos) > 0 {
		calculation, calculationErr := metrics.SummarizeValues(s.DurationsNanos, 0.95)
		if calculationErr != nil {
			metricsValid = false
			runErr = errors.Join(runErr, calculationErr)
		} else {
			s.SortedDurationsNanos = calculation.SortedSamples
			s.P95Rank = calculation.PercentileRank
			s.P95Nanos = calculation.PercentileValue
		}
	}
	if len(s.ClientDurationsNanos) > 0 {
		calculation, calculationErr := metrics.SummarizeValues(s.ClientDurationsNanos, 0.95)
		if calculationErr != nil {
			metricsValid = false
			runErr = errors.Join(runErr, calculationErr)
		} else {
			s.SortedClientDurationsNanos = calculation.SortedSamples
			s.ClientP95Rank = calculation.PercentileRank
			s.ClientP95Nanos = calculation.PercentileValue
		}
	}
	if len(s.ServerDurationsNanos) > 0 {
		calculation, calculationErr := metrics.SummarizeValues(s.ServerDurationsNanos, 0.95)
		if calculationErr != nil {
			metricsValid = false
			runErr = errors.Join(runErr, calculationErr)
		} else {
			s.SortedServerDurationsNanos = calculation.SortedSamples
			s.ServerP95Rank = calculation.PercentileRank
			s.ServerP95Nanos = calculation.PercentileValue
		}
	}
	s.DurationBasis = selectedBasis
	if selectedBasisMixed {
		s.DurationBasis = "mixed-see-raw-samples"
	}
	s.ServerDurationBasis = TimingKernelFinalByte
	s.RawSamples = rawEvidence(raw)
	if runErr != nil {
		s.Limitations = append(s.Limitations, runErr.Error())
	}
	s.Checks["ten_runs_included"] = Evaluate(cfg.Runs == 10 && s.RunsIncluded == 10, s.RunsIncluded, 10)
	s.Checks["ten_successful_exports"] = Evaluate(cfg.Runs == 10 && successfulRuns == 10 && allExportsGood, successfulRuns, 10)
	errorCounts := map[string]int{"reset": resetErrors, "request": requestErrors, "export": exportErrors}
	noOperationErrors := resetErrors == 0 && requestErrors == 0 && exportErrors == 0
	s.Checks["no_reset_request_export_errors"] = Evaluate(noOperationErrors, errorCounts, map[string]int{"reset": 0, "request": 0, "export": 0})
	s.Checks["no_timeouts"] = Evaluate(timeoutRuns == 0, timeoutRuns, 0)
	s.Checks["raw_samples_present"] = Evaluate(s.RawSamples.Included, s.RawSamples.Records, ">0")
	rawExact := rawAttempts == cfg.Runs && s.RawSamples.Records == uint64(rawAttempts) && s.RawSamples.Included && len(s.RawSamples.SHA256) == 64
	s.Checks["raw_samples_exact"] = Evaluate(rawExact, s.RawSamples.Records, cfg.Runs)
	s.Checks["metric_calculation"] = Evaluate(metricsValid, metricsValid, true)
	if cfg.Mode != ModeReference {
		for _, name := range []string{"cold_reset_complete", "canonical_contract", "kernel_timing_complete", "cold_export_p95", "reference_identity"} {
			s.Checks[name] = NotEvaluated("smoke mode tests mechanics only; no performance claim is made")
		}
		s.Limitations = append(s.Limitations, "Synthetic/smoke measurements are not reference performance evidence.")
		return s, runErr
	}
	blockerReasons := applyReferenceEvidenceBlockers(s.Checks,
		referenceEvidenceBlocker{check: "concrete_cold_reset", reason: "service/database boot identity and verified cache-empty proof are not attached"},
		referenceEvidenceBlocker{check: "snapshot_materialization", reason: "snapshot materialization timestamps and revision-bound evidence are not attached"},
	)
	s.Limitations = append(s.Limitations, blockerReasons...)
	serverTimingComplete := allKernelTiming && coldExportServerTimingComplete(s)
	eligible := len(blockerReasons) == 0 && !identity.Synthetic && identityErr == nil && runErr == nil &&
		s.RunsAttempted == 10 && s.RunsIncluded == 10 && successfulRuns == 10 && allExportsGood &&
		allResetValid && allRequestsValid && allContractsValid && serverTimingComplete && noOperationErrors && timeoutRuns == 0 && rawExact
	s.AcceptanceEligible = eligible
	if resetErrors > 0 {
		s.Checks["cold_reset_complete"] = Evaluate(false, resetErrors, 0)
	} else if !allResetValid {
		s.Checks["cold_reset_complete"] = NotEvaluated("cold reset evidence is incomplete; no export was certified")
	} else {
		s.Checks["cold_reset_complete"] = Evaluate(true, true, true)
	}
	s.Checks["request_construction"] = Evaluate(allRequestsValid, requestErrors, 0)
	s.Checks["canonical_contract"] = Evaluate(allContractsValid, allContractsValid, true)
	if !serverTimingComplete {
		s.Checks["kernel_timing_complete"] = NotEvaluated("one or more exports lack valid kernel-final-byte timing")
	} else {
		s.Checks["kernel_timing_complete"] = Evaluate(true, true, true)
	}
	s.Checks["cold_export_p95"] = coldExportP95Check(eligible, s)
	s.Checks["reference_identity"] = acceptanceCheck(eligible, !identity.Synthetic && identityErr == nil, identity.Backend, "real sqlite or postgres", eligible)
	if !eligible {
		s.Limitations = append(s.Limitations, "Reference acceptance is ineligible until ten good cold exports and all independent evidence complete.")
	}
	s.PerformanceStatus = statusForChecks(s.Checks)
	return s, runErr
}

func operationLatency(result Result, clientDuration time.Duration) (time.Duration, string) {
	if result.ServerTiming.ValidForReference() {
		return result.ServerTiming.Duration(), TimingKernelFinalByte
	}
	// Invalid/missing server evidence remains explicitly client-observed in the
	// raw sample and makes a reference run ineligible; it is never relabeled as
	// kernel-final-byte server time.
	return clientDuration, TimingClientObserved
}

func coldExportServerTimingComplete(summary ColdExportSummary) bool {
	return summary.RunsIncluded == 10 && len(summary.ServerDurationsNanos) == 10 && len(summary.SortedServerDurationsNanos) == 10
}

func coldExportP95Check(eligible bool, summary ColdExportSummary) Check {
	if !eligible || !coldExportServerTimingComplete(summary) {
		return NotEvaluated("ten complete kernel-final-byte durations are required for the cold-export p95 check")
	}
	return Evaluate(summary.ServerP95Nanos < time.Second.Nanoseconds(), summary.ServerP95Nanos, "<1s server kernel-final-byte")
}

func statusForChecks(checks map[string]Check) string {
	status := CheckPass
	missing := false
	for _, check := range checks {
		switch check.Status {
		case CheckFail:
			status = CheckFail
		case CheckNotEvaluated:
			missing = true
		}
	}
	if status == CheckFail {
		return status
	}
	if missing || len(checks) == 0 {
		return "not_measured"
	}
	return status
}
