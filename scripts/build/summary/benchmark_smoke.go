package summary

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const (
	// BenchmarkSmokeSuite is the real storage-mechanics smoke suite. Its passed
	// policy is deliberately suite-specific; other benchmark suites keep their
	// own approved backend scope.
	BenchmarkSmokeSuite = "benchmark_smoke"

	benchmarkSmokeSchema                  = "i18n.storage-backendsmoke.v1"
	benchmarkSmokeProfile                 = "storage-runner-mechanics-v1"
	benchmarkSmokeAcceptanceScope         = "storage-runner-mechanics-only"
	benchmarkSmokeFixtureSchema           = "i18n.storage-backendsmoke-fixture.v1"
	benchmarkSmokeSampleSchema            = "i18n.storage-backendsmoke-sample.v1"
	benchmarkSmokeWallTimeUnit            = "nanoseconds"
	benchmarkSmokeWallTimeSemantics       = "storage_fixture_wall_time_including_cleanup_not_request_latency"
	benchmarkSmokeFixtureSeed       int64 = 20261222
	benchmarkSmokeFixtureRows             = 200
	maxRetainedEvidenceBytes        int64 = 64 << 20
)

type benchmarkSmokeReport struct {
	SchemaVersion              string                        `json:"schema_version"`
	Profile                    string                        `json:"profile"`
	Suite                      string                        `json:"suite"`
	Status                     string                        `json:"status"`
	ContextStatus              string                        `json:"context_status"`
	ErrorCode                  string                        `json:"error_code"`
	Error                      string                        `json:"error"`
	AcceptanceScope            string                        `json:"acceptance_scope"`
	AcceptanceStatus           string                        `json:"acceptance_status"`
	AcceptanceEligible         *bool                         `json:"acceptance_eligible"`
	RequirementAcceptance      string                        `json:"requirement_acceptance"`
	RealBackend                *bool                         `json:"real_backend"`
	Synthetic                  *bool                         `json:"synthetic"`
	ReferenceEvidence          *bool                         `json:"reference_evidence"`
	PerformanceAcceptance      string                        `json:"performance_acceptance"`
	PerformanceTargetsMeasured *bool                         `json:"performance_targets_measured"`
	PerformanceStatus          string                        `json:"performance_status"`
	Mode                       string                        `json:"mode"`
	WallTimeUnit               string                        `json:"wall_time_unit"`
	WallTimeSemantics          string                        `json:"wall_time_semantics"`
	StartedAt                  time.Time                     `json:"started_at"`
	FinishedAt                 time.Time                     `json:"finished_at"`
	Fixture                    benchmarkSmokeFixtureEvidence `json:"fixture"`
	Backends                   []benchmarkSmokeLeg           `json:"backends"`
	CrossBackend               benchmarkSmokeCrossBackend    `json:"cross_backend"`
	Artifacts                  []benchmarkSmokeArtifact      `json:"artifacts"`
}

type benchmarkSmokeFixtureEvidence struct {
	SchemaVersion            string   `json:"schema_version"`
	Seed                     int64    `json:"seed"`
	MigrationVersion         int64    `json:"migration_version"`
	MigrationName            string   `json:"migration_name"`
	Statements               []string `json:"statements"`
	ConfiguredRows           int      `json:"configured_rows"`
	ConfiguredNullValues     int      `json:"configured_null_values"`
	ConfiguredEmptyValues    int      `json:"configured_empty_values"`
	ConfiguredNonEmptyValues int      `json:"configured_non_empty_values"`
	DefinitionSHA256         string   `json:"definition_sha256"`
}

type benchmarkSmokeCrossBackend struct {
	IdenticalAssertions      *bool `json:"identical_assertions"`
	IdenticalOperationCounts *bool `json:"identical_operation_counts"`
	IdenticalFinalState      *bool `json:"identical_final_state"`
	Passed                   *bool `json:"passed"`
}

type benchmarkSmokeLeg struct {
	Backend          string                             `json:"backend"`
	Status           string                             `json:"status"`
	ContextStatus    string                             `json:"context_status"`
	RealBackend      *bool                              `json:"real_backend"`
	Synthetic        *bool                              `json:"synthetic"`
	IdentityVerified *bool                              `json:"identity_verified"`
	Version          string                             `json:"version"`
	Adapter          string                             `json:"adapter"`
	Isolation        string                             `json:"isolation"`
	Operations       map[string]benchmarkSmokeOperation `json:"operations"`
	Assertions       []benchmarkSmokeAssertion          `json:"assertions"`
	FinalStateSHA256 string                             `json:"final_state_sha256"`
	Artifact         *benchmarkSmokeArtifact            `json:"artifact"`
	ErrorCode        string                             `json:"error_code"`
	Error            string                             `json:"error"`
}

