package backendsmoke

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"
)

const (
	ReportSchemaVersion  = "i18n.storage-backendsmoke.v1"
	SampleSchemaVersion  = "i18n.storage-backendsmoke-sample.v1"
	FixtureSchemaVersion = "i18n.storage-backendsmoke-fixture.v1"
	WallTimeOperation    = "storage_fixture_wall_time_including_cleanup"
	WallTimeSemantics    = "storage_fixture_wall_time_including_cleanup_not_request_latency"
)

// Sample is one whole-fixture wall-time observation, not request latency.
// Nil duration/timeout measurements mean unmeasured, never numeric zero.
type Sample struct {
	SchemaVersion     string  `json:"schemaVersion"`
	Backend           string  `json:"backend"`
	Operation         string  `json:"operation"`
	Sequence          uint64  `json:"sequence"`
	ConfiguredRows    int     `json:"configured_rows"`
	Attempted         uint64  `json:"attempted"`
	Succeeded         uint64  `json:"succeeded"`
	Failed            uint64  `json:"failed"`
	ExpectedFailures  uint64  `json:"expected_failures"`
	OK                bool    `json:"ok"`
	ContextStatus     string  `json:"context_status"`
	Timeouts          *uint64 `json:"timeouts,omitempty"`
	TimeoutStatus     string  `json:"timeout_status"`
	DurationNS        *int64  `json:"duration_ns,omitempty"`
	DurationUnit      string  `json:"duration_unit,omitempty"`
	DurationSemantics string  `json:"duration_semantics"`
	Error             string  `json:"error,omitempty"`
}

type OperationCount struct {
	Attempted        uint64  `json:"attempted"`
	Succeeded        uint64  `json:"succeeded"`
	Failed           uint64  `json:"failed"`
	ExpectedFailures uint64  `json:"expected_failures"`
	Timeouts         *uint64 `json:"timeouts,omitempty"`
	TimeoutStatus    string  `json:"timeout_status"`
	DurationNS       *int64  `json:"duration_ns,omitempty"`
	DurationStatus   string  `json:"duration_status"`
}

type Assertion struct {
	Name     string `json:"name"`
	Expected any    `json:"expected"`
	Actual   any    `json:"actual"`
	Passed   bool   `json:"passed"`
}

type Artifact struct {
	Path         string `json:"path"`
	ResolvedPath string `json:"resolved_path"`
	Bytes        int64  `json:"bytes"`
	SHA256       string `json:"sha256"`
	Role         string `json:"role"`
	Backend      string `json:"backend,omitempty"`
}

type LegEvidence struct {
	Backend          string                    `json:"backend"`
	Status           string                    `json:"status"`
	ContextStatus    string                    `json:"context_status"`
	RealBackend      bool                      `json:"real_backend"`
	Synthetic        bool                      `json:"synthetic"`
	IdentityVerified bool                      `json:"identity_verified"`
	Version          string                    `json:"version,omitempty"`
	Adapter          string                    `json:"adapter"`
	Isolation        string                    `json:"isolation"`
	Operations       map[string]OperationCount `json:"operations"`
	Assertions       []Assertion               `json:"assertions"`
	FinalStateSHA256 string                    `json:"final_state_sha256,omitempty"`
	Artifact         *Artifact                 `json:"artifact,omitempty"`
	ErrorCode        string                    `json:"error_code,omitempty"`
	Error            string                    `json:"error,omitempty"`
}

type CrossBackend struct {
	IdenticalAssertions      bool `json:"identical_assertions"`
	IdenticalOperationCounts bool `json:"identical_operation_counts"`
	IdenticalFinalState      bool `json:"identical_final_state"`
	Passed                   bool `json:"passed"`
}

