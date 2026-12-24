package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

// referenceLargeArtifact writes one raw artifact file and returns its evidence.
func referenceLargeArtifact(t *testing.T, directory, name string, contents []byte) fileEvidence {
	t.Helper()
	path := filepath.Join(directory, name)
	writeTestFile(t, path, contents)
	digest := sha256.Sum256(contents)
	return fileEvidence{Path: path, Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])}
}

// referenceLargeMemoryEvaluation builds one passing PERF-004 phase evaluation
// in the exact JSON shape the benchmark/reference leg report publishes.
func referenceLargeMemoryEvaluation(phase string) map[string]any {
	evaluation := map[string]any{
		"status": "pass", "eligible": true, "passed": true, "provenance": "actual",
		"expected_samples": 120, "received_samples": 120, "missing_samples": 0,
		"unexpected_samples": 0, "missing_values": 0, "invalid_samples": 0,
		"actual_samples": 120, "synthetic_samples": 0,
	}
	if phase == "load" {
		evaluation["p95_bytes"] = 1073741824
		evaluation["p95_rank"] = 114
		evaluation["max_bytes"] = 1288490188
		evaluation["sorted_samples"] = []any{1000000, 1073741824}
	} else {
		evaluation["mean_bytes"] = 536870912.0
		evaluation["sum_bytes"] = "8053063680"
		evaluation["sorted_samples"] = []any{536870912, 536870912}
	}
	return evaluation
}

// referenceLargeLeg builds one passing leg report in the exact JSON shape of
// benchmark/reference LegReport for the given backend.
func referenceLargeLeg(t *testing.T, directory, backend string, targets map[string]any) map[string]any {
	t.Helper()
	rawRuns := referenceLargeArtifact(t, directory, backend+"-raw-runs.ndjson",
		[]byte("{\"record_type\":\"large_operation\",\"run\":1}\n{\"record_type\":\"large_operation\",\"run\":2}\n"))
	memoryLoad := referenceLargeArtifact(t, directory, backend+"-memory-load.json", []byte("{\"phase\":\"load\"}\n"))
	memoryIdle := referenceLargeArtifact(t, directory, backend+"-memory-idle.json", []byte("{\"phase\":\"idle\"}\n"))
	artifactRef := func(evidence fileEvidence) map[string]any {
		return map[string]any{"path": evidence.Path, "bytes": evidence.Bytes, "sha256": evidence.SHA256}
	}
	return map[string]any{
		"backend": backend, "status": "valid",
		"integration_status": "real-product-apply-flow-" + backend + " (P4-006/P4-007 service flows over production migrations)",
		"real_backend":       true, "synthetic": false,
		"acceptance_eligible": true, "reference_evidence": true,
		"performance_status": "measured", "acceptance_status": "passed",
		"identity": map[string]any{
			"backend": backend, "server_version": "SQLite 3.50.0 (modernc.org/sqlite pure-Go driver, production storage stack)",
			"node": "benchmark-container", "synthetic": false,
			"identity_note": "real dual-backend reference leg driven through the production P4-006/P4-007 apply flows (ADR-0059)",
			"dataset": map[string]any{
				"schema": "i18n.benchmark.dataset/v2", "profile_schema_version": 1,
				"profile_version": normativeProfileVersion, "profile_sha256": normativeProfileSHA256,
				"seed": normativeProfileSeed, "content_sha256": strings.Repeat("b", 64),
				"shape": "reference", "total_values": 20000000, "application_environments": 100,
				"logical_keys": 250000, "namespace_value_count": 4000, "environment_value_count": 200000,
			},
		},
		"hardware": map[string]any{
			"hostname": "sandbox", "os": "linux", "arch": "arm64", "cpu_cores": 12,
			"memory_total_bytes": 12705497088, "go_version": "go1.27.5",
			"note": "DFF-006 budgets are calibrated for equivalent 2-vCPU/4-GiB reference nodes; this sandbox hardware differs and is published per the coordinator honest-measurement ruling (ADR-0059).",
		},
		"shape": map[string]any{
			"name": "reference", "reference": true, "application": "app00",
			"source_environment": "staging", "target_environment": "qa",
			"locales": 20, "namespaces": 50, "keys_per_namespace": 200,
			"environments":           []any{"development", "staging", "qa", "production"},
			"values_per_environment": 200000, "loaded_source_values": 200000,
			"note": "one environment is one operation's scope (profile shape); the target starts empty and receives the full 200,000-value mirror/desired state",
		},
		"dataset": map[string]any{
			"cache_hit": true, "cache_path": filepath.Join(directory, "reference-dataset-fingerprint.json"),
			"content_fingerprint": strings.Repeat("c", 64), "profile_fingerprint_sha256": strings.Repeat("d", 64),
			"scan_duration_nanos": 0, "total_values": 20000000,
			"validation_complete": true, "validation_valid": true,
			"profile_scan_complete": true, "profile_valid": true,
			"generator_schema": "i18n.benchmark.dataset/v2", "seed": normativeProfileSeed,
		},
		"warmups": map[string]any{
			"completed": 3, "wall_nanos": []any{1000000, 1000000, 1000000},
			"initial_state_restored": []any{true, true, true},
			"note":                   "three disposable restore+preview+apply cycles before the measured runs (profile largeOperationDisposableWarmups=3); measurements discarded",
		},
		"result": map[string]any{
			"raw_samples": map[string]any{
				"records": 10, "sha256": rawRuns.SHA256, "format": "ndjson", "included": true,
			},
			"operations_completed": 10, "p95_nanos": 5000000000, "runs_completed": 10,
			"apply_wall_durations_nanos": []any{5000000000}, "sorted_apply_wall_nanos": []any{5000000000},
			"apply_wall_p95_nanos": 5000000000, "apply_wall_p95_rank": 10,
			"write_lock_durations_nanos": []any{1000000000}, "sorted_write_lock_nanos": []any{1000000000},
			"write_lock_p95_nanos": 1000000000, "write_lock_p95_rank": 10,
			"max_temporary_storage_bytes": 104857600, "temporary_storage_by_run_bytes": []any{104857600},
			"max_database_size_ratio": 1.1, "database_size_ratios": []any{1.1},
			"atomicity_verified_runs": 10, "valid_event_runs": 10, "post_compaction_content_verified_runs": 10,
			"p95_formula": "rank=ceil(0.95*N); duration=sorted[rank-1]",
			"targets":     targets,
			"memory": map[string]any{
				"application_boundary": "/host-cgroup/docker/" + strings.Repeat("e", 64),
				"database_boundary":    "/host-cgroup/docker/" + strings.Repeat("f", 64),
				"boundary_note":        "dedicated PostgreSQL server container cgroup (database) plus benchmark process container cgroup (application); disjoint cgroup v2 paths with actual provenance",
				"load":                 referenceLargeMemoryEvaluation("load"),
				"idle":                 referenceLargeMemoryEvaluation("idle"),
				"load_raw_artifact":    artifactRef(memoryLoad),
				"idle_raw_artifact":    artifactRef(memoryIdle),
			},
		},
		"raw_artifacts": []any{artifactRef(rawRuns), artifactRef(memoryLoad), artifactRef(memoryIdle)},
	}
}