type benchmarkSmokeOperation struct {
	Attempted        *uint64 `json:"attempted"`
	Succeeded        *uint64 `json:"succeeded"`
	Failed           *uint64 `json:"failed"`
	ExpectedFailures *uint64 `json:"expected_failures"`
	Timeouts         *uint64 `json:"timeouts"`
	TimeoutStatus    string  `json:"timeout_status"`
	TotalDurationNS  *int64  `json:"total_duration_ns"`
	DurationStatus   string  `json:"duration_status"`
}

type benchmarkSmokeAssertion struct {
	Name     string `json:"name"`
	Expected any    `json:"expected"`
	Actual   any    `json:"actual"`
	Passed   *bool  `json:"passed"`
}

type benchmarkSmokeArtifact struct {
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
	Role    string `json:"role"`
	Backend string `json:"backend"`
}

type benchmarkSmokeFixtureDefinition struct {
	SchemaVersion string `json:"schemaVersion"`
	Seed          int64  `json:"seed"`
	Migration     struct {
		Version    int64    `json:"version"`
		Name       string   `json:"name"`
		Statements []string `json:"statements"`
	} `json:"migration"`
	Values []struct {
		ID       string  `json:"id"`
		Value    *string `json:"value"`
		Revision int64   `json:"revision"`
	} `json:"values"`
}

type benchmarkSmokeFixtureResult struct {
	Backend                string `json:"backend"`
	Version                string `json:"version"`
	IdentityVerified       *bool  `json:"identity_verified"`
	Inserted               *int   `json:"inserted"`
	ExactReads             *int   `json:"exact_reads"`
	Updated                *int   `json:"updated"`
	UpdatedExactReads      *int   `json:"updated_exact_reads"`
	MissingVsEmptyVerified *bool  `json:"missing_vs_empty_verified"`
	CommittedRows          *int   `json:"committed_rows"`
	CommittedEvents        *int   `json:"committed_events"`
	RollbackRows           *int   `json:"rollback_rows"`
	RollbackEvents         *int   `json:"rollback_events"`
	SnapshotValue          string `json:"snapshot_value"`
	SnapshotPayload        string `json:"snapshot_payload"`
	FinalStateSHA256       string `json:"final_state_sha256"`
	CleanupVerified        *bool  `json:"cleanup_verified"`
}

type benchmarkSmokeSample struct {
	SchemaVersion     string  `json:"schemaVersion"`
	Backend           string  `json:"backend"`
	Operation         string  `json:"operation"`
	Sequence          *uint64 `json:"sequence"`
	ConfiguredRows    *int    `json:"configured_rows"`
	Attempted         *uint64 `json:"attempted"`
	Succeeded         *uint64 `json:"succeeded"`
	Failed            *uint64 `json:"failed"`
	ExpectedFailures  *uint64 `json:"expected_failures"`
	OK                *bool   `json:"ok"`
	ContextStatus     string  `json:"context_status"`
	Timeouts          *uint64 `json:"timeouts"`
	TimeoutStatus     string  `json:"timeout_status"`
	DurationNS        *int64  `json:"duration_ns"`
	DurationUnit      string  `json:"duration_unit"`
	DurationSemantics string  `json:"duration_semantics"`
	Error             string  `json:"error"`
}

var benchmarkSmokeRequiredOperations = []string{
	"shared_fixture_total",
	"fixture_migration",
	"insert",
	"exact_read",
	"updated_exact_read",
	"update",
	"missing_vs_empty",
	"transaction_commit",
	"atomic_snapshot_read",
	"forced_rollback",
	"final_state_read",
	"identity_and_cleanup",
}

func isPassedRealBenchmarkSmoke(envelope Envelope) bool {
	return envelope.Kind == KindBenchmark && envelope.Suite == BenchmarkSmokeSuite && envelope.Status == StatusPassed
}

func (envelope Envelope) validatePassedBenchmarkSmoke() error {
	var report benchmarkSmokeReport
	if err := decodeBenchmarkSmokeJSON(envelope.Result, &report); err != nil {
		return fmt.Errorf("passed benchmark_smoke requires a native storage-mechanics result: %w", err)
	}
	if err := report.validateScope(envelope); err != nil {
		return err
	}
	reportLegs, err := report.validatedLegs()
	if err != nil {
		return err
	}
	for index, backend := range envelope.Backends {
		var leg benchmarkSmokeLeg
		if err := decodeBenchmarkSmokeJSON(backend.Result, &leg); err != nil {
			return fmt.Errorf("backends[%d].result is not benchmark_smoke leg evidence: %w", index, err)
		}
		reportLeg, ok := reportLegs[backend.Backend]
		if !ok || !reflect.DeepEqual(leg, reportLeg) {
			return fmt.Errorf("backends[%d] %s result does not match the native benchmark_smoke report leg", index, backend.Backend)
		}
	}
	if err := report.validateCrossBackend(reportLegs); err != nil {
		return err
	}
	if err := report.validateArtifacts(reportLegs); err != nil {
		return err
	}
	if err := report.validateRequirementEvidence(envelope.Requirements, reportLegs); err != nil {
		return err
	}
	return nil
}

