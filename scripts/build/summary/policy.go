package summary

import (
	"fmt"
	"sort"
	"strings"
)

// ResultSchema identifies the authoritative result contract for a registered
// kind+suite pair. It is metadata for producers and schema-equivalence tests;
// validation is implemented by the corresponding Go validator.
type ResultSchema string

const (
	ResultSchemaConformanceEvents  ResultSchema = "i18n.conformance-events.v1"
	ResultSchemaBenchmarkSmoke     ResultSchema = "i18n.storage-backendsmoke.v1"
	ResultSchemaReferenceDataset   ResultSchema = "i18n.reference-dataset-result.v1"
	ResultSchemaReferenceBenchmark ResultSchema = "i18n.reference-benchmark-result.v1"
	ResultSchemaWorkflow           ResultSchema = "i18n.workflow-result.v1"
	ResultSchemaPhaseGate          ResultSchema = "i18n.phase-gate-aggregation.v1"
	ResultSchemaRestoreDrill       ResultSchema = "i18n.restore-drill-result.v1"
	ResultSchemaTraceability       ResultSchema = "i18n.traceability-result.v1"
)

// ConformanceCase binds an approved case name to the requirement tags that
// must appear in its raw go test event name.
type ConformanceCase struct {
	Name         string
	Requirements []string
}

// SuitePolicy is the authoritative passed-evidence scope for one kind+suite
// pair. Non-pass envelopes do not require registration so honest
// not_implemented and failed outcomes remain representable for new suites.
type SuitePolicy struct {
	Kind              Kind
	Suite             string
	Backends          []string
	ResultSchema      ResultSchema
	Cases             map[string][]string
	ConformanceCases  []ConformanceCase
	Requirements      []string
	RequirementsExact bool
	Reference         bool
	RequiredRuns      int
	ArtifactPaths     map[string]string
	ExternalEvidence  bool
}

type suitePolicyKey struct {
	kind  Kind
	suite string
}

var suitePolicyRegistry = buildSuitePolicyRegistry()