// referenceLargePassingTargets returns the full set of passing target
// evaluations in the exact shape benchmark/reference publishes.
func referenceLargePassingTargets() map[string]any {
	target := func(actual any, want any, reason string) map[string]any {
		return map[string]any{"status": "pass", "actual": actual, "target": want, "reason": reason}
	}
	return map[string]any{
		"ten_runs":            target(10, 10, "ten measured runs completed with the tenth sorted duration as p95"),
		"apply_wall_p95":      target(5000000000, "<10s", "apply wall p95 5000000000 ns (5.000s) is below the 10s budget"),
		"write_lock_p95":      target(1000000000, "<5s", "write-lock p95 1000000000 ns (1.000s) is below the 5s budget"),
		"temporary_storage":   target(104857600, "<1GiB", "maximum per-operation temporary storage 104857600 bytes (100.0 MiB) is below 1 GiB"),
		"memory_load_p95":     target(1073741824, "<3GiB", "load memory p95 1073741824 bytes (1.00 GiB) over 120 one-second samples is below 3 GiB"),
		"memory_load_max":     target(1288490188, "<3.5GiB", "load memory maximum 1288490188 bytes (1.20 GiB) is below 3.5 GiB"),
		"memory_idle_mean":    target(536870912.0, "<1GiB", "idle memory mean 536870912.0 bytes (0.500 GiB) over 15 one-minute samples after the 30-minute cooldown is below 1 GiB"),
		"database_size_ratio": target(1.1, "<=1.25", "maximum post-compaction vs fresh desired-state database size ratio 1.1000 over 10 runs is within 1.25"),
		"atomicity":           target(10, 10, "all ten runs proved post-apply target equality by independent reads"),
		"durable_events":      target(10, 10, "all ten runs committed exactly one durable environment-replaced event read back from the outbox"),
	}
}