func (report benchmarkSmokeReport) validateScope(envelope Envelope) error {
	if report.SchemaVersion != benchmarkSmokeSchema || report.Profile != benchmarkSmokeProfile || report.Suite != BenchmarkSmokeSuite {
		return fmt.Errorf("passed benchmark_smoke has wrong native schema, profile, or suite identity")
	}
	if report.Status != "passed" || report.ErrorCode != "" || report.Error != "" {
		return fmt.Errorf("passed benchmark_smoke has contradictory native status or error evidence")
	}
	if err := validateBenchmarkSmokeContext(report.ContextStatus, "result.context_status"); err != nil {
		return err
	}
	if report.AcceptanceScope != benchmarkSmokeAcceptanceScope || report.AcceptanceStatus != "mechanics_passed" || report.RequirementAcceptance != "not_claimed" {
		return fmt.Errorf("passed benchmark_smoke requires coherent storage-runner-mechanics-only scope with requirement_acceptance=not_claimed")
	}
	if report.AcceptanceEligible != nil || report.PerformanceStatus != "" || report.Mode != "" {
		return fmt.Errorf("passed benchmark_smoke mechanics evidence must not declare acceptance eligibility, performance status, or another mode")
	}
	if !boolPointerValue(report.RealBackend, true) || !boolPointerValue(report.Synthetic, false) || !boolPointerValue(report.ReferenceEvidence, false) || !boolPointerValue(report.PerformanceTargetsMeasured, false) {
		return fmt.Errorf("passed benchmark_smoke requires explicit real_backend=true, synthetic=false, reference_evidence=false, and performance_targets_measured=false")
	}
	if report.PerformanceAcceptance != "not_claimed" || report.WallTimeUnit != benchmarkSmokeWallTimeUnit || report.WallTimeSemantics != benchmarkSmokeWallTimeSemantics {
		return fmt.Errorf("passed benchmark_smoke has incoherent performance or wall-time scope")
	}
	if report.StartedAt.IsZero() || report.FinishedAt.IsZero() || report.FinishedAt.Before(report.StartedAt) {
		return fmt.Errorf("passed benchmark_smoke has invalid native timestamps")
	}
	if !report.StartedAt.Equal(envelope.StartedAt) || !report.FinishedAt.Equal(envelope.FinishedAt) {
		return fmt.Errorf("passed benchmark_smoke envelope timestamps do not match native evidence")
	}
	if err := report.Fixture.validate(); err != nil {
		return err
	}
	return nil
}

func (fixture benchmarkSmokeFixtureEvidence) validate() error {
	if fixture.SchemaVersion != benchmarkSmokeFixtureSchema || fixture.Seed != benchmarkSmokeFixtureSeed ||
		fixture.MigrationVersion != 1 || fixture.MigrationName != "create_backendsmoke_fixture" || len(fixture.Statements) != 2 {
		return fmt.Errorf("passed benchmark_smoke has wrong fixture schema, seed, or migration identity")
	}
	if fixture.ConfiguredRows != benchmarkSmokeFixtureRows || fixture.ConfiguredNullValues != 1 ||
		fixture.ConfiguredEmptyValues != 1 || fixture.ConfiguredNonEmptyValues != benchmarkSmokeFixtureRows-2 {
		return fmt.Errorf("passed benchmark_smoke has wrong fixture shape")
	}
	if !validBenchmarkSmokeSHA256(fixture.DefinitionSHA256) {
		return fmt.Errorf("passed benchmark_smoke fixture definition_sha256 is not a lowercase SHA-256")
	}
	return nil
}

func (report benchmarkSmokeReport) validatedLegs() (map[string]benchmarkSmokeLeg, error) {
	if len(report.Backends) != 2 {
		return nil, fmt.Errorf("passed benchmark_smoke native result requires exactly one sqlite and one postgres leg")
	}
	legs := make(map[string]benchmarkSmokeLeg, 2)
	for index, leg := range report.Backends {
		if leg.Backend != "sqlite" && leg.Backend != "postgres" {
			return nil, fmt.Errorf("passed benchmark_smoke native backends[%d] has wrong backend %q", index, leg.Backend)
		}
		if _, duplicate := legs[leg.Backend]; duplicate {
			return nil, fmt.Errorf("passed benchmark_smoke native result has duplicate %s leg", leg.Backend)
		}
		if err := leg.validate(report.Fixture.ConfiguredRows); err != nil {
			return nil, fmt.Errorf("passed benchmark_smoke native %s leg: %w", leg.Backend, err)
		}
		legs[leg.Backend] = leg
	}
	if len(legs) != 2 {
		return nil, fmt.Errorf("passed benchmark_smoke native result requires exactly one sqlite and one postgres leg")
	}
	return legs, nil
}