type FixtureEvidence struct {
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

type Report struct {
	SchemaVersion              string          `json:"schema_version"`
	Profile                    string          `json:"profile"`
	Suite                      string          `json:"suite"`
	Status                     string          `json:"status"`
	ContextStatus              string          `json:"context_status"`
	ErrorCode                  string          `json:"error_code,omitempty"`
	Error                      string          `json:"error,omitempty"`
	AcceptanceScope            string          `json:"acceptance_scope"`
	AcceptanceStatus           string          `json:"acceptance_status"`
	RequirementAcceptance      string          `json:"requirement_acceptance"`
	PostgreSQLDSNSource        string          `json:"postgresql_dsn_source,omitempty"`
	RealBackend                bool            `json:"real_backend"`
	Synthetic                  bool            `json:"synthetic"`
	ReferenceEvidence          bool            `json:"reference_evidence"`
	PerformanceAcceptance      string          `json:"performance_acceptance"`
	PerformanceTargetsMeasured bool            `json:"performance_targets_measured"`
	WallTimeUnit               string          `json:"wall_time_unit"`
	WallTimeSemantics          string          `json:"wall_time_semantics"`
	StartedAt                  time.Time       `json:"started_at"`
	FinishedAt                 time.Time       `json:"finished_at"`
	Fixture                    FixtureEvidence `json:"fixture"`
	Warnings                   []Warning       `json:"warnings"`
	Backends                   []LegEvidence   `json:"backends"`
	CrossBackend               CrossBackend    `json:"cross_backend"`
	Artifacts                  []Artifact      `json:"artifacts"`
}

func NewReport(started time.Time, warnings []Warning) Report {
	return Report{
		SchemaVersion: ReportSchemaVersion, Profile: Profile, Suite: Suite,
		Status: "failed", ContextStatus: "active", AcceptanceScope: AcceptanceScope, AcceptanceStatus: "mechanics_not_passed",
		RequirementAcceptance: "not_claimed", RealBackend: false, Synthetic: false, ReferenceEvidence: false,
		PerformanceAcceptance: "not_claimed", PerformanceTargetsMeasured: false,
		WallTimeUnit: "nanoseconds", WallTimeSemantics: WallTimeSemantics, StartedAt: started.UTC(),
		Warnings: append([]Warning{}, warnings...), Backends: []LegEvidence{}, Artifacts: []Artifact{},
	}
}

func NewFixtureEvidence(fixture FixtureDefinition, definitionSHA256 string) FixtureEvidence {
	evidence := FixtureEvidence{
		SchemaVersion: fixture.SchemaVersion, Seed: fixture.Seed,
		MigrationVersion: fixture.Migration.Version, MigrationName: fixture.Migration.Name,
		Statements: append([]string(nil), fixture.Migration.Statements...), ConfiguredRows: len(fixture.Values),
		ConfiguredNonEmptyValues: len(fixture.Values), DefinitionSHA256: definitionSHA256,
	}
	for _, value := range fixture.Values {
		if value.Value == nil {
			evidence.ConfiguredNullValues++
			evidence.ConfiguredNonEmptyValues--
		} else if *value.Value == "" {
			evidence.ConfiguredEmptyValues++
			evidence.ConfiguredNonEmptyValues--
		}
	}
	return evidence
}

func CompareLegs(left, right LegEvidence) CrossBackend {
	comparison := CrossBackend{
		IdenticalAssertions:      reflect.DeepEqual(left.Assertions, right.Assertions),
		IdenticalOperationCounts: reflect.DeepEqual(comparableCounts(left.Operations), comparableCounts(right.Operations)),
		IdenticalFinalState:      left.FinalStateSHA256 != "" && left.FinalStateSHA256 == right.FinalStateSHA256,
	}
	comparison.Passed = comparison.IdenticalAssertions && comparison.IdenticalOperationCounts && comparison.IdenticalFinalState
	return comparison
}

func comparableCounts(input map[string]OperationCount) map[string]OperationCount {
	output := make(map[string]OperationCount, len(input))
	for name, count := range input {
		count.DurationNS = nil
		count.DurationStatus = ""
		output[name] = count
	}
	return output
}

func HashArtifact(root, relative, role, backend string) (Artifact, error) {
	path := filepath.Join(root, relative)
	info, err := os.Stat(path)
	if err != nil {
		return Artifact{}, err
	}
	if !info.Mode().IsRegular() {
		return Artifact{}, fmt.Errorf("artifact %s is not a regular file", relative)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Artifact{}, err
	}
	if info.Size() != int64(len(data)) {
		return Artifact{}, fmt.Errorf("artifact %s changed while being hashed", relative)
	}
	digest := sha256.Sum256(data)
	resolved, err := filepath.Abs(path)
	if err != nil {
		return Artifact{}, err
	}
	return Artifact{Path: filepath.ToSlash(relative), ResolvedPath: resolved, Bytes: info.Size(), SHA256: hex.EncodeToString(digest[:]), Role: role, Backend: backend}, nil
}

func WriteJSON(root, relative string, value any) (Artifact, error) {
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Artifact{}, err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return Artifact{}, err
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return Artifact{}, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return Artifact{}, err
	}
	return HashArtifact(root, relative, "json-evidence", "")
}