// referenceLargeRoot builds a complete passing root native report for one
// suite in the exact JSON shape of benchmark/reference RootReport.
func referenceLargeRoot(t *testing.T, directory, suite string, requirements []string) map[string]any {
	t.Helper()
	return map[string]any{
		"suite": suite, "kind": "benchmark", "mode": "reference", "status": "valid",
		"requirement_ids": requirements,
		"synthetic":       false, "acceptance_eligible": true, "reference_evidence": true,
		"performance_status": "measured", "acceptance_status": "passed",
		"hardware": map[string]any{
			"hostname": "sandbox", "os": "linux", "arch": "arm64", "cpu_cores": 12,
			"memory_total_bytes": 12705497088, "go_version": "go1.27.5",
			"note": "DFF-006 budgets are calibrated for equivalent 2-vCPU/4-GiB reference nodes; this sandbox hardware differs and is published per the coordinator honest-measurement ruling (ADR-0059).",
		},
		"profile": map[string]any{
			"path":   filepath.Join(directory, "benchmark-profile-v1.json"),
			"sha256": normativeProfileSHA256, "seed": normativeProfileSeed,
			"profile_version": normativeProfileVersion, "verified_against_pinned": true,
		},
		"dataset": map[string]any{
			"cache_hit": true, "cache_path": filepath.Join(directory, "reference-dataset-fingerprint.json"),
			"content_fingerprint": strings.Repeat("c", 64), "profile_fingerprint_sha256": strings.Repeat("d", 64),
			"scan_duration_nanos": 150000000000, "total_values": 20000000,
			"validation_complete": true, "validation_valid": true,
			"profile_scan_complete": true, "profile_valid": true,
			"generator_schema": "i18n.benchmark.dataset/v2", "seed": normativeProfileSeed,
		},
		"backends": []any{
			referenceLargeLeg(t, directory, "sqlite", referenceLargePassingTargets()),
			referenceLargeLeg(t, directory, "postgres", referenceLargePassingTargets()),
		},
		"limitations": []string{
			"DFF-006 budgets are calibrated for equivalent 2-vCPU/4-GiB reference nodes; this sandbox hardware differs and is published in hardware per the coordinator honest-measurement ruling (ADR-0059); any missed target is recorded as a blocker, never hidden or weakened",
		},
	}
}