func (leg benchmarkSmokeLeg) validate(configuredRows int) error {
	if leg.Status != "passed" || leg.ErrorCode != "" || leg.Error != "" {
		return fmt.Errorf("has contradictory status or error evidence")
	}
	if err := validateBenchmarkSmokeContext(leg.ContextStatus, "context_status"); err != nil {
		return err
	}
	if !boolPointerValue(leg.RealBackend, true) || !boolPointerValue(leg.Synthetic, false) || !boolPointerValue(leg.IdentityVerified, true) {
		return fmt.Errorf("requires explicit real_backend=true, synthetic=false, and identity_verified=true")
	}
	if strings.TrimSpace(leg.Version) == "" {
		return fmt.Errorf("requires a verified backend version")
	}
	expectedAdapter := "internal/storage/" + leg.Backend
	if leg.Backend == "postgres" {
		expectedAdapter = "internal/storage/postgres"
	}
	if leg.Adapter != expectedAdapter || leg.Isolation != "isolated-target-cleaned" {
		return fmt.Errorf("requires adapter %q and verified isolated-target cleanup", expectedAdapter)
	}
	if !validBenchmarkSmokeSHA256(leg.FinalStateSHA256) {
		return fmt.Errorf("requires a lowercase final_state_sha256")
	}
	if leg.Artifact == nil {
		return fmt.Errorf("requires raw sample artifact evidence")
	}
	if len(leg.Operations) == 0 {
		return fmt.Errorf("requires executed operation counts")
	}
	for name, operation := range leg.Operations {
		if err := operation.validate(); err != nil {
			return fmt.Errorf("operation %s: %w", name, err)
		}
	}
	for _, name := range benchmarkSmokeRequiredOperations {
		operation, ok := leg.Operations[name]
		if !ok {
			return fmt.Errorf("requires executed operation %s", name)
		}
		if name == "shared_fixture_total" && (operation.TotalDurationNS == nil || *operation.TotalDurationNS <= 0) {
			return fmt.Errorf("requires measured shared_fixture_total wall time")
		}
	}
	if len(leg.Assertions) == 0 {
		return fmt.Errorf("requires executed assertions")
	}
	assertions := make(map[string]benchmarkSmokeAssertion, len(leg.Assertions))
	for _, assertion := range leg.Assertions {
		if strings.TrimSpace(assertion.Name) == "" {
			return fmt.Errorf("contains an unnamed assertion")
		}
		if _, duplicate := assertions[assertion.Name]; duplicate {
			return fmt.Errorf("contains duplicate assertion %s", assertion.Name)
		}
		if !boolPointerValue(assertion.Passed, true) || !reflect.DeepEqual(assertion.Expected, assertion.Actual) {
			return fmt.Errorf("assertion %s is not passed with matching expected and actual values", assertion.Name)
		}
		assertions[assertion.Name] = assertion
	}
	rowCount := json.Number(strconv.Itoa(configuredRows))
	requiredAssertions := map[string]any{
		"real_backend_identity": true,
		"inserted":              rowCount,
		"exact_reads":           rowCount,
		"updated":               rowCount,
		"updated_exact_reads":   rowCount,
		"missing_vs_empty":      true,
		"committed_rows":        json.Number("1"),
		"committed_events":      json.Number("1"),
		"rollback_rows":         json.Number("0"),
		"rollback_events":       json.Number("0"),
		"snapshot_value":        "committed",
		"snapshot_payload":      "committed-event",
		"final_state_present":   true,
		"cleanup_verified":      true,
	}
	for name, expected := range requiredAssertions {
		assertion, ok := assertions[name]
		if !ok || !reflect.DeepEqual(assertion.Expected, expected) || !reflect.DeepEqual(assertion.Actual, expected) {
			return fmt.Errorf("requires passing assertion %s with expected and actual %v", name, expected)
		}
	}
	return nil
}

func (operation benchmarkSmokeOperation) validate() error {
	if !uint64PointerPositive(operation.Attempted) || !uint64PointerPositive(operation.Succeeded) ||
		!uint64PointerZero(operation.Failed) || !uint64PointerZero(operation.ExpectedFailures) {
		return fmt.Errorf("requires explicit positive attempted/succeeded and zero failed/expected_failures counts")
	}
	if *operation.Attempted != *operation.Succeeded {
		return fmt.Errorf("attempted and succeeded counts differ")
	}
	if operation.Timeouts != nil && *operation.Timeouts != 0 {
		return fmt.Errorf("contains timeouts")
	}
	if benchmarkSmokeContextFailed(operation.TimeoutStatus) || benchmarkSmokeContextFailed(operation.DurationStatus) {
		return fmt.Errorf("contains non-pass timing status")
	}
	if operation.TotalDurationNS != nil && *operation.TotalDurationNS < 0 {
		return fmt.Errorf("contains negative duration")
	}
	return nil
}

