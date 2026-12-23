package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/sempeters/i18n/benchmark/metrics"
)

// LargeOperation identifies the staged atomic operations covered by DFF-006
// and TR-005.
type LargeOperation string

const (
	LargeOperationCopy            LargeOperation = "copy"
	LargeOperationExactReplace    LargeOperation = "exact_replace"
	LargeOperationAutoTranslation LargeOperation = "auto_translation"
)

const (
	GiB = int64(1024 * 1024 * 1024)
)

// LargeOperationRequest binds one run to its dataset and product-specific
// receipt/job/input adapter state. Secrets and translation content are omitted.
type LargeOperationRequest struct {
	Operation      LargeOperation  `json:"operation"`
	Run            int             `json:"run"`
	Application    string          `json:"application,omitempty"`
	Environment    string          `json:"environment,omitempty"`
	ExpectedValues int64           `json:"expected_values"`
	InputSHA256    string          `json:"input_sha256,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Dataset        DatasetIdentity `json:"dataset"`
}

// LargeOperationRequestFactory creates independent, reproducible run inputs.
type LargeOperationRequestFactory interface {
	NewLargeOperationRequest(context.Context, LargeOperation, int) (LargeOperationRequest, error)
}

// LargeOperationPrepareEvidence proves that each run starts from equivalent
// initial state and has fully staged its operation input.
type LargeOperationPrepareEvidence struct {
	InitialStateRestored bool      `json:"initial_state_restored"`
	OperationInputStaged bool      `json:"operation_input_staged"`
	StagedValueCount     int64     `json:"staged_value_count"`
	Evidence             string    `json:"evidence,omitempty"`
	StartedAt            time.Time `json:"started_at"`
	EndedAt              time.Time `json:"ended_at"`
	Synthetic            bool      `json:"synthetic"`
}

// LargeOperationApplyResult contains measurements taken at the storage apply
// boundary. Pointers distinguish a measured zero from missing instrumentation.
type LargeOperationApplyResult struct {
	Committed                 bool      `json:"committed"`
	ApplyWallNanos            *int64    `json:"apply_wall_nanos,omitempty"`
	ApplyWallBasis            string    `json:"apply_wall_basis,omitempty"`
	WriteLockNanos            *int64    `json:"write_lock_nanos,omitempty"`
	WriteLockBasis            string    `json:"write_lock_basis,omitempty"`
	TemporaryStoragePeakBytes *int64    `json:"temporary_storage_peak_bytes,omitempty"`
	TemporaryStorageBasis     string    `json:"temporary_storage_basis,omitempty"`
	StartedAt                 time.Time `json:"started_at"`
	EndedAt                   time.Time `json:"ended_at"`
	Synthetic                 bool      `json:"synthetic"`
}

// AtomicityEvidence is returned by an independent post-apply verifier.
type AtomicityEvidence struct {
	Verified  bool   `json:"verified"`
	Method    string `json:"method,omitempty"`
	Synthetic bool   `json:"synthetic"`
}

// EventEvidence proves durable post-commit outbox/event behavior.
type EventEvidence struct {
	Count      int64  `json:"count"`
	Durable    bool   `json:"durable"`
	PostCommit bool   `json:"post_commit"`
	Method     string `json:"method,omitempty"`
	Synthetic  bool   `json:"synthetic"`
}

// CompactionEvidence records the backend-specific compaction and resulting
// database size. The procedure string must identify the actual commands.
type CompactionEvidence struct {
	Completed                       bool   `json:"completed"`
	Procedure                       string `json:"procedure,omitempty"`
	PostCompactionDatabaseSizeBytes *int64 `json:"post_compaction_database_size_bytes,omitempty"`
	Synthetic                       bool   `json:"synthetic"`
}

// DatabaseSizeEvidence describes an equivalent freshly loaded desired-state
// database, not the already-compacted operation database.
type DatabaseSizeEvidence struct {
	FreshlyLoaded        bool   `json:"freshly_loaded"`
	DesiredStateVerified bool   `json:"desired_state_verified"`
	SizeBytes            *int64 `json:"size_bytes,omitempty"`
	Method               string `json:"method,omitempty"`
	Synthetic            bool   `json:"synthetic"`
}

// LargeOperationAdapter is the forthcoming storage/testutil integration
// boundary. Implementations must perform real preparation, apply, verification,
// compaction, and fresh-load work; the runner does not infer missing values.
type LargeOperationAdapter interface {
	PrepareRun(context.Context, LargeOperationRequest) (LargeOperationPrepareEvidence, error)
	Apply(context.Context, LargeOperationRequest) (LargeOperationApplyResult, error)
	VerifyAtomicity(context.Context, LargeOperationRequest) (AtomicityEvidence, error)
	DurablePostCommitEventCount(context.Context, LargeOperationRequest) (EventEvidence, error)
	Compact(context.Context, LargeOperationRequest) (CompactionEvidence, error)
	FreshDesiredStateDatabaseSize(context.Context, LargeOperationRequest) (DatabaseSizeEvidence, error)
}

// LargeOperationConfig defines ten-run reference and small smoke benchmarks.
type LargeOperationConfig struct {
	Mode                    string           `json:"mode"`
	Backend                 string           `json:"backend"`
	Operation               LargeOperation   `json:"operation"`
	Runs                    int              `json:"runs"`
	ExpectedValues          int64            `json:"expected_values"`
	ApplyTimeout            time.Duration    `json:"apply_timeout"`
	PrepareTimeout          time.Duration    `json:"prepare_timeout"`
	MaintenanceTimeout      time.Duration    `json:"maintenance_timeout"`
	ApplyWallBudget         time.Duration    `json:"apply_wall_budget"`
	WriteLockBudget         time.Duration    `json:"write_lock_budget"`
	TemporaryStorageBudget  int64            `json:"temporary_storage_budget_bytes"`
	DatabaseSizeRatioBudget float64          `json:"database_size_ratio_budget"`
	ExpectedDurableEvents   int              `json:"expected_durable_events"`
	RawSamples              io.Writer        `json:"-"`
	Now                     func() time.Time `json:"-"`
}

// ReferenceLargeOperationConfig returns the DFF-006/TR-005 reference budgets.
func ReferenceLargeOperationConfig(operation LargeOperation) (LargeOperationConfig, error) {
	cfg := LargeOperationConfig{
		Mode: ModeReference, Operation: operation, Runs: 10,
		ApplyTimeout: 30 * time.Second, PrepareTimeout: 30 * time.Minute,
		MaintenanceTimeout: 30 * time.Minute, ApplyWallBudget: 10 * time.Second,
		WriteLockBudget: 5 * time.Second, TemporaryStorageBudget: GiB,
		DatabaseSizeRatioBudget: 1.25, ExpectedDurableEvents: -1,
	}
	switch operation {
	case LargeOperationCopy, LargeOperationExactReplace:
		cfg.ExpectedValues = 200000
		cfg.ExpectedDurableEvents = 1
	case LargeOperationAutoTranslation:
		cfg.ExpectedValues = 190000
	default:
		return cfg, fmt.Errorf("unknown large operation %q", operation)
	}
	return cfg, nil
}

// SmokeLargeOperationConfig preserves ten runs and all calculation paths while
// using the request factory's small staged value count.
func SmokeLargeOperationConfig(operation LargeOperation) (LargeOperationConfig, error) {
	cfg, err := ReferenceLargeOperationConfig(operation)
	if err != nil {
		return cfg, err
	}
	cfg.Mode = ModeSmoke
	cfg.ExpectedValues = 40
	if operation == LargeOperationAutoTranslation {
		cfg.ExpectedValues = 38 // two keys × nineteen target locales
	}
	cfg.ApplyTimeout = 5 * time.Second
	cfg.PrepareTimeout = 5 * time.Second
	cfg.MaintenanceTimeout = 5 * time.Second
	return cfg, nil
}

// Validate checks large-operation configuration.
func (c LargeOperationConfig) Validate() error {
	if c.Mode != ModeReference && c.Mode != ModeSmoke {
		return fmt.Errorf("unknown benchmark mode %q", c.Mode)
	}
	if c.Operation != LargeOperationCopy && c.Operation != LargeOperationExactReplace && c.Operation != LargeOperationAutoTranslation {
		return fmt.Errorf("unknown large operation %q", c.Operation)
	}
	if c.Runs <= 0 || c.ExpectedValues <= 0 || c.ApplyTimeout <= 0 || c.PrepareTimeout <= 0 || c.MaintenanceTimeout <= 0 {
		return errors.New("runs, expected values, and timeouts must be positive")
	}
	if c.ApplyWallBudget <= 0 || c.WriteLockBudget <= 0 || c.TemporaryStorageBudget <= 0 || c.DatabaseSizeRatioBudget <= 0 {
		return errors.New("resource budgets must be positive")
	}
	if c.RawSamples == nil {
		return errors.New("raw samples are required")
	}
	if c.Mode == ModeReference {
		reference, err := ReferenceLargeOperationConfig(c.Operation)
		if err != nil {
			return err
		}
		if c.Runs != 10 || c.ExpectedValues != reference.ExpectedValues || c.ApplyWallBudget != 10*time.Second ||
			c.WriteLockBudget != 5*time.Second || c.TemporaryStorageBudget != GiB || c.DatabaseSizeRatioBudget != 1.25 ||
			c.ExpectedDurableEvents != reference.ExpectedDurableEvents {
			return errors.New("reference large-operation shape or budgets do not match the specification")
		}
	}
	return nil
}

// RawLargeOperationSample records all evidence for one run. Nil measurement
// pointers are intentional and mean that instrumentation did not supply data.
type RawLargeOperationSample struct {
	RecordType           string                        `json:"record_type"`
	Mode                 string                        `json:"mode"`
	Backend              string                        `json:"backend"`
	Operation            LargeOperation                `json:"operation"`
	Run                  int                           `json:"run"`
	Request              LargeOperationRequest         `json:"request"`
	Prepare              LargeOperationPrepareEvidence `json:"prepare"`
	PrepareError         string                        `json:"prepare_error,omitempty"`
	ApplyAttempted       bool                          `json:"apply_attempted"`
	IncludedInPercentile bool                          `json:"included_in_percentile"`
	ExclusionReason      string                        `json:"exclusion_reason,omitempty"`
	ObservedWallNanos    int64                         `json:"observed_wall_nanos"`
	ApplyWallNanos       int64                         `json:"apply_wall_nanos"`
	ApplyWallBasis       string                        `json:"apply_wall_basis"`
	Apply                LargeOperationApplyResult     `json:"apply"`
	ApplyError           string                        `json:"apply_error,omitempty"`
	Timeout              bool                          `json:"timeout"`
	Committed            bool                          `json:"committed"`
	Atomicity            AtomicityEvidence             `json:"atomicity"`
	AtomicityError       string                        `json:"atomicity_error,omitempty"`
	Events               EventEvidence                 `json:"events"`
	EventError           string                        `json:"event_error,omitempty"`
	Compaction           CompactionEvidence            `json:"compaction"`
	CompactionError      string                        `json:"compaction_error,omitempty"`
	FreshDatabase        DatabaseSizeEvidence          `json:"fresh_database"`
	FreshDatabaseError   string                        `json:"fresh_database_error,omitempty"`
	DatabaseSizeRatio    *float64                      `json:"database_size_ratio,omitempty"`
	EvidenceErrors       []string                      `json:"evidence_errors,omitempty"`
}

// LargeOperationSummary publishes raw run values, sorted durations, exact p95
// ranks, and per-run database-size ratios.
type LargeOperationSummary struct {
	Suite                    string               `json:"suite"`
	RequirementIDs           []string             `json:"requirement_ids"`
	Mode                     string               `json:"mode"`
	Synthetic                bool                 `json:"synthetic"`
	AcceptanceEligible       bool                 `json:"acceptance_eligible"`
	PerformanceStatus        string               `json:"performance_status"`
	Identity                 Identity             `json:"identity"`
	Config                   LargeOperationConfig `json:"config"`
	RunsAttempted            int                  `json:"runs_attempted"`
	ApplyWallDurationsNanos  []int64              `json:"apply_wall_durations_nanos"`
	SortedApplyWallNanos     []int64              `json:"sorted_apply_wall_nanos"`
	ApplyWallP95Nanos        int64                `json:"apply_wall_p95_nanos"`
	ApplyWallP95Rank         int                  `json:"apply_wall_p95_rank"`
	WriteLockDurationsNanos  []int64              `json:"write_lock_durations_nanos"`
	SortedWriteLockNanos     []int64              `json:"sorted_write_lock_nanos"`
	WriteLockP95Nanos        int64                `json:"write_lock_p95_nanos"`
	WriteLockP95Rank         int                  `json:"write_lock_p95_rank"`
	WriteLockSamples         int                  `json:"write_lock_samples"`
	TemporaryStorageByRun    []*int64             `json:"temporary_storage_by_run_bytes"`
	TemporaryStorageSamples  int                  `json:"temporary_storage_samples"`
	MaxTemporaryStorageBytes int64                `json:"max_temporary_storage_bytes"`
	DatabaseSizeRatios       []*float64           `json:"database_size_ratios"`
	DatabaseSizeSamples      int                  `json:"database_size_samples"`
	MaxDatabaseSizeRatio     float64              `json:"max_database_size_ratio"`
	AtomicityVerifiedRuns    int                  `json:"atomicity_verified_runs"`
	ValidEventRuns           int                  `json:"valid_event_runs"`
	P95Formula               string               `json:"p95_formula"`
	RawSamples               RawEvidence          `json:"raw_samples"`
	Checks                   map[string]Check     `json:"checks"`
	Limitations              []string             `json:"limitations,omitempty"`
}

// LargeOperationRequirementIDs returns the exact operation-specific
// traceability set. PERF IDs apply to every large-operation resource run.
func LargeOperationRequirementIDs(operation LargeOperation) []string {
	switch operation {
	case LargeOperationCopy:
		return []string{"DFF-006", "PERF-004", "PERF-005"}
	case LargeOperationExactReplace:
		return []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"}
	case LargeOperationAutoTranslation:
		return []string{"TR-005", "PERF-004", "PERF-005"}
	default:
		return nil
	}
}

// RunLargeOperation executes ten independent prepare/apply/verify/compact /
// fresh-load runs. Apply errors and timeouts remain in apply-wall samples.
func RunLargeOperation(ctx context.Context, cfg LargeOperationConfig, adapter LargeOperationAdapter, requests LargeOperationRequestFactory, identity Identity) (LargeOperationSummary, error) {
	if adapter == nil || requests == nil {
		return LargeOperationSummary{}, errors.New("large-operation adapter and request factory are required")
	}
	if err := cfg.Validate(); err != nil {
		return LargeOperationSummary{}, err
	}
	if err := ValidateIdentity(identity); err != nil {
		return LargeOperationSummary{}, err
	}
	if cfg.Mode == ModeReference && cfg.Backend == "" {
		return LargeOperationSummary{}, errors.New("reference large operation requires a nonempty configured backend")
	}
	if cfg.Backend != "" && identity.Backend != cfg.Backend {
		return LargeOperationSummary{}, fmt.Errorf("configured backend %q does not match identity backend %q", cfg.Backend, identity.Backend)
	}
	if cfg.Mode == ModeReference {
		if err := ValidateReferenceIdentity(identity, nil); err != nil {
			return LargeOperationSummary{}, err
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	raw := NewRawWriter(cfg.RawSamples)
	s := LargeOperationSummary{
		Suite: "large_atomic_" + string(cfg.Operation), RequirementIDs: LargeOperationRequirementIDs(cfg.Operation),
		Mode: cfg.Mode, Synthetic: identity.Synthetic, Identity: identity, Config: cfg,
		P95Formula: "rank=ceil(0.95*N); duration=sorted[rank-1]", PerformanceStatus: "not_measured",
		Checks: make(map[string]Check),
	}
	allPrepareValid := true
	allApplyMeasurementsValid := true
	allLockMeasurementsValid := true
	allTempMeasurementsValid := true
	allCompactionValid := true
	allFreshSizeValid := true
	metricsValid := true
	successfulApplyRuns := 0
	var runErr error

	for run := 1; run <= cfg.Runs; run++ {
		request, err := requests.NewLargeOperationRequest(ctx, cfg.Operation, run)
		if err != nil {
			runErr = err
			break
		}
		request.Operation = cfg.Operation
		request.Run = run
		request.ExpectedValues = cfg.ExpectedValues
		request.Dataset = identity.Dataset
		sample := RawLargeOperationSample{
			RecordType: "large_operation", Mode: cfg.Mode, Backend: cfg.Backend,
			Operation: cfg.Operation, Run: run, Request: request,
		}
		prepareCtx, cancelPrepare := context.WithTimeout(ctx, cfg.PrepareTimeout)
		prepareStarted := now()
		prepare, prepareErr := adapter.PrepareRun(prepareCtx, request)
		prepare.EndedAt = now()
		if prepare.StartedAt.IsZero() {
			prepare.StartedAt = prepareStarted
		}
		cancelPrepare()
		sample.Prepare = prepare
		sample.PrepareError = ErrorString(prepareErr)
		if prepareErr != nil || !validPrepareEvidence(prepare, cfg, cfg.Mode == ModeReference) {
			allPrepareValid = false
			sample.ExclusionReason = "prepare failed or lacked evidence; apply was not attempted"
			if prepareErr == nil {
				sample.PrepareError = "prepare evidence is incomplete"
			}
			if err := raw.Write(sample); err != nil {
				runErr = err
				break
			}
			continue
		}

		sample.ApplyAttempted = true
		sample.IncludedInPercentile = true
		s.RunsAttempted++
		observedStarted := now()
		applyCtx, cancelApply := context.WithTimeout(ctx, cfg.ApplyTimeout)
		apply, applyErr := adapter.Apply(applyCtx, request)
		observedEnded := now()
		timedOut := IsTimeout(applyCtx, applyErr)
		cancelApply()
		observedWall := observedEnded.Sub(observedStarted)
		applyWall := observedWall
		applyBasis := TimingClientObserved
		if apply.ApplyWallNanos != nil && *apply.ApplyWallNanos >= 0 && apply.ApplyWallBasis != "" {
			applyWall = time.Duration(*apply.ApplyWallNanos)
			applyBasis = apply.ApplyWallBasis
		} else {
			allApplyMeasurementsValid = false
			sample.EvidenceErrors = append(sample.EvidenceErrors, "apply-wall storage-boundary measurement is missing")
		}
		if cfg.Mode == ModeReference && apply.Synthetic {
			allApplyMeasurementsValid = false
			allLockMeasurementsValid = false
			allTempMeasurementsValid = false
			sample.EvidenceErrors = append(sample.EvidenceErrors, "synthetic apply measurements are not reference evidence")
		}
		if apply.WriteLockNanos == nil || *apply.WriteLockNanos < 0 || apply.WriteLockBasis == "" {
			allLockMeasurementsValid = false
			sample.EvidenceErrors = append(sample.EvidenceErrors, "write-lock measurement is missing")
		} else {
			value := *apply.WriteLockNanos
			s.WriteLockDurationsNanos = append(s.WriteLockDurationsNanos, value)
		}
		if apply.TemporaryStoragePeakBytes == nil || *apply.TemporaryStoragePeakBytes < 0 || apply.TemporaryStorageBasis == "" {
			allTempMeasurementsValid = false
			sample.EvidenceErrors = append(sample.EvidenceErrors, "temporary-storage peak measurement is missing")
			s.TemporaryStorageByRun = append(s.TemporaryStorageByRun, nil)
		} else {
			value := *apply.TemporaryStoragePeakBytes
			s.TemporaryStorageByRun = append(s.TemporaryStorageByRun, &value)
			if value > s.MaxTemporaryStorageBytes {
				s.MaxTemporaryStorageBytes = value
			}
		}
		s.ApplyWallDurationsNanos = append(s.ApplyWallDurationsNanos, applyWall.Nanoseconds())
		sample.ObservedWallNanos = observedWall.Nanoseconds()
		sample.ApplyWallNanos = applyWall.Nanoseconds()
		sample.ApplyWallBasis = applyBasis
		sample.Apply = apply
		sample.ApplyError = ErrorString(applyErr)
		sample.Timeout = timedOut
		sample.Committed = apply.Committed

		verifyCtx, cancelVerify := context.WithTimeout(ctx, cfg.MaintenanceTimeout)
		atomicity, atomicityErr := adapter.VerifyAtomicity(verifyCtx, request)
		if atomicityErr == nil {
			atomicityErr = verifyCtx.Err()
		}
		cancelVerify()
		if atomicityErr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("large operation run %d verify atomicity: %w", run, atomicityErr))
		}
		sample.Atomicity = atomicity
		sample.AtomicityError = ErrorString(atomicityErr)
		if atomicityErr == nil && atomicity.Verified && atomicity.Method != "" && (cfg.Mode != ModeReference || !atomicity.Synthetic) {
			s.AtomicityVerifiedRuns++
		} else {
			sample.EvidenceErrors = append(sample.EvidenceErrors, "atomicity was not independently verified")
		}
		if cfg.ExpectedDurableEvents >= 0 {
			eventCtx, cancelEvent := context.WithTimeout(ctx, cfg.MaintenanceTimeout)
			events, eventErr := adapter.DurablePostCommitEventCount(eventCtx, request)
			if eventErr == nil {
				eventErr = eventCtx.Err()
			}
			cancelEvent()
			if eventErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("large operation run %d durable event verification: %w", run, eventErr))
			}
			sample.Events = events
			sample.EventError = ErrorString(eventErr)
			if eventErr == nil && events.Durable && events.PostCommit && events.Method != "" && events.Count == int64(cfg.ExpectedDurableEvents) && (cfg.Mode != ModeReference || !events.Synthetic) {
				s.ValidEventRuns++
			} else {
				sample.EvidenceErrors = append(sample.EvidenceErrors, "durable post-commit event evidence does not match the expected count")
			}
		}

		applyGood := applyErr == nil && apply.Committed && !timedOut
		if applyGood {
			successfulApplyRuns++
			compactionCtx, cancelCompaction := context.WithTimeout(ctx, cfg.MaintenanceTimeout)
			compaction, compactionErr := adapter.Compact(compactionCtx, request)
			if compactionErr == nil {
				compactionErr = compactionCtx.Err()
			}
			cancelCompaction()
			if compactionErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("large operation run %d compaction: %w", run, compactionErr))
			}
			sample.Compaction = compaction
			sample.CompactionError = ErrorString(compactionErr)
			if compactionErr != nil || !compaction.Completed || compaction.Procedure == "" || compaction.PostCompactionDatabaseSizeBytes == nil || *compaction.PostCompactionDatabaseSizeBytes <= 0 || (cfg.Mode == ModeReference && compaction.Synthetic) {
				allCompactionValid = false
				sample.EvidenceErrors = append(sample.EvidenceErrors, "compaction or post-compaction database size evidence is incomplete")
			} else {
				freshCtx, cancelFresh := context.WithTimeout(ctx, cfg.MaintenanceTimeout)
				fresh, freshErr := adapter.FreshDesiredStateDatabaseSize(freshCtx, request)
				if freshErr == nil {
					freshErr = freshCtx.Err()
				}
				cancelFresh()
				if freshErr != nil {
					runErr = errors.Join(runErr, fmt.Errorf("large operation run %d fresh database size: %w", run, freshErr))
				}
				sample.FreshDatabase = fresh
				sample.FreshDatabaseError = ErrorString(freshErr)
				if freshErr != nil || !fresh.FreshlyLoaded || !fresh.DesiredStateVerified || fresh.SizeBytes == nil || *fresh.SizeBytes <= 0 || fresh.Method == "" || (cfg.Mode == ModeReference && fresh.Synthetic) {
					allFreshSizeValid = false
					sample.EvidenceErrors = append(sample.EvidenceErrors, "fresh desired-state database size evidence is incomplete")
				} else {
					ratio := float64(*compaction.PostCompactionDatabaseSizeBytes) / float64(*fresh.SizeBytes)
					sample.DatabaseSizeRatio = &ratio
					s.DatabaseSizeRatios = append(s.DatabaseSizeRatios, &ratio)
					if ratio > s.MaxDatabaseSizeRatio {
						s.MaxDatabaseSizeRatio = ratio
					}
				}
			}
		} else {
			allCompactionValid = false
			allFreshSizeValid = false
			sample.EvidenceErrors = append(sample.EvidenceErrors, "apply did not commit; compaction and fresh-size comparison were not applicable")
		}
		if err := raw.Write(sample); err != nil {
			runErr = err
			break
		}
	}

	if len(s.ApplyWallDurationsNanos) > 0 {
		calculation, calculationErr := metrics.SummarizeValues(s.ApplyWallDurationsNanos, 0.95)
		if calculationErr != nil {
			metricsValid = false
			runErr = errors.Join(runErr, calculationErr)
		} else {
			s.SortedApplyWallNanos = calculation.SortedSamples
			s.ApplyWallP95Nanos = calculation.PercentileValue
			s.ApplyWallP95Rank = calculation.PercentileRank
		}
	}
	if len(s.WriteLockDurationsNanos) > 0 {
		calculation, calculationErr := metrics.SummarizeValues(s.WriteLockDurationsNanos, 0.95)
		if calculationErr != nil {
			metricsValid = false
			runErr = errors.Join(runErr, calculationErr)
		} else {
			s.SortedWriteLockNanos = calculation.SortedSamples
			s.WriteLockP95Nanos = calculation.PercentileValue
			s.WriteLockP95Rank = calculation.PercentileRank
		}
	}
	s.WriteLockSamples = len(s.WriteLockDurationsNanos)
	s.TemporaryStorageSamples = 0
	for _, value := range s.TemporaryStorageByRun {
		if value != nil {
			s.TemporaryStorageSamples++
		}
	}
	s.DatabaseSizeSamples = 0
	for _, value := range s.DatabaseSizeRatios {
		if value != nil {
			s.DatabaseSizeSamples++
		}
	}
	s.RawSamples = rawEvidence(raw)
	if runErr != nil {
		s.Limitations = append(s.Limitations, runErr.Error())
	}
	s.Checks["ten_apply_runs"] = Evaluate(cfg.Runs == 10 && s.RunsAttempted == 10 && len(s.ApplyWallDurationsNanos) == 10, s.RunsAttempted, 10)
	s.Checks["successful_apply_runs"] = Evaluate(cfg.Runs == 10 && successfulApplyRuns == 10, successfulApplyRuns, 10)
	s.Checks["raw_samples_present"] = Evaluate(s.RawSamples.Included, s.RawSamples.Records, ">0")
	rawExact := raw.Err() == nil && s.RawSamples.Included && s.RawSamples.Records == uint64(cfg.Runs) && len(s.RawSamples.SHA256) == 64
	s.Checks["raw_samples_exact"] = Evaluate(rawExact, s.RawSamples.Records, cfg.Runs)
	s.Checks["metric_calculation"] = Evaluate(metricsValid, metricsValid, true)
	if cfg.Mode != ModeReference {
		for _, name := range []string{"prepare_evidence", "apply_wall_p95", "write_lock_p95", "temporary_storage", "database_size_ratio", "atomicity", "durable_events", "reference_identity"} {
			s.Checks[name] = NotEvaluated("smoke mode tests mechanics only; no performance claim is made")
		}
		s.Limitations = append(s.Limitations, "Synthetic/smoke measurements are not reference performance evidence; cgroup memory is reported separately.")
		return s, runErr
	}
	blockerReasons := applyReferenceEvidenceBlockers(s.Checks,
		referenceEvidenceBlocker{check: "same_run_memory", reason: "same-window load and idle memory evaluations are not attached"},
		referenceEvidenceBlocker{check: "disposable_warmups_and_initial_state", reason: "three disposable warm-ups and identical hashed initial-state evidence are not attached"},
		referenceEvidenceBlocker{check: "compaction_fresh_load_procedures", reason: "backend-specific compaction and equivalent fresh-load procedure proof is not attached"},
		referenceEvidenceBlocker{check: "independent_desired_state", reason: "post-compaction desired content and revision verification is not attached"},
		referenceEvidenceBlocker{check: "run_fresh_product_ulid", reason: "fresh auditable run nonce and cross-run ULID replay verification are not attached"},
	)
	s.Limitations = append(s.Limitations, blockerReasons...)
	eventsValid := cfg.ExpectedDurableEvents < 0 || s.ValidEventRuns == 10
	eligible := len(blockerReasons) == 0 && !identity.Synthetic && runErr == nil && rawExact &&
		s.RunsAttempted == 10 && successfulApplyRuns == 10 && allPrepareValid && allApplyMeasurementsValid &&
		allLockMeasurementsValid && s.WriteLockSamples == 10 && allTempMeasurementsValid && s.TemporaryStorageSamples == 10 &&
		allCompactionValid && allFreshSizeValid && s.DatabaseSizeSamples == 10 && s.AtomicityVerifiedRuns == 10 && eventsValid
	s.AcceptanceEligible = eligible
	s.Checks["prepare_evidence"] = acceptanceCheck(eligible, allPrepareValid, allPrepareValid, true, eligible)
	s.Checks["apply_wall_p95"] = acceptanceCheck(eligible && allApplyMeasurementsValid, s.ApplyWallP95Nanos < cfg.ApplyWallBudget.Nanoseconds(), s.ApplyWallP95Nanos, "<10s", eligible)
	s.Checks["write_lock_p95"] = acceptanceCheck(eligible && allLockMeasurementsValid && s.WriteLockSamples == 10, s.WriteLockP95Nanos < cfg.WriteLockBudget.Nanoseconds(), s.WriteLockP95Nanos, "<5s", eligible)
	s.Checks["temporary_storage"] = acceptanceCheck(eligible && allTempMeasurementsValid && s.TemporaryStorageSamples == 10, s.MaxTemporaryStorageBytes < cfg.TemporaryStorageBudget, s.MaxTemporaryStorageBytes, "<1GiB per run", eligible)
	s.Checks["database_size_ratio"] = acceptanceCheck(eligible && allCompactionValid && allFreshSizeValid && s.DatabaseSizeSamples == 10, s.MaxDatabaseSizeRatio <= cfg.DatabaseSizeRatioBudget, s.MaxDatabaseSizeRatio, "<=1.25", eligible)
	s.Checks["atomicity"] = acceptanceCheck(eligible, s.AtomicityVerifiedRuns == 10, s.AtomicityVerifiedRuns, 10, eligible)
	if cfg.ExpectedDurableEvents >= 0 {
		s.Checks["durable_events"] = acceptanceCheck(eligible, s.ValidEventRuns == 10, s.ValidEventRuns, 10, eligible)
	} else {
		s.Checks["durable_events"] = Check{Status: "not_applicable", Reason: "auto-translation uses value events rather than one environment-replaced event"}
	}
	s.Checks["reference_identity"] = acceptanceCheck(eligible, !identity.Synthetic, identity.Backend, "real sqlite or postgres", eligible)
	if !eligible {
		s.Limitations = append(s.Limitations, "Reference acceptance is ineligible until ten successful large-operation runs and all independent resource evidence complete.")
	}
	s.Limitations = append(s.Limitations, "PERF-004 remains not_evaluated until same-run load and idle memory evidence is attached.")
	s.PerformanceStatus = statusForChecks(s.Checks)
	return s, runErr
}

func validPrepareEvidence(e LargeOperationPrepareEvidence, cfg LargeOperationConfig, reference bool) bool {
	valid := e.InitialStateRestored && e.OperationInputStaged && e.StagedValueCount == cfg.ExpectedValues && e.Evidence != "" && !e.StartedAt.IsZero() && !e.EndedAt.IsZero() && !e.EndedAt.Before(e.StartedAt)
	return valid && (!reference || !e.Synthetic)
}

func sortedCopy(values []int64) []int64 {
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

func percentileSorted(sorted []int64, p float64) (int64, int) {
	rank, value, err := metrics.NearestRank(sorted, p)
	if err != nil {
		return 0, 0
	}
	return value, rank
}