func buildSuitePolicyRegistry() map[suitePolicyKey]SuitePolicy {
	registry := make(map[suitePolicyKey]SuitePolicy)
	register := func(policy SuitePolicy) {
		key := suitePolicyKey{kind: policy.Kind, suite: policy.Suite}
		if !policy.Kind.valid() || policy.Kind == KindUnknown || strings.TrimSpace(policy.Suite) == "" || policy.ResultSchema == "" {
			panic(fmt.Sprintf("invalid suite policy identity %q/%q", policy.Kind, policy.Suite))
		}
		if _, duplicate := registry[key]; duplicate {
			panic(fmt.Sprintf("duplicate suite policy %q/%q", policy.Kind, policy.Suite))
		}
		seenBackends := make(map[string]bool, len(policy.Backends))
		for _, backend := range policy.Backends {
			if backend == "" || seenBackends[backend] {
				panic(fmt.Sprintf("invalid backend policy for %q/%q", policy.Kind, policy.Suite))
			}
			seenBackends[backend] = true
		}
		registry[key] = policy
	}
	dualDatabase := func(kind Kind, suite string, schema ResultSchema) SuitePolicy {
		return SuitePolicy{Kind: kind, Suite: suite, Backends: []string{"sqlite", "postgres"}, ResultSchema: schema}
	}

	conformance := dualDatabase(KindConformance, "harness_smoke", ResultSchemaConformanceEvents)
	conformance.ConformanceCases = []ConformanceCase{
		{Name: "migration_and_crud", Requirements: []string{"ARC-002", "ARC-003"}},
		{Name: "migration_hook_rollback", Requirements: []string{"ARC-003", "OPS-002"}},
		{Name: "transaction_rollback_and_failure_injection", Requirements: []string{"DFF-005", "RT-003"}},
		{Name: "isolated_targets", Requirements: []string{"ARC-003"}},
	}
	conformance.Cases = map[string][]string{
		"sqlite":   conformanceCaseNames(conformance.ConformanceCases),
		"postgres": conformanceCaseNames(conformance.ConformanceCases),
	}
	conformance.Requirements = []string{"ARC-002", "ARC-003", "DFF-005", "OPS-002", "RT-003"}
	conformance.RequirementsExact = true
	register(conformance)

	benchmarkSmoke := dualDatabase(KindBenchmark, BenchmarkSmokeSuite, ResultSchemaBenchmarkSmoke)
	benchmarkSmoke.ExternalEvidence = true
	register(benchmarkSmoke)

	dataset := dualDatabase(KindBenchmark, "dataset_validation", ResultSchemaReferenceDataset)
	dataset.Reference = true
	dataset.Requirements = []string{"PERF-001", "PERF-005"}
	dataset.RequirementsExact = true
	dataset.ArtifactPaths = referenceArtifactPaths("artifacts/%s-reference.ndjson")
	register(dataset)

	for _, entry := range []struct {
		suite        string
		requirements []string
		runs         int
	}{
		{suite: "reference_copy", requirements: []string{"DFF-006", "PERF-004", "PERF-005"}, runs: 10},
		{suite: "reference_exact_replace", requirements: []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"}, runs: 10},
		{suite: "large_translation_apply", requirements: []string{"TR-005", "PERF-004", "PERF-005"}, runs: 10},
		{suite: "cold_export_reference", requirements: []string{"API-003", "PERF-003", "PERF-005"}, runs: 10},
		{suite: "large_atomic_reference", requirements: []string{"DFF-006", "DFF-007", "TR-005", "PERF-004", "PERF-005"}, runs: 10},
		{suite: "sustained_reference", requirements: []string{"PERF-002", "PERF-004", "PERF-005", "SEC-004"}},
	} {
		policy := dualDatabase(KindBenchmark, entry.suite, ResultSchemaReferenceBenchmark)
		policy.Reference = true
		policy.Requirements = entry.requirements
		policy.RequirementsExact = true
		policy.RequiredRuns = entry.runs
		policy.ArtifactPaths = referenceArtifactPaths("artifacts/%s/raw-runs.ndjson")
		register(policy)
	}

	register(workflowPolicy(KindE2E, "spa_translation_slice", []string{"spa"}, map[string][]string{
		"spa": {"application_structure_navigation", "translation_table", "inline_edit", "accessible_conflict_display", "pagination_focus", "grid_unmount_focus"},
	}, []string{"API-008", "CLT-001", "CLT-003", "CLT-006"}))
	register(workflowPolicy(KindE2E, "spa_write_idempotency", []string{"spa"}, map[string][]string{
		"spa": {"replay_after_network_retry", "payload_mismatch_409", "expiry_410_no_reexecution", "replayed_recorded_failure", "csrf_stale_retry", "session_expiry_reauth", "overwrite_after_conflict"},
	}, []string{"API-008", "AUTH-001", "CLT-003", "CLT-006"}))
	register(workflowPolicy(KindE2E, "spa_diff_copy", []string{"spa"}, map[string][]string{
		"spa": {"diff_review_inspection", "copy_apply_snapshot_refresh", "exact_replace_apply", "stale_409_fresh_review"},
	}, []string{"API-008", "CLT-001", "CLT-003", "CLT-006", "DFF-004", "DFF-006", "DFF-007"}))
	register(workflowPolicy(KindE2E, "spa_diff_copy_idempotency", []string{"spa"}, map[string][]string{
		"spa": {"apply_replay_original_result", "payload_mismatch_409", "expired_key_410_recovery", "receipt_expiry_recovery", "double_submit_prevention"},
	}, []string{"API-008", "CLT-003", "CLT-006", "DFF-004"}))
	register(workflowPolicy(KindE2E, "cli_translation_slice", []string{"cli"}, map[string][]string{
		"cli": {"native_identity", "translation_commands", "write_idempotency", "expiry_410", "stable_json_ndjson", "structured_error_exit_mapping", "pagination_through_client"},
	}, []string{"API-008", "API-001", "CLT-002", "CLT-003", "CLT-004", "CLT-005", "DOM-009", "DOM-012"}))
	register(workflowPolicy(KindE2E, "cli_write_idempotency", []string{"cli"}, map[string][]string{
		"cli": {"replay_and_payload_mismatch", "expiry_410_no_reexecution", "concurrent_single_flight"},
	}, []string{"API-008", "CLT-004"}))
	register(workflowPolicy(KindE2E, "cli_diff_copy", []string{"cli"}, map[string][]string{
		"cli": {"diff_preview_and_paginated_review", "copy_preview_apply_snapshot_refresh", "exact_replace_preview_apply", "stale_409_fresh_preview_recovery"},
	}, []string{"API-008", "CLT-003", "CLT-004", "DFF-004", "DFF-006", "DFF-007"}))
	register(workflowPolicy(KindE2E, "cli_diff_copy_idempotency", []string{"cli"}, map[string][]string{
		"cli": {"apply_replay_original_result", "payload_mismatch_409", "expired_key_410", "receipt_expiry_409", "concurrent_same_key_single_flight", "apply_without_receipt_refused"},
	}, []string{"API-008", "CLT-004", "DFF-004"}))
	register(workflowPolicy(KindE2E, "bulk_workflows", []string{"cli", "spa"}, map[string][]string{
		"cli": {"cli_snapshot_export", "cli_canonical_upsert", "cli_pagination", "cli_machine_readable_results"},
		"spa": {"spa_snapshot_export", "spa_canonical_upsert", "spa_pagination", "spa_machine_readable_results"},
	}, []string{"API-008", "CLT-003", "CLT-004"}))
	register(workflowPolicy(KindE2E, "bulk_workflows_idempotency", []string{"cli", "spa"}, map[string][]string{
		"cli": {"cli_replay", "cli_payload_mismatch_409", "cli_expiry_410"},
		"spa": {"spa_replay", "spa_payload_mismatch_409", "spa_expiry_410"},
	}, []string{"API-008", "CLT-004"}))
	register(workflowPolicy(KindE2E, "environment_replace_convergence", []string{"cli", "spa"}, map[string][]string{
		"cli": {"sync_after_copy", "sync_after_exact_replace", "sync_after_disconnect_compaction"},
		"spa": {"websocket_environment_replaced", "authorized_snapshot_refresh"},
	}, []string{"CLT-003", "DFF-005", "DFF-006", "DFF-007", "RT-001", "RT-002", "RT-003"}))

	register(workflowPolicy(KindSecurity, "authorization_matrix", []string{"server"}, map[string][]string{
		"server": {"default_deny", "scope_inheritance", "instance_boundary", "application_boundary", "cache_invalidation"},
	}, []string{"AUTH-002", "AUTH-003", "AUTH-010", "API-008"}))
	register(workflowPolicy(KindSecurity, "delegation", []string{"server"}, map[string][]string{
		"server": {"separate_management_powers", "same_application_delegation", "delegation_audited", "cross_application_escalation_fails", "instance_escalation_fails", "last_owner_protected", "last_owner_concurrent_removal", "concurrent_replay", "payload_mismatch", "expiry", "authorization_precedes_replay", "recorded_failure_replay"},
	}, []string{"AUTH-005", "AUTH-006", "AUTH-010", "API-008", "OPS-004"}))
	register(workflowPolicy(KindSecurity, "local_sessions", []string{"server"}, map[string][]string{
		"server": {"https", "loopback_http", "non_loopback_http", "csrf", "cors"},
	}, []string{"AUTH-001", "SEC-001", "SEC-003"}))
	// cli_auth registers only the IMPLEMENTABLE through-client cases. The plan
	// text also names local_login, oidc_device, and token_refresh, but the P2-001
	// server routes for those flows are contract-only until the server task that
	// mounts them lands (ADR-0021); they are externally blocked, not CLI defects,
	// and are reconciled in ADR-0039 (P2-011 round-1 MAJOR-8). "logout" is
	// evidenced by the credential_revocation case (revocation takes effect).
	register(workflowPolicy(KindSecurity, "cli_auth", []string{"cli"}, map[string][]string{
		"cli": {"api_key", "credential_revocation", "protected_storage"},
	}, []string{"CLT-002", "CLT-004", "CLT-005"}))

	phase := dualDatabase(KindPhaseGate, "0", ResultSchemaPhaseGate)
	register(phase)
	register(SuitePolicy{Kind: KindRestoreDrill, Suite: "sqlite", Backends: []string{"sqlite"}, ResultSchema: ResultSchemaRestoreDrill, ArtifactPaths: map[string]string{"sqlite": "artifacts/sqlite/restore.json"}})
	register(SuitePolicy{Kind: KindRestoreDrill, Suite: "postgres", Backends: []string{"postgres"}, ResultSchema: ResultSchemaRestoreDrill, ArtifactPaths: map[string]string{"postgres": "artifacts/postgres/restore.json"}})
	register(SuitePolicy{Kind: KindTraceabilityCheck, Suite: "traceability-check", Backends: []string{}, ResultSchema: ResultSchemaTraceability})
	return registry
}

func workflowPolicy(kind Kind, suite string, backends []string, cases map[string][]string, requirements []string) SuitePolicy {
	return SuitePolicy{
		Kind: kind, Suite: suite, Backends: append([]string(nil), backends...), ResultSchema: ResultSchemaWorkflow,
		Cases: cases, Requirements: requirements, RequirementsExact: true,
	}
}

func conformanceCaseNames(cases []ConformanceCase) []string {
	names := make([]string, 0, len(cases))
	for _, testCase := range cases {
		names = append(names, testCase.Name)
	}
	return names
}

func referenceArtifactPaths(pattern string) map[string]string {
	paths := make(map[string]string, 2)
	for _, backend := range []string{"sqlite", "postgres"} {
		paths[backend] = strings.ReplaceAll(pattern, "%s", backend)
	}
	return paths
}

// LookupSuitePolicy returns an independent copy of the registered policy.
func LookupSuitePolicy(kind Kind, suite string) (SuitePolicy, bool) {
	policy, ok := suitePolicyRegistry[suitePolicyKey{kind: kind, suite: suite}]
	if !ok {
		return SuitePolicy{}, false
	}
	return cloneSuitePolicy(policy), true
}

// RegisteredSuitePolicies returns all registry entries in stable order for
// producer integration and published-schema equivalence checks.
func RegisteredSuitePolicies() []SuitePolicy {
	policies := make([]SuitePolicy, 0, len(suitePolicyRegistry))
	for _, policy := range suitePolicyRegistry {
		policies = append(policies, cloneSuitePolicy(policy))
	}
	sort.Slice(policies, func(i, j int) bool {
		if policies[i].Kind == policies[j].Kind {
			return policies[i].Suite < policies[j].Suite
		}
		return policies[i].Kind < policies[j].Kind
	})
	return policies
}

func cloneSuitePolicy(policy SuitePolicy) SuitePolicy {
	policy.Backends = append([]string(nil), policy.Backends...)
	policy.Requirements = append([]string(nil), policy.Requirements...)
	policy.Cases = cloneCases(policy.Cases)
	policy.ArtifactPaths = cloneStringSliceMap(policy.ArtifactPaths)
	policy.ConformanceCases = append([]ConformanceCase(nil), policy.ConformanceCases...)
	for index := range policy.ConformanceCases {
		policy.ConformanceCases[index].Requirements = append([]string(nil), policy.ConformanceCases[index].Requirements...)
	}
	return policy
}

func cloneStringSliceMap(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	output := make(map[string]string, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func cloneCases(input map[string][]string) map[string][]string {
	if input == nil {
		return nil
	}
	output := make(map[string][]string, len(input))
	for key, value := range input {
		output[key] = append([]string(nil), value...)
	}
	return output
}