func (report benchmarkSmokeReport) validateCrossBackend(legs map[string]benchmarkSmokeLeg) error {
	cross := report.CrossBackend
	if !boolPointerValue(cross.IdenticalAssertions, true) || !boolPointerValue(cross.IdenticalOperationCounts, true) ||
		!boolPointerValue(cross.IdenticalFinalState, true) || !boolPointerValue(cross.Passed, true) {
		return fmt.Errorf("passed benchmark_smoke requires explicit passing cross-backend comparisons")
	}
	sqlite := legs["sqlite"]
	postgres := legs["postgres"]
	if !reflect.DeepEqual(sqlite.Assertions, postgres.Assertions) || sqlite.FinalStateSHA256 != postgres.FinalStateSHA256 {
		return fmt.Errorf("passed benchmark_smoke cross-backend declaration contradicts leg assertions or final state")
	}
	for name, left := range sqlite.Operations {
		right, ok := postgres.Operations[name]
		if !ok || !benchmarkSmokeOperationCountsEqual(left, right) {
			return fmt.Errorf("passed benchmark_smoke cross-backend operation counts differ for %s", name)
		}
	}
	if len(sqlite.Operations) != len(postgres.Operations) {
		return fmt.Errorf("passed benchmark_smoke cross-backend operation sets differ")
	}
	return nil
}

func benchmarkSmokeOperationCountsEqual(left, right benchmarkSmokeOperation) bool {
	return uint64PointersEqual(left.Attempted, right.Attempted) &&
		uint64PointersEqual(left.Succeeded, right.Succeeded) &&
		uint64PointersEqual(left.Failed, right.Failed) &&
		uint64PointersEqual(left.ExpectedFailures, right.ExpectedFailures) &&
		uint64PointersEqual(left.Timeouts, right.Timeouts)
}

func (report benchmarkSmokeReport) validateArtifacts(legs map[string]benchmarkSmokeLeg) error {
	if len(report.Artifacts) < 5 {
		return fmt.Errorf("passed benchmark_smoke requires fixture, raw sample, and raw result artifacts for both backends")
	}
	byPath := make(map[string]benchmarkSmokeArtifact, len(report.Artifacts))
	for index, artifact := range report.Artifacts {
		if err := artifact.validate(); err != nil {
			return fmt.Errorf("passed benchmark_smoke artifacts[%d]: %w", index, err)
		}
		if _, duplicate := byPath[artifact.Path]; duplicate {
			return fmt.Errorf("passed benchmark_smoke has duplicate artifact path %q", artifact.Path)
		}
		byPath[artifact.Path] = artifact
	}
	fixture, ok := byPath["artifacts/fixture.json"]
	if !ok || fixture.Role != "json-evidence" || fixture.Backend != "" || fixture.SHA256 != report.Fixture.DefinitionSHA256 {
		return fmt.Errorf("passed benchmark_smoke requires a matching hashed artifacts/fixture.json descriptor")
	}
	for backend, leg := range legs {
		sample := *leg.Artifact
		if err := sample.validate(); err != nil {
			return fmt.Errorf("passed benchmark_smoke %s sample artifact: %w", backend, err)
		}
		if sample.Path != "artifacts/"+backend+"-samples.ndjson" || sample.Role != "raw-ndjson" || sample.Backend != backend {
			return fmt.Errorf("passed benchmark_smoke %s has wrong raw sample artifact identity", backend)
		}
		if declared, ok := byPath[sample.Path]; !ok || !reflect.DeepEqual(declared, sample) {
			return fmt.Errorf("passed benchmark_smoke %s leg artifact does not match top-level artifacts", backend)
		}
		resultPath := "artifacts/" + backend + "-result.json"
		result, ok := byPath[resultPath]
		if !ok || result.Role != "json-evidence" || (result.Backend != "" && result.Backend != backend) {
			return fmt.Errorf("passed benchmark_smoke requires a hashed raw result artifact for %s", backend)
		}
	}
	return nil
}

func (artifact benchmarkSmokeArtifact) validate() error {
	if !validRetainedEvidencePath(artifact.Path) || artifact.Bytes <= 0 || artifact.Bytes > maxRetainedEvidenceBytes ||
		!validBenchmarkSmokeSHA256(artifact.SHA256) || strings.TrimSpace(artifact.Role) == "" {
		return fmt.Errorf("requires a safe relative path, positive bounded byte count, lowercase SHA-256, and role")
	}
	return nil
}

func (report benchmarkSmokeReport) validateRequirementEvidence(requirements []string, legs map[string]benchmarkSmokeLeg) error {
	for _, requirement := range requirements {
		supported := false
		switch requirement {
		case "ARC-003":
			// Limited shared-mechanics parity evidence only; this is not full
			// database-parity acceptance.
			supported = boolPointerValue(report.CrossBackend.Passed, true) && len(legs) == 2
		case "DFF-005":
			// Atomic commit/rollback mechanics only. Optimistic receipt and
			// concurrent-edit acceptance remain outside this smoke suite.
			supported = report.allLegsHaveOperations(legs, "transaction_commit", "forced_rollback", "atomic_snapshot_read") &&
				report.allLegsHaveAssertions(legs, "committed_rows", "rollback_rows", "snapshot_value")
		case "RT-003":
			// Durable row/event commit and rollback mechanics only; wakeup,
			// relay, reconnect, and compaction acceptance are not claimed.
			supported = report.allLegsHaveOperations(legs, "transaction_commit", "forced_rollback", "atomic_snapshot_read") &&
				report.allLegsHaveAssertions(legs, "committed_events", "rollback_events", "snapshot_payload")
		case "PERF-005":
			// Raw fixture/sample/result integrity and explicit wall-time
			// semantics only; no performance target acceptance is claimed.
			supported = report.WallTimeSemantics == benchmarkSmokeWallTimeSemantics &&
				report.allLegsHaveOperations(legs, "shared_fixture_total") && len(report.Artifacts) >= 5
		}
		if !supported {
			return fmt.Errorf("requirement %s is not supported by benchmark_smoke suite evidence", requirement)
		}
	}
	return nil
}