func TestAdaptReferenceLargeOperationPassed(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeReferenceProfile(t, directory)
	root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
	nativePath := writeNative(t, root)
	cfg := testConfig(nativePath, "reference_copy")
	cfg.ProfileFile = profilePath

	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusPassed {
		data, _ := os.ReadFile(nativePath)
		t.Fatalf("status = %q, want passed; error=%v\nnative=%s", envelope.Status, envelope.Error, data)
	}
	if envelope.Error != nil {
		t.Fatalf("passed envelope carries an error: %v", envelope.Error)
	}
	if len(envelope.Backends) != 2 || envelope.Backends[0].Backend != "sqlite" || envelope.Backends[1].Backend != "postgres" {
		t.Fatalf("backends = %+v", envelope.Backends)
	}
	for _, backend := range envelope.Backends {
		if backend.Status != summary.StatusPassed {
			t.Errorf("backend %s status %q, want passed", backend.Backend, backend.Status)
		}
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeReferencePassed || !result.AcceptanceEligible || !result.ReferenceEvidence ||
		result.AcceptanceStatus != "passed" || result.PerformanceStatus != "measured" ||
		result.AcceptanceScope != "real-dual-backend-reference" {
		t.Fatalf("result = %+v", result)
	}
	requireAcceptanceCheck(t, result, "normative_profile", "pass")
	requireAcceptanceCheck(t, result, "reference_acceptance_metadata", "pass")
	requireAcceptanceCheck(t, result, "reference_sqlite_ten_runs", "pass")
	requireAcceptanceCheck(t, result, "reference_postgres_ten_runs", "pass")
	requireAcceptanceCheck(t, result, "reference_sqlite_targets", "pass")
	requireAcceptanceCheck(t, result, "reference_postgres_targets", "pass")
	// The passed envelope must satisfy the summary package's own validation,
	// including the recursive non-pass-string walk over the whole embedded
	// native report and both backend results.
	if err := envelope.Validate(); err != nil {
		t.Fatalf("passed envelope failed summary validation: %v", err)
	}
	if err := envelope.ValidateIdentity(summary.KindBenchmark, "reference_copy"); err != nil {
		t.Fatalf("passed envelope failed identity validation: %v", err)
	}
}

func TestAdaptReferenceLargeOperationHonestMiss(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeReferenceProfile(t, directory)
	root := referenceLargeRoot(t, directory, "reference_exact_replace", []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"})
	// The native report honestly declares unmet targets with blockers.
	root["acceptance_eligible"] = false
	root["acceptance_status"] = "blocked"
	root["blockers"] = []any{"apply_wall_p95: apply wall p95 12000000000 ns (12.000s) misses the 10s budget on this hardware"}
	legs := root["backends"].([]any)
	for _, value := range legs {
		leg := value.(map[string]any)
		leg["acceptance_eligible"] = false
		leg["acceptance_status"] = "blocked"
		leg["blockers"] = []any{"apply_wall_p95: apply wall p95 12000000000 ns (12.000s) misses the 10s budget on this hardware"}
		result := leg["result"].(map[string]any)
		targets := result["targets"].(map[string]any)
		targets["apply_wall_p95"] = map[string]any{
			"status": "fail", "actual": 12000000000, "target": "<10s",
			"reason": "apply wall p95 12000000000 ns (12.000s) misses the 10s budget on this hardware",
		}
	}
	cfg := testConfig(writeNative(t, root), "reference_exact_replace")
	cfg.ProfileFile = profilePath

	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusFailed {
		t.Fatalf("status = %q, want failed (honest miss must never pass)", envelope.Status)
	}
	if envelope.Error == nil || envelope.Error.Code != "reference_target_blocker_recorded" {
		t.Fatalf("error = %+v, want reference_target_blocker_recorded", envelope.Error)
	}
	if !strings.Contains(envelope.Error.Message, "misses the 10s budget") {
		t.Fatalf("blocker message not carried into the envelope: %q", envelope.Error.Message)
	}
	result := decodeAdapterResult(t, envelope)
	if result.AcceptanceEligible || result.ReferenceEvidence {
		t.Fatalf("honest miss was promoted: %+v", result)
	}
	requireAcceptanceCheck(t, result, "target_blockers", "fail")
	if len(envelope.Backends) != 0 {
		t.Fatalf("honest-miss backends were promoted: %+v", envelope.Backends)
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("failed envelope failed summary validation: %v", err)
	}
}

func TestAdaptReferenceLargeOperationSmokeIsNotAcceptance(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeReferenceProfile(t, directory)
	root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
	root["mode"] = "smoke"
	root["synthetic"] = true
	cfg := testConfig(writeNative(t, root), "reference_copy")
	cfg.ProfileFile = profilePath

	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusNotImplemented {
		t.Fatalf("status = %q, want not_implemented", envelope.Status)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeMechanicsCompleted || result.AcceptanceScope != "developer-smoke-only" || result.AcceptanceEligible {
		t.Fatalf("smoke report was promoted: %+v", result)
	}
}

func TestAdaptReferenceLargeOperationRejectsShortRunsAndFailedTargets(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeReferenceProfile(t, directory)

	t.Run("nine runs cannot pass", func(t *testing.T) {
		root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
		leg := root["backends"].([]any)[0].(map[string]any)
		leg["result"].(map[string]any)["runs_completed"] = 9
		cfg := testConfig(writeNative(t, root), "reference_copy")
		cfg.ProfileFile = profilePath
		envelope, err := Adapt(cfg)
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusFailed {
			t.Fatalf("status = %q, want failed for a 9-run leg", envelope.Status)
		}
	})

	t.Run("failed target with eligible root cannot pass", func(t *testing.T) {
		root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
		leg := root["backends"].([]any)[1].(map[string]any)
		targets := leg["result"].(map[string]any)["targets"].(map[string]any)
		targets["write_lock_p95"] = map[string]any{
			"status": "fail", "actual": 6000000000, "target": "<5s",
			"reason": "write-lock p95 6000000000 ns over 10 samples misses the 5s budget on this hardware",
		}
		cfg := testConfig(writeNative(t, root), "reference_copy")
		cfg.ProfileFile = profilePath
		envelope, err := Adapt(cfg)
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusFailed {
			t.Fatalf("status = %q, want failed for a failed target", envelope.Status)
		}
	})

	t.Run("ineligible memory cannot pass", func(t *testing.T) {
		root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
		leg := root["backends"].([]any)[0].(map[string]any)
		memory := leg["result"].(map[string]any)["memory"].(map[string]any)
		load := memory["load"].(map[string]any)
		load["eligible"] = false
		load["status"] = "not_eligible"
		load["passed"] = false
		cfg := testConfig(writeNative(t, root), "reference_copy")
		cfg.ProfileFile = profilePath
		envelope, err := Adapt(cfg)
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusFailed {
			t.Fatalf("status = %q, want failed for ineligible memory evidence", envelope.Status)
		}
	})
}

func TestAdaptReferenceLargeOperationWrongSuite(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeReferenceProfile(t, directory)
	root := referenceLargeRoot(t, directory, "reference_copy", []string{"DFF-006", "PERF-004", "PERF-005"})
	cfg := testConfig(writeNative(t, root), "reference_exact_replace")
	cfg.ProfileFile = profilePath
	envelope, err := Adapt(cfg)
	if err == nil {
		t.Fatalf("expected a wrong-suite adaptation error, got envelope status %q", envelope.Status)
	}
}
