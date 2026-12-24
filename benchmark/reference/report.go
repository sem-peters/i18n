package reference

import (
	"github.com/sempeters/i18n/benchmark/memory"
	"github.com/sempeters/i18n/benchmark/runner"
)

// TargetEvaluation is one DFF-006/PERF-004 target evaluation of one leg. The
// status vocabulary is deliberately pass/fail/not_evaluated; the common
// envelope validator recursively rejects non-pass metadata in passed envelopes,
// so a leg that evaluates any target as failed or not_evaluated must never
// claim acceptance_eligible — the adapter fails that envelope honestly.
type TargetEvaluation struct {
	Status string `json:"status"` // "pass" | "fail" | "not_evaluated"
	Actual any    `json:"actual,omitempty"`
	Target any    `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// artifactRef declares one raw evidence artifact (path + sha256 + bytes) — the
// shape the benchmarkreport adapter independently re-verifies against the
// filesystem.
type artifactRef struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// memoryEvidence publishes the PERF-004 evaluations of one leg plus the
// boundary mapping. The raw collections are separate hashed artifacts. The
// artifact references are pointers with omitempty so a leg that skipped
// memory collection (developer dry-run) or failed before sampling never
// serializes an empty-path artifact object.
type memoryEvidence struct {
	ApplicationBoundary string                `json:"application_boundary"`
	DatabaseBoundary    string                `json:"database_boundary"`
	BoundaryNote        string                `json:"boundary_note"`
	Load                memory.LoadEvaluation `json:"load"`
	Idle                memory.IdleEvaluation `json:"idle"`
	LoadRawArtifact     *artifactRef          `json:"load_raw_artifact,omitempty"`
	IdleRawArtifact     *artifactRef          `json:"idle_raw_artifact,omitempty"`
}

// shapeEvidence publishes the loaded scope of one leg.
type shapeEvidence struct {
	Name             string   `json:"name"`
	Reference        bool     `json:"reference"`
	Application      string   `json:"application"`
	SourceEnv        string   `json:"source_environment"`
	TargetEnv        string   `json:"target_environment"`
	Locales          int      `json:"locales"`
	Namespaces       int      `json:"namespaces"`
	KeysPerNamespace int      `json:"keys_per_namespace"`
	Environments     []string `json:"environments"`
	ValuesPerEnv     int64    `json:"values_per_environment"`
	LoadedValues     int64    `json:"loaded_source_values"`
	Note             string   `json:"note"`
}

// datasetEvidenceRoot publishes the dataset binding of one leg.
type datasetEvidenceRoot struct {
	CacheHit            bool   `json:"cache_hit"`
	CachePath           string `json:"cache_path"`
	ContentFingerprint  string `json:"content_fingerprint"`
	ProfileFingerprint  string `json:"profile_fingerprint_sha256"`
	ScanDurationNanos   int64  `json:"scan_duration_nanos"`
	TotalValues         int64  `json:"total_values"`
	ValidationComplete  bool   `json:"validation_complete"`
	ValidationValid     bool   `json:"validation_valid"`
	ProfileScanComplete bool   `json:"profile_scan_complete"`
	ProfileValid        bool   `json:"profile_valid"`
	GeneratorSchema     string `json:"generator_schema"`
	Seed                string `json:"seed"`
}

// warmupEvidence publishes the three disposable warm-up cycles (profile
// largeOperationDisposableWarmups = 3) that precede the measured runs.
type warmupEvidence struct {
	Completed            int     `json:"completed"`
	WallNanos            []int64 `json:"wall_nanos"`
	InitialStateRestored []bool  `json:"initial_state_restored"`
	Note                 string  `json:"note"`
}

// LegResult is the curated per-leg result object the benchmarkreport adapter
// validates and embeds into the common envelope backend result.
type LegResult struct {
	RawSamples               runner.RawEvidence          `json:"raw_samples"`
	OperationsCompleted      int                         `json:"operations_completed"`
	P95Nanos                 int64                       `json:"p95_nanos"`
	RunsCompleted            int                         `json:"runs_completed"`
	ApplyWallDurationsNanos  []int64                     `json:"apply_wall_durations_nanos"`
	SortedApplyWallNanos     []int64                     `json:"sorted_apply_wall_nanos"`
	ApplyWallP95Nanos        int64                       `json:"apply_wall_p95_nanos"`
	ApplyWallP95Rank         int                         `json:"apply_wall_p95_rank"`
	WriteLockDurationsNanos  []int64                     `json:"write_lock_durations_nanos"`
	SortedWriteLockNanos     []int64                     `json:"sorted_write_lock_nanos"`
	WriteLockP95Nanos        int64                       `json:"write_lock_p95_nanos"`
	WriteLockP95Rank         int                         `json:"write_lock_p95_rank"`
	MaxTemporaryStorageBytes int64                       `json:"max_temporary_storage_bytes"`
	TemporaryStorageByRun    []*int64                    `json:"temporary_storage_by_run_bytes"`
	MaxDatabaseSizeRatio     float64                     `json:"max_database_size_ratio"`
	DatabaseSizeRatios       []*float64                  `json:"database_size_ratios"`
	AtomicityVerifiedRuns    int                         `json:"atomicity_verified_runs"`
	ValidEventRuns           int                         `json:"valid_event_runs"`
	PostCompactionContentOK  int                         `json:"post_compaction_content_verified_runs"`
	P95Formula               string                      `json:"p95_formula"`
	Targets                  map[string]TargetEvaluation `json:"targets"`
	Memory                   memoryEvidence              `json:"memory"`
}

// LegReport is one backend leg of the native report.
type LegReport struct {
	Backend            string              `json:"backend"`
	Status             string              `json:"status"` // "valid" | "invalid"
	IntegrationStatus  string              `json:"integration_status"`
	RealBackend        bool                `json:"real_backend"`
	Synthetic          bool                `json:"synthetic"`
	AcceptanceEligible bool                `json:"acceptance_eligible"`
	ReferenceEvidence  bool                `json:"reference_evidence"`
	PerformanceStatus  string              `json:"performance_status"`
	AcceptanceStatus   string              `json:"acceptance_status"`
	Identity           runner.Identity     `json:"identity"`
	Hardware           HardwareIdentity    `json:"hardware"`
	Shape              shapeEvidence       `json:"shape"`
	Dataset            datasetEvidenceRoot `json:"dataset"`
	Warmups            warmupEvidence      `json:"warmups"`
	Result             LegResult           `json:"result"`
	RawArtifacts       []artifactRef       `json:"raw_artifacts"`
	Blockers           []string            `json:"blockers,omitempty"`
	Limitations        []string            `json:"limitations,omitempty"`
	Error              string              `json:"error,omitempty"`
}

// RootReport is the merged native report of one suite invocation (both legs).
type RootReport struct {
	Suite              string              `json:"suite"`
	Kind               string              `json:"kind"`
	Mode               string              `json:"mode"`
	Status             string              `json:"status"` // "valid" | "invalid"
	RequirementIDs     []string            `json:"requirement_ids"`
	Synthetic          bool                `json:"synthetic"`
	AcceptanceEligible bool                `json:"acceptance_eligible"`
	ReferenceEvidence  bool                `json:"reference_evidence"`
	PerformanceStatus  string              `json:"performance_status"`
	AcceptanceStatus   string              `json:"acceptance_status"`
	Hardware           HardwareIdentity    `json:"hardware"`
	Profile            profileEvidence     `json:"profile"`
	Dataset            datasetEvidenceRoot `json:"dataset"`
	Backends           []LegReport         `json:"backends"`
	Blockers           []string            `json:"blockers,omitempty"`
	Limitations        []string            `json:"limitations,omitempty"`
	Error              string              `json:"error,omitempty"`
}

// profileEvidence publishes the verified normative profile binding.
type profileEvidence struct {
	Path                  string `json:"path"`
	SHA256                string `json:"sha256"`
	Seed                  string `json:"seed"`
	ProfileVersion        string `json:"profile_version"`
	VerifiedAgainstPinned bool   `json:"verified_against_pinned"`
}