func (report benchmarkSmokeReport) allLegsHaveOperations(legs map[string]benchmarkSmokeLeg, names ...string) bool {
	for _, leg := range legs {
		for _, name := range names {
			if _, ok := leg.Operations[name]; !ok {
				return false
			}
		}
	}
	return true
}

func (report benchmarkSmokeReport) allLegsHaveAssertions(legs map[string]benchmarkSmokeLeg, names ...string) bool {
	for _, leg := range legs {
		present := make(map[string]bool, len(leg.Assertions))
		for _, assertion := range leg.Assertions {
			present[assertion.Name] = true
		}
		for _, name := range names {
			if !present[name] {
				return false
			}
		}
	}
	return true
}

// ValidateExternalEvidence verifies retained files for passed suites whose
// policy requires evidence beyond the envelope. It currently applies only to
// real benchmark/benchmark_smoke passes. Other suites and every non-pass
// outcome retain their existing validation scope.
func (envelope Envelope) ValidateExternalEvidence(evidenceDirectory string) error {
	if !isPassedRealBenchmarkSmoke(envelope) {
		return nil
	}
	if err := envelope.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(evidenceDirectory) == "" {
		return fmt.Errorf("passed benchmark_smoke requires --evidence-dir with the retained native report and raw artifacts; self-attested metadata is insufficient")
	}
	return envelope.verifyBenchmarkSmokeRetainedEvidence(evidenceDirectory)
}

func (envelope Envelope) verifyBenchmarkSmokeRetainedEvidence(evidenceDirectory string) error {
	root, err := filepath.Abs(evidenceDirectory)
	if err != nil {
		return fmt.Errorf("resolve benchmark_smoke evidence directory: %w", err)
	}
	rootInformation, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect benchmark_smoke evidence directory: %w", err)
	}
	if rootInformation.Mode()&os.ModeSymlink != 0 || !rootInformation.IsDir() {
		return fmt.Errorf("benchmark_smoke evidence directory must be a real directory, not a symlink")
	}
	var report benchmarkSmokeReport
	if err := decodeBenchmarkSmokeJSON(envelope.Result, &report); err != nil {
		return err
	}
	legs, err := report.validatedLegs()
	if err != nil {
		return err
	}

	nativeData, nativeInformation, err := readRetainedEvidenceFile(root, "native-report.json", nil)
	if err != nil {
		return fmt.Errorf("read retained benchmark_smoke native report: %w", err)
	}
	equal, err := benchmarkSmokeJSONEqual(envelope.Result, nativeData)
	if err != nil || !equal {
		return fmt.Errorf("retained native-report.json does not exactly match the passed envelope result")
	}
	if nativeInformation.ModTime().Before(envelope.FinishedAt) {
		return fmt.Errorf("retained native report timestamp %s is stale relative to finishedAt %s", nativeInformation.ModTime().UTC().Format(time.RFC3339Nano), envelope.FinishedAt.UTC().Format(time.RFC3339Nano))
	}

	samplePaths := make(map[string]string, len(legs))
	for backend, leg := range legs {
		samplePaths[leg.Artifact.Path] = backend
	}
	for _, artifact := range report.Artifacts {
		data, information, err := readRetainedEvidenceFile(root, artifact.Path, &artifact)
		if err != nil {
			return fmt.Errorf("verify benchmark_smoke artifact %q: %w", artifact.Path, err)
		}
		modified := information.ModTime()
		if modified.Before(envelope.StartedAt) || modified.After(envelope.FinishedAt) {
			return fmt.Errorf("benchmark_smoke artifact %q timestamp %s is outside envelope interval %s/%s", artifact.Path, modified.UTC().Format(time.RFC3339Nano), envelope.StartedAt.UTC().Format(time.RFC3339Nano), envelope.FinishedAt.UTC().Format(time.RFC3339Nano))
		}
		switch {
		case artifact.Path == "artifacts/fixture.json":
			if err := verifyBenchmarkSmokeFixture(data, report.Fixture); err != nil {
				return fmt.Errorf("verify benchmark_smoke fixture artifact: %w", err)
			}
		case samplePaths[artifact.Path] != "":
			backend := samplePaths[artifact.Path]
			if err := verifyBenchmarkSmokeSample(data, legs[backend], report.Fixture.ConfiguredRows); err != nil {
				return fmt.Errorf("verify benchmark_smoke %s raw sample: %w", backend, err)
			}
		case artifact.Path == "artifacts/sqlite-result.json":
			if err := verifyBenchmarkSmokeResult(data, legs["sqlite"], report.Fixture.ConfiguredRows); err != nil {
				return fmt.Errorf("verify benchmark_smoke sqlite raw result: %w", err)
			}
		case artifact.Path == "artifacts/postgres-result.json":
			if err := verifyBenchmarkSmokeResult(data, legs["postgres"], report.Fixture.ConfiguredRows); err != nil {
				return fmt.Errorf("verify benchmark_smoke postgres raw result: %w", err)
			}
		}
	}
	return nil
}

func verifyBenchmarkSmokeFixture(data []byte, evidence benchmarkSmokeFixtureEvidence) error {
	var fixture benchmarkSmokeFixtureDefinition
	if err := decodeBenchmarkSmokeJSON(data, &fixture); err != nil {
		return err
	}
	if fixture.SchemaVersion != evidence.SchemaVersion || fixture.Seed != evidence.Seed ||
		fixture.Migration.Version != evidence.MigrationVersion || fixture.Migration.Name != evidence.MigrationName ||
		!reflect.DeepEqual(fixture.Migration.Statements, evidence.Statements) {
		return fmt.Errorf("raw fixture identity does not match the native report")
	}
	if len(fixture.Values) != evidence.ConfiguredRows {
		return fmt.Errorf("raw fixture contains %d values, want %d", len(fixture.Values), evidence.ConfiguredRows)
	}
	nulls, empty := 0, 0
	identifiers := make(map[string]struct{}, len(fixture.Values))
	for index, value := range fixture.Values {
		if value.ID == "" || value.Revision <= 0 {
			return fmt.Errorf("raw fixture value %d has invalid identity or revision", index)
		}
		if _, duplicate := identifiers[value.ID]; duplicate {
			return fmt.Errorf("raw fixture contains duplicate ID %q", value.ID)
		}
		identifiers[value.ID] = struct{}{}
		if value.Value == nil {
			nulls++
		} else if *value.Value == "" {
			empty++
		}
	}
	if nulls != evidence.ConfiguredNullValues || empty != evidence.ConfiguredEmptyValues ||
		len(fixture.Values)-nulls-empty != evidence.ConfiguredNonEmptyValues {
		return fmt.Errorf("raw fixture null/empty/non-empty counts do not match the native report")
	}
	return nil
}

func verifyBenchmarkSmokeResult(data []byte, leg benchmarkSmokeLeg, configuredRows int) error {
	var result benchmarkSmokeFixtureResult
	if err := decodeBenchmarkSmokeJSON(data, &result); err != nil {
		return err
	}
	if result.Backend != leg.Backend || result.Version != leg.Version || !boolPointerValue(result.IdentityVerified, true) {
		return fmt.Errorf("raw result backend identity does not match the verified %s leg", leg.Backend)
	}
	for name, count := range map[string]*int{
		"inserted": result.Inserted, "exact_reads": result.ExactReads, "updated": result.Updated, "updated_exact_reads": result.UpdatedExactReads,
	} {
		if count == nil || *count != configuredRows {
			return fmt.Errorf("raw result %s does not match configured fixture rows", name)
		}
	}
	if !boolPointerValue(result.MissingVsEmptyVerified, true) || !intPointerEqual(result.CommittedRows, 1) ||
		!intPointerEqual(result.CommittedEvents, 1) || !intPointerEqual(result.RollbackRows, 0) ||
		!intPointerEqual(result.RollbackEvents, 0) || result.SnapshotValue != "committed" ||
		result.SnapshotPayload != "committed-event" || !boolPointerValue(result.CleanupVerified, true) {
		return fmt.Errorf("raw result does not contain passing transaction, rollback, snapshot, and cleanup evidence")
	}
	if result.FinalStateSHA256 != leg.FinalStateSHA256 {
		return fmt.Errorf("raw result final state does not match the native leg")
	}
	return nil
}

func verifyBenchmarkSmokeSample(data []byte, leg benchmarkSmokeLeg, configuredRows int) error {
	lines := bytes.Split(data, []byte{'\n'})
	if len(lines) == 0 || len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(lines) != 1 || len(bytes.TrimSpace(lines[0])) == 0 {
		return fmt.Errorf("requires exactly one nonempty NDJSON sample")
	}
	var sample benchmarkSmokeSample
	if err := decodeBenchmarkSmokeJSON(lines[0], &sample); err != nil {
		return err
	}
	if sample.SchemaVersion != benchmarkSmokeSampleSchema || sample.Backend != leg.Backend ||
		sample.Operation != "shared_fixture_total" || !uint64PointerEqualValue(sample.Sequence, 1) ||
		sample.ConfiguredRows == nil || *sample.ConfiguredRows != configuredRows {
		return fmt.Errorf("raw sample has wrong schema, backend, operation, sequence, or fixture identity")
	}
	total := leg.Operations["shared_fixture_total"]
	if !boolPointerValue(sample.OK, true) || !uint64PointersEqual(sample.Attempted, total.Attempted) ||
		!uint64PointersEqual(sample.Succeeded, total.Succeeded) || !uint64PointersEqual(sample.Failed, total.Failed) ||
		!uint64PointersEqual(sample.ExpectedFailures, total.ExpectedFailures) || sample.Error != "" {
		return fmt.Errorf("raw sample execution counts or status contradict the native leg")
	}
	if sample.Timeouts != nil && *sample.Timeouts != 0 {
		return fmt.Errorf("raw sample contains timeouts")
	}
	if benchmarkSmokeContextFailed(sample.ContextStatus) || benchmarkSmokeContextFailed(sample.TimeoutStatus) {
		return fmt.Errorf("raw sample contains non-pass context status")
	}
	if sample.DurationNS == nil || *sample.DurationNS <= 0 || total.TotalDurationNS == nil ||
		*sample.DurationNS != *total.TotalDurationNS || sample.DurationUnit != benchmarkSmokeWallTimeUnit ||
		sample.DurationSemantics != benchmarkSmokeWallTimeSemantics {
		return fmt.Errorf("raw sample duration does not match the declared whole-fixture wall-time evidence")
	}
	return nil
}

func readRetainedEvidenceFile(root, name string, expected *benchmarkSmokeArtifact) ([]byte, os.FileInfo, error) {
	path, err := retainedEvidenceFilePath(root, name)
	if err != nil {
		return nil, nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	information, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !information.Mode().IsRegular() || information.Size() <= 0 || information.Size() > maxRetainedEvidenceBytes {
		_ = file.Close()
		return nil, nil, fmt.Errorf("evidence file must be a nonempty regular file no larger than %d bytes", maxRetainedEvidenceBytes)
	}
	if expected != nil && information.Size() != expected.Bytes {
		_ = file.Close()
		return nil, nil, fmt.Errorf("byte count %d does not match declared %d", information.Size(), expected.Bytes)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, information.Size()+1))
	closeErr := file.Close()
	if readErr != nil {
		return nil, nil, readErr
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	if int64(len(data)) != information.Size() {
		return nil, nil, fmt.Errorf("file changed while being read")
	}
	if expected != nil {
		digest := sha256.Sum256(data)
		actual := hex.EncodeToString(digest[:])
		if actual != expected.SHA256 {
			return nil, nil, fmt.Errorf("SHA-256 %s does not match declared %s", actual, expected.SHA256)
		}
	}
	return data, information, nil
}

func retainedEvidenceFilePath(root, name string) (string, error) {
	if !validRetainedEvidencePath(name) {
		return "", fmt.Errorf("unsafe evidence path %q", name)
	}
	current := root
	parts := strings.Split(name, "/")
	for index, part := range parts {
		current = filepath.Join(current, part)
		information, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if information.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("evidence path %q contains a symlink", name)
		}
		if index == len(parts)-1 {
			if !information.Mode().IsRegular() {
				return "", fmt.Errorf("evidence path %q is not a regular file", name)
			}
		} else if !information.IsDir() {
			return "", fmt.Errorf("evidence path %q has a non-directory parent", name)
		}
	}
	return current, nil
}

func validRetainedEvidencePath(name string) bool {
	return name != "" && name != "." && !strings.Contains(name, "\\") && !strings.ContainsRune(name, '\x00') &&
		!pathpkg.IsAbs(name) && pathpkg.Clean(name) == name && name != ".." && !strings.HasPrefix(name, "../")
}

func validBenchmarkSmokeSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == value
}

func decodeBenchmarkSmokeJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return fmt.Errorf("trailing JSON data: %w", err)
	}
	return nil
}

func benchmarkSmokeJSONEqual(left, right []byte) (bool, error) {
	var leftValue, rightValue any
	if err := decodeBenchmarkSmokeJSON(left, &leftValue); err != nil {
		return false, err
	}
	if err := decodeBenchmarkSmokeJSON(right, &rightValue); err != nil {
		return false, err
	}
	return reflect.DeepEqual(leftValue, rightValue), nil
}

func validateBenchmarkSmokeContext(status, location string) error {
	if benchmarkSmokeContextFailed(status) {
		return fmt.Errorf("%s contains non-pass status %q", location, status)
	}
	return nil
}

func benchmarkSmokeContextFailed(status string) bool {
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(status)))
	for _, fragment := range []string{"fail", "error", "timeout", "timed_out", "cancel", "deadline", "invalid"} {
		if strings.Contains(normalized, fragment) {
			return true
		}
	}
	return false
}

func boolPointerValue(value *bool, want bool) bool {
	return value != nil && *value == want
}

func uint64PointerPositive(value *uint64) bool {
	return value != nil && *value > 0
}

func uint64PointerZero(value *uint64) bool {
	return value != nil && *value == 0
}

func uint64PointersEqual(left, right *uint64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func uint64PointerEqualValue(value *uint64, want uint64) bool {
	return value != nil && *value == want
}

func intPointerEqual(value *int, want int) bool {
	return value != nil && *value == want
}
