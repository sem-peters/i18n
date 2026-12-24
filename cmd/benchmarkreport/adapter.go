package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sempeters/i18n/scripts/build/summary"
)

const (
	outcomeMechanicsCompleted = "mechanics_completed"
	outcomeNativeFailed       = "native_failed"
	outcomeReferencePassed    = "reference_dataset_acceptance_passed"

	normativeProfileKind          = "benchmark-profile"
	normativeProfileSchemaVersion = 1
	normativeProfileVersion       = "2026-12-22"
	normativeProfileSHA256        = "1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34"
	normativeProfileSeed          = "i18n-reference-v1|2026-12-21|0x5eedc0de"
	normativeOperationDigest      = "2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc"
	normativeOperationLineCount   = 1000
	normativeOperationByteCount   = 28430
)

// Config identifies one observed native invocation and its raw evidence.
type Config struct {
	ExpectedKind   string
	ExpectedSuite  string
	NativeReport   string
	SummaryFile    string
	NativeExitCode int
	Command        string
	ProfileFile    string
	EvidenceFiles  []string
	StartedAt      time.Time
	FinishedAt     time.Time
}

type commandEvidence struct {
	Command    string    `json:"command"`
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
}

type acceptanceCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
	Actual any    `json:"actual,omitempty"`
}

type adapterResult struct {
	Adapter               string              `json:"adapter"`
	Outcome               string              `json:"outcome"`
	AcceptanceScope       string              `json:"acceptance_scope"`
	AcceptanceEligible    bool                `json:"acceptance_eligible"`
	AcceptanceStatus      string              `json:"acceptance_status"`
	PerformanceStatus     string              `json:"performance_status"`
	ReferenceEvidence     bool                `json:"reference_evidence"`
	NativeCommand         commandEvidence     `json:"native_command"`
	NativeReport          any                 `json:"native_report,omitempty"`
	NativeReportFile      *fileEvidence       `json:"native_report_file,omitempty"`
	Artifacts             []fileEvidence      `json:"artifacts"`
	BackendIdentity       any                 `json:"backend_identity"`
	RequirementIDs        []string            `json:"requirement_ids"`
	RequirementIDsBySuite map[string][]string `json:"requirement_ids_by_suite,omitempty"`
	Limitations           []string            `json:"limitations"`
	Checks                []acceptanceCheck   `json:"checks"`
	Profile               *fileEvidence       `json:"normative_profile,omitempty"`
	ProductSchema         *fileEvidence       `json:"product_canonical_schema,omitempty"`
}

type adaptError struct {
	code string
	err  error
}

func (e *adaptError) Error() string { return e.err.Error() }
func (e *adaptError) Unwrap() error { return e.err }

func adaptationError(code, format string, arguments ...any) error {
	return &adaptError{code: code, err: fmt.Errorf(format, arguments...)}
}

// Adapt preserves the complete native JSON value (except sensitive values,
// which are redacted), hashes raw evidence, and independently determines the
// common outcome. The returned envelope is valid even when adaptation fails.
func Adapt(cfg Config) (summary.Envelope, error) {
	if cfg.ExpectedKind == "" {
		cfg.ExpectedKind = "benchmark"
	}
	if cfg.StartedAt.IsZero() {
		cfg.StartedAt = time.Now().UTC()
	}
	if cfg.FinishedAt.IsZero() {
		cfg.FinishedAt = cfg.StartedAt
	}
	envelope := summary.New(summary.Kind(cfg.ExpectedKind), cfg.ExpectedSuite, summary.StatusFailed)
	envelope.StartedAt = cfg.StartedAt.UTC()
	envelope.FinishedAt = cfg.FinishedAt.UTC()
	result := &adapterResult{
		Adapter: "cmd/benchmarkreport/v1", Outcome: outcomeNativeFailed,
		AcceptanceScope: "none", AcceptanceStatus: "not_evaluated", PerformanceStatus: "not_measured",
		NativeCommand: commandEvidence{Command: redactText(cfg.Command), ExitCode: cfg.NativeExitCode, StartedAt: cfg.StartedAt.UTC(), FinishedAt: cfg.FinishedAt.UTC()},
		Artifacts:     []fileEvidence{}, RequirementIDs: []string{}, Limitations: []string{},
		Checks: []acceptanceCheck{}, BackendIdentity: map[string]any{"type": "not_established", "real_backends": []string{}},
	}

	data, err := readFile(cfg.NativeReport)
	if err == nil {
		var evidence fileEvidence
		evidence, err = makeFileEvidence(cfg.NativeReport, "", "native-report", "", data)
		result.NativeReportFile = &evidence
	}
	var root map[string]any
	if err == nil {
		root, err = decodeObject(data)
	}
	if err == nil {
		result.NativeReport = redactJSON(root)
		result.RequirementIDs, result.RequirementIDsBySuite, err = requirementIDs(root)
	}
	if err == nil {
		result.Limitations = nativeLimitations(root)
		result.Artifacts, err = collectArtifacts(root, cfg.NativeReport)
	}
	if err == nil {
		for _, path := range cfg.EvidenceFiles {
			var evidence fileEvidence
			evidence, err = makeFileEvidence(path, "", "wrapper-evidence", "", nil)
			if err != nil {
				break
			}
			result.Artifacts = append(result.Artifacts, evidence)
		}
	}
	if err == nil {
		err = adaptReport(cfg, root, &envelope, result)
	}
	return finishEnvelope(envelope, result, err)
}

func adaptReport(cfg Config, root map[string]any, envelope *summary.Envelope, result *adapterResult) error {
	if cfg.ExpectedKind != "benchmark" {
		return adaptationError("wrong_kind", "expected kind benchmark, got %q", cfg.ExpectedKind)
	}
	if suite, _ := stringValue(root, "suite"); suite != cfg.ExpectedSuite {
		return adaptationError("wrong_suite", "native suite %q does not match expected %q", suite, cfg.ExpectedSuite)
	}
	if kind, ok := stringValue(root, "kind"); ok && kind != "benchmark" {
		return adaptationError("wrong_kind", "native kind %q does not match benchmark", kind)
	}
	status, _ := stringValue(root, "status")
	mode, _ := stringValue(root, "mode")
	nativeOK := (status == "valid" || status == "mechanics_valid") && cfg.NativeExitCode == 0
	if !nativeOK {
		setNonPass(envelope, result, summary.StatusFailed, outcomeNativeFailed, "native_benchmark_failed",
			fmt.Sprintf("native status %q and go run exit code %d do not establish successful mechanics", status, cfg.NativeExitCode))
		result.Checks = append(result.Checks, acceptanceCheck{ID: "native_report", Status: "fail", Reason: "native command or report failed", Actual: map[string]any{"status": status, "exit_code": cfg.NativeExitCode}})
		if message, ok := stringValue(root, "error"); ok {
			result.Limitations = append(result.Limitations, redactText(message))
		}
		appendNativeFailureDetails(root, result)
		return nil
	}

	switch cfg.ExpectedSuite {
	case "dataset_validation":
		return adaptDataset(cfg, root, envelope, result, mode)
	case "benchmark_smoke":
		return adaptBenchmarkSmoke(root, envelope, result, mode)
	case "reference_copy", "reference_exact_replace":
		return adaptReferenceLargeOperation(cfg, root, envelope, result, cfg.ExpectedSuite)
	default:
		return adaptationError("wrong_suite", "unsupported benchmark suite %q", cfg.ExpectedSuite)
	}
}

func adaptDataset(cfg Config, root map[string]any, envelope *summary.Envelope, result *adapterResult, mode string) error {
	appendNativeFailureDetails(root, result)
	requirements := []string{"PERF-001", "PERF-005"}
	if err := requireRequirements(result.RequirementIDs, requirements); err != nil {
		return err
	}
	if mode == "smoke" {
		result.BackendIdentity = map[string]any{"type": "generator-only", "real_backends": []string{}, "storage_or_server_tested": false}
		result.AcceptanceScope = "developer-smoke-only"
		setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "acceptance_smoke_only",
			"native smoke mechanics completed; SMOKE=1 is not 20-million-value reference evidence or product canonical-schema evidence")
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_acceptance", Status: "not_evaluated", Reason: "developer smoke mode is explicitly non-acceptance evidence"})
		return nil
	}
	if mode != "reference" {
		return adaptationError("wrong_mode", "dataset_validation mode %q, want reference or smoke", mode)
	}
	status, _ := stringValue(root, "status")
	if status != "valid" {
		result.AcceptanceScope = "reference-acceptance-not-established"
		setNonPass(envelope, result, summary.StatusFailed, "reference_acceptance_failed", "reference_acceptance_failed",
			fmt.Sprintf("native status %q cannot satisfy reference acceptance; reference mode requires status valid and independently checked reference evidence", status))
		result.Checks = append(result.Checks, acceptanceCheck{ID: "native_reference_status", Status: "fail", Reason: "mechanics-only status is not reference acceptance evidence", Actual: map[string]any{"status": status, "mode": mode}})
		return nil
	}
	if synthetic, ok := boolValue(root, "synthetic"); ok && synthetic {
		return adaptationError("wrong_identity", "reference dataset report is marked synthetic")
	}

	failed, missing := referenceShapeChecks(root, result)
	profileFailed, profileMissing, profileEvidence := normativeProfileChecks(cfg, root, result)
	failed = failed || profileFailed
	missing = missing || profileMissing
	result.Profile = profileEvidence
	operationFailed, operationMissing := normativeOperationEvidenceChecks(root, result)
	failed = failed || operationFailed
	missing = missing || operationMissing
	productFailed, productMissing, productEvidence := productSchemaChecks(root, result)
	failed = failed || productFailed
	missing = missing || productMissing
	result.ProductSchema = productEvidence
	backendResults, backendFailed, backendMissing := referenceBackendResults(root, result)
	failed = failed || backendFailed
	missing = missing || backendMissing

	if failed {
		setNonPass(envelope, result, summary.StatusFailed, "reference_acceptance_failed", "reference_acceptance_failed",
			"native valid JSON did not satisfy the independent reference shape, normative profile, product canonical-schema, or real backend evidence checks; see result.checks")
		return nil
	}
	if missing {
		result.AcceptanceScope = "reference-evidence-incomplete"
		setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "reference_evidence_not_implemented",
			"native reference mechanics completed, but normative profile, product canonical-schema, and/or real dual-backend evidence is not implemented; see result.checks")
		return nil
	}
	if len(backendResults) != 2 {
		return adaptationError("missing_reference_backends", "reference acceptance requires exactly one real sqlite and one real postgres result")
	}
	envelope.Status = summary.StatusPassed
	envelope.Error = nil
	envelope.Backends = backendResults
	result.Outcome = outcomeReferencePassed
	result.AcceptanceScope = "real-dual-backend-reference"
	result.AcceptanceEligible = true
	result.AcceptanceStatus = "passed"
	result.PerformanceStatus = "measured"
	result.ReferenceEvidence = true
	result.BackendIdentity = map[string]any{"type": "real-dual-backend-reference", "real_backends": []string{"sqlite", "postgres"}, "storage_or_server_tested": true}
	result.Limitations = append(result.Limitations,
		"Passed scope is bounded to the supplied real sqlite/postgres reference identities, acceptance metadata, and hashed raw result artifacts; no synthetic leg was promoted.")
	return nil
}

func adaptBenchmarkSmoke(root map[string]any, envelope *summary.Envelope, result *adapterResult, mode string) error {
	result.AcceptanceScope = "synthetic-mechanics-only"
	result.BackendIdentity = map[string]any{"type": "synthetic-adapter-only-not-a-backend-benchmark", "real_backends": []string{}, "storage_or_server_tested": false}
	if mode != "smoke" {
		return adaptationError("wrong_mode", "benchmark_smoke mode %q, want smoke", mode)
	}
	if synthetic, ok := boolValue(root, "synthetic"); !ok || !synthetic {
		return adaptationError("wrong_identity", "benchmark_smoke is not explicitly synthetic")
	}
	if eligible, ok := boolValue(root, "acceptance_eligible"); !ok || eligible {
		return adaptationError("wrong_identity", "benchmark_smoke acceptance_eligible must be false")
	}
	if performance, _ := stringValue(root, "performance_status"); performance != "not_measured" {
		return adaptationError("wrong_identity", "benchmark_smoke performance_status %q, want not_measured", performance)
	}
	if err := requireRequirements(result.RequirementIDs, []string{"PERF-002", "PERF-003", "PERF-004", "PERF-005", "DFF-006", "DFF-007", "TR-005"}); err != nil {
		return err
	}
	legs, ok := root["backends"].([]any)
	if !ok || len(legs) == 0 {
		return adaptationError("wrong_backend", "benchmark_smoke requires at least one synthetic sqlite or postgres leg")
	}
	seen := map[string]bool{}
	allValid := true
	for index, value := range legs {
		leg, ok := value.(map[string]any)
		if !ok {
			return adaptationError("wrong_backend", "benchmark_smoke backends[%d] is not an object", index)
		}
		backend, _ := stringValue(leg, "backend")
		if (backend != "sqlite" && backend != "postgres") || seen[backend] {
			return adaptationError("wrong_backend", "benchmark_smoke has wrong or duplicate backend %q", backend)
		}
		seen[backend] = true
		integration, _ := stringValue(leg, "integration_status")
		if !strings.Contains(integration, "synthetic") || !strings.Contains(integration, "not-a-backend-benchmark") {
			return adaptationError("wrong_identity", "backend %q integration_status %q is not explicitly synthetic", backend, integration)
		}
		if err := validateSyntheticTree(leg, "backends["+backend+"]"); err != nil {
			return err
		}
		legStatus, _ := stringValue(leg, "status")
		legValid := legStatus == "valid" || legStatus == "mechanics_valid"
		allValid = allValid && legValid
		backendStatus := summary.StatusFailed
		code := "synthetic_benchmark_failed"
		message := "synthetic " + backend + " mechanics failed; no real database or performance acceptance is claimed"
		if legValid {
			backendStatus = summary.StatusNotImplemented
			code = "synthetic_acceptance_not_implemented"
			message = "synthetic " + backend + " mechanics completed; real database and performance acceptance remain not implemented"
		}
		envelope.Backends = append(envelope.Backends, summary.BackendResult{
			Backend: "synthetic-" + backend, Status: backendStatus,
			Result: jsonRaw(map[string]any{
				"native_backend": backend, "native_status": legStatus, "native_report": redactJSON(leg),
				"integration_status": integration, "synthetic": true, "real_backend": false,
				"acceptance_eligible": false, "acceptance_status": "not_evaluated", "reference_evidence": false,
				"performance_status": "not_measured",
			}),
			Error: &summary.Failure{Code: code, Message: message},
		})
	}
	rawBackends := make([]string, 0, len(seen))
	for backend := range seen {
		rawBackends = append(rawBackends, backend)
	}
	sort.Strings(rawBackends)
	result.BackendIdentity = map[string]any{
		"type": "synthetic-adapter-only-not-a-backend-benchmark", "real_backends": []string{},
		"raw_backends": rawBackends, "storage_or_server_tested": false,
	}
	sort.Slice(envelope.Backends, func(i, j int) bool { return envelope.Backends[i].Backend < envelope.Backends[j].Backend })
	if !allValid {
		setNonPass(envelope, result, summary.StatusFailed, outcomeNativeFailed, "synthetic_benchmark_failed",
			"one or more synthetic mechanics legs are invalid; no real SQLite/PostgreSQL or performance acceptance is claimed")
		return nil
	}
	setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "synthetic_acceptance_not_implemented",
		"synthetic mechanics completed for the reported raw backend labels only; acceptance_eligible=false, reference_evidence=false, performance_status=not_measured, and no real backend or performance acceptance is claimed")
	result.Checks = append(result.Checks,
		acceptanceCheck{ID: "reference_acceptance", Status: "not_evaluated", Reason: "synthetic mechanics labels are not reference acceptance evidence"},
		acceptanceCheck{ID: "performance_acceptance", Status: "not_evaluated", Reason: "all targets and adapters are synthetic; no performance threshold was evaluated"})
	return nil
}

func validateSyntheticTree(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			childPath := path + "." + key
			switch key {
			case "synthetic":
				if boolean, ok := child.(bool); !ok || !boolean {
					return adaptationError("wrong_identity", "%s must be true for synthetic smoke", childPath)
				}
			case "acceptance_eligible":
				if boolean, ok := child.(bool); !ok || boolean {
					return adaptationError("wrong_identity", "%s must be false for synthetic smoke", childPath)
				}
			case "performance_status":
				if text, ok := child.(string); !ok || text != "not_measured" {
					return adaptationError("wrong_identity", "%s must be not_measured for synthetic smoke", childPath)
				}
			}
			if err := validateSyntheticTree(child, childPath); err != nil {
				return err
			}
		}
	case []any:
		for index, child := range typed {
			if err := validateSyntheticTree(child, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	}
	return nil
}

func referenceShapeChecks(root map[string]any, result *adapterResult) (failed, missing bool) {
	validation, ok := objectValue(root, "validation")
	if !ok {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_shape", Status: "not_evaluated", Reason: "native validation object is missing"})
		return false, true
	}
	add := func(id string, ok bool, reason string, actual any) {
		status := "pass"
		if !ok {
			status = "fail"
			failed = true
		}
		result.Checks = append(result.Checks, acceptanceCheck{ID: id, Status: status, Reason: reason, Actual: actual})
	}
	add("native_reference_shape_confirmed", boolField(root, "reference_shape_confirmed"), "reference_shape_confirmed must be true", boolField(root, "reference_shape_confirmed"))
	add("reference_complete_valid", boolField(validation, "complete") && boolField(validation, "valid") && boolField(validation, "all_present") && boolField(validation, "all_non_empty"), "complete/valid/all_present/all_non_empty must be true", nil)
	total, _ := intValue(validation, "total_values")
	present, _ := intValue(validation, "present_values")
	nonEmpty, _ := intValue(validation, "non_empty_values")
	add("reference_total_values", total == 20000000 && present == 20000000 && nonEmpty == 20000000, "20,000,000 total, present, and non-empty values are required", map[string]int64{"total": total, "present": present, "non_empty": nonEmpty})
	add("reference_environment_values", scopeCountsValid(validation, "per_application_environment", 100, 200000), "exactly 100 application-environments with 200,000 values each are required", scopeActual(validation, "per_application_environment", 200000))
	add("reference_namespace_values", scopeCountsValid(validation, "per_namespace", 5000, 4000), "exactly 5,000 namespace fetches with 4,000 values each are required", scopeActual(validation, "per_namespace", 4000))
	readView, ok := objectValue(root, "sustained_read_view")
	if !ok {
		missing = true
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_namespace_read_view", Status: "not_evaluated", Reason: "sustained_read_view is missing"})
		return failed, missing
	}
	expected, _ := intValue(readView, "expected_values")
	observed, _ := intValue(readView, "observed_values")
	add("reference_namespace_read_view", boolField(readView, "valid") && boolField(readView, "all_present_non_empty") && boolField(readView, "deterministic") && expected == 4000 && observed == 4000, "valid deterministic all-present/non-empty 4,000-value namespace view is required", map[string]int64{"expected": expected, "observed": observed})
	return failed, missing
}

func scopeCountsValid(validation map[string]any, key string, scopes, values int64) bool {
	items, ok := validation[key].([]any)
	if !ok || int64(len(items)) != scopes {
		return false
	}
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			return false
		}
		actual, actualOK := intValue(object, "values")
		expected, expectedOK := intValue(object, "expected_values")
		if !actualOK || !expectedOK || actual != values || expected != values {
			return false
		}
	}
	return true
}

func scopeActual(validation map[string]any, key string, expected int64) map[string]any {
	items, _ := validation[key].([]any)
	mismatches := 0
	var first any
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			mismatches++
			continue
		}
		actual, _ := intValue(object, "values")
		declared, _ := intValue(object, "expected_values")
		if actual != expected || declared != expected {
			mismatches++
			if first == nil {
				first = object
			}
		}
	}
	return map[string]any{"scopes": len(items), "expected_scope_values": expected, "mismatches": mismatches, "first_mismatch": first}
}

func normativeProfileChecks(cfg Config, root map[string]any, result *adapterResult) (failed, missing bool, evidence *fileEvidence) {
	if cfg.ProfileFile == "" {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile", Status: "not_evaluated", Reason: "no normative profile file was supplied"})
		return false, true, nil
	}
	data, err := readFile(cfg.ProfileFile)
	if err != nil {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile", Status: "fail", Reason: redactText(err.Error())})
		return true, false, nil
	}
	file, err := makeFileEvidence(cfg.ProfileFile, "", "normative-profile", "", data)
	if err != nil {
		return true, false, nil
	}
	evidence = &file
	profile, err := decodeObject(data)
	if err != nil {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile", Status: "fail", Reason: redactText(err.Error())})
		return true, false, evidence
	}
	if file.SHA256 != normativeProfileSHA256 {
		result.Checks = append(result.Checks, acceptanceCheck{
			ID: "normative_profile_sha256", Status: "fail",
			Reason: "supplied profile is not the controlling normative profile; matching native declarations cannot authorize a stale or forged file",
			Actual: map[string]string{"supplied": file.SHA256, "required": normativeProfileSHA256},
		})
		return true, false, evidence
	}
	operationMissing, operationFailed := normativeProfileOperationProblems(profile)
	appendNormativeIdentityCheck(result, "normative_operation_digest", operationMissing, operationFailed)
	if len(operationMissing) != 0 || len(operationFailed) != 0 {
		return len(operationFailed) != 0, len(operationMissing) != 0, evidence
	}

	validation, ok := objectValue(root, "validation")
	if !ok {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile_identity", Status: "not_evaluated", Reason: "native validation identity is missing"})
		return false, true, evidence
	}
	declaredHash, hashOK := stringValue(validation, "profile_sha256")
	if !hashOK || declaredHash == "" {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile_sha256", Status: "not_evaluated", Reason: "native validation.profile_sha256 is required and must match the controlling profile"})
		return false, true, evidence
	}
	if declaredHash != normativeProfileSHA256 || declaredHash != file.SHA256 {
		result.Checks = append(result.Checks, acceptanceCheck{
			ID: "normative_profile_sha256", Status: "fail", Reason: "native report profile_sha256 does not match the controlling normative profile",
			Actual: map[string]string{"native": declaredHash, "supplied": file.SHA256, "required": normativeProfileSHA256},
		})
		return true, false, evidence
	}
	nativeProfile, ok := objectValue(validation, "profile")
	if !ok {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile_identity", Status: "not_evaluated", Reason: "native validation.profile identity is missing; generator validity alone is not normative profile evidence"})
		return false, true, evidence
	}
	checks := []struct {
		id     string
		native any
		want   any
	}{
		{"profile_kind", nativeProfile["kind"], normativeProfileKind},
		{"profile_schema_version", nativeProfile["schemaVersion"], json.Number("1")},
		{"profile_version", nativeProfile["profileVersion"], normativeProfileVersion},
		{"profile_seed", validation["seed"], normativeProfileSeed},
		{"profile_value_distribution", validation["value_length_distribution"], profile["valueLengthDistribution"]},
		{"profile_key_distribution", validation["key_length_distribution"], profile["keyLengthDistribution"]},
		{"profile_locales", validation["locales_in_order"], profile["localesInOrder"]},
	}
	allPresent := true
	allEqual := true
	for _, check := range checks {
		if check.native == nil || check.want == nil {
			allPresent = false
			continue
		}
		if !reflect.DeepEqual(check.native, check.want) {
			allEqual = false
		}
	}
	profileShape, shapeOK := objectValue(profile, "shape")
	nativeShape, nativeShapeOK := objectValue(validation, "shape")
	if !shapeOK || !nativeShapeOK {
		allPresent = false
	} else {
		shapePairs := [][2]string{{"applications", "applications"}, {"environments", "environmentsPerApplication"}, {"namespaces", "namespacesPerApplication"}, {"keys_per_namespace", "keysPerNamespacePerEnvironment"}, {"locales", "localesPerApplication"}}
		for _, pair := range shapePairs {
			nativeValue, nativeOK := nativeShape[pair[0]]
			profileValue, profileOK := profileShape[pair[1]]
			if !nativeOK || !profileOK {
				allPresent = false
			} else if !reflect.DeepEqual(nativeValue, profileValue) {
				allEqual = false
			}
		}
	}
	if profile["kind"] != normativeProfileKind || profile["schemaVersion"] != json.Number("1") ||
		profile["profileVersion"] != normativeProfileVersion || profile["seed"] != normativeProfileSeed {
		allEqual = false
	}
	if !allPresent {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile_binding", Status: "not_evaluated", Reason: "native report does not carry the complete controlling profile identity, seed, shape, distributions, and locale binding"})
		return false, true, evidence
	}
	status := "pass"
	reason := "native report is bound to the hashed controlling profile and independently recomputed operation identity"
	if !allEqual {
		status = "fail"
		reason = "native report and controlling profile version/hash/seed/shape/distributions/locales differ"
		failed = true
	}
	result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile_binding", Status: status, Reason: reason, Actual: map[string]any{
		"path": file.Path, "sha256": file.SHA256, "operation_digest": normativeOperationDigest,
		"operation_lines": normativeOperationLineCount, "operation_bytes": normativeOperationByteCount,
	}})
	return failed, false, evidence
}

func productSchemaChecks(root map[string]any, result *adapterResult) (failed, missing bool, evidence *fileEvidence) {
	if status, ok := stringValue(root, "product_schema_status"); ok && status != "confirmed" {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "not_evaluated", Reason: "native product_schema_status is " + status + "; product CJSON schema/codec/read-view evidence is required"})
		return false, true, nil
	}
	readView, ok := objectValue(root, "sustained_read_view")
	if !ok {
		return false, true, nil
	}
	confirmed, confirmedOK := boolValue(readView, "product_api_schema_confirmed")
	rawEvidence, evidenceOK := productEvidenceValue(root, readView)
	if !confirmedOK || !confirmed || !evidenceOK {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "not_evaluated", Reason: "confirmed product canonical-schema identity and verifiable schema evidence are required; benchmark-owned JSON is not product CJSONv1"})
		return false, true, nil
	}
	if format, _ := stringValue(readView, "format"); format != "canonical-json" {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "fail", Reason: fmt.Sprintf("product-confirmed read view has format %q, want canonical-json", format)})
		return true, false, nil
	}
	path := ""
	switch typed := rawEvidence.(type) {
	case string:
		path = typed
	case map[string]any:
		path, _ = stringValue(typed, "path")
		if path == "" {
			path, _ = stringValue(typed, "schema_path")
		}
	}
	if path == "" {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "fail", Reason: "product schema evidence must name a readable JSON Schema path"})
		return true, false, nil
	}
	data, err := readFileResolved(path, rootReportDir(result))
	if err == nil {
		var schema map[string]any
		schema, err = decodeObject(data)
		if err == nil {
			_, hasProperties := schema["properties"]
			_, hasSchema := schema["$schema"]
			title, _ := stringValue(schema, "title")
			if !hasProperties || (!hasSchema && !strings.Contains(strings.ToLower(title), "canonical")) {
				err = errors.New("product evidence is not a recognizable canonical JSON Schema")
			}
		}
	}
	if err != nil {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "fail", Reason: redactText(err.Error())})
		return true, false, nil
	}
	file, err := makeFileEvidence(path, rootReportDir(result), "product-canonical-schema", "", data)
	if err != nil {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "fail", Reason: redactText(err.Error())})
		return true, false, nil
	}
	evidence = &file
	result.Checks = append(result.Checks, acceptanceCheck{ID: "product_canonical_schema", Status: "pass", Reason: "native confirmation binds the read view to a hashed canonical JSON Schema", Actual: map[string]any{"path": file.Path, "sha256": file.SHA256}})
	return false, false, evidence
}

// rootReportDir is replaced by makeFileEvidence's resolver for relative paths.
// Native evidence is normally root-relative because wrappers cd to the root.
func rootReportDir(_ *adapterResult) string { return "" }

func productEvidenceValue(root, readView map[string]any) (any, bool) {
	for _, object := range []map[string]any{readView, root} {
		for _, key := range []string{"product_api_schema_evidence", "product_canonical_schema_evidence", "canonical_schema_evidence"} {
			if value, ok := object[key]; ok && value != nil && value != "" {
				return value, true
			}
		}
	}
	for _, key := range []string{"validation", "precompute"} {
		if object, ok := objectValue(root, key); ok {
			if value, ok := object["product_api_schema_evidence"]; ok && value != nil && value != "" {
				return value, true
			}
		}
	}
	return nil, false
}

func requirementIDs(root map[string]any) ([]string, map[string][]string, error) {
	ids := []string{}
	bySuite := map[string][]string{}
	if value, ok := root["requirement_ids"]; ok {
		items, ok := value.([]any)
		if !ok {
			return nil, nil, adaptationError("invalid_requirements", "requirement_ids must be an array")
		}
		for _, item := range items {
			id, ok := item.(string)
			if !ok {
				return nil, nil, adaptationError("invalid_requirements", "requirement_ids contains a non-string")
			}
			ids = append(ids, id)
		}
	}
	if value, ok := root["requirement_ids_by_suite"]; ok {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, nil, adaptationError("invalid_requirements", "requirement_ids_by_suite must be an object")
		}
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, suite := range keys {
			items, ok := object[suite].([]any)
			if !ok {
				return nil, nil, adaptationError("invalid_requirements", "requirement_ids_by_suite.%s must be an array", suite)
			}
			for _, item := range items {
				id, ok := item.(string)
				if !ok {
					return nil, nil, adaptationError("invalid_requirements", "requirement_ids_by_suite.%s contains a non-string", suite)
				}
				bySuite[suite] = append(bySuite[suite], id)
				ids = append(ids, id)
			}
		}
	}
	ids = uniqueSorted(ids)
	for _, id := range ids {
		if !requirementPattern.MatchString(id) {
			return nil, nil, adaptationError("invalid_requirements", "invalid requirement ID %q", id)
		}
	}
	return ids, bySuite, nil
}

var requirementPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]{3}$`)

func requireRequirements(actual, required []string) error {
	set := make(map[string]bool, len(actual))
	for _, id := range actual {
		set[id] = true
	}
	var missing []string
	for _, id := range required {
		if !set[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) != 0 {
		return adaptationError("missing_requirements", "native report is missing requirement IDs: %s", strings.Join(missing, ", "))
	}
	return nil
}

func appendNativeFailureDetails(root map[string]any, result *adapterResult) {
	seen := make(map[string]bool, len(result.Limitations))
	for _, limitation := range result.Limitations {
		seen[limitation] = true
	}
	var blockers []string
	appendText := func(value any) {
		items, ok := value.([]any)
		if !ok {
			return
		}
		for _, item := range items {
			text, ok := item.(string)
			if !ok || text == "" {
				continue
			}
			text = redactText(text)
			blockers = append(blockers, text)
			if !seen[text] {
				result.Limitations = append(result.Limitations, text)
				seen[text] = true
			}
		}
	}
	appendText(root["warnings"])
	if readView, ok := objectValue(root, "sustained_read_view"); ok {
		appendText(readView["blockers"])
		appendText(readView["errors"])
	}
	blockers = uniqueSorted(blockers)
	if len(blockers) != 0 {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "native_acceptance_blockers", Status: "not_evaluated", Reason: strings.Join(blockers, "; ")})
	}
}

func nativeLimitations(root map[string]any) []string {
	limitations := []string{}
	if items, ok := root["limitations"].([]any); ok {
		for _, item := range items {
			if text, ok := item.(string); ok {
				limitations = append(limitations, redactText(text))
			}
		}
	}
	return append(limitations, "The common envelope is an adapter outcome, not a copy of native valid/invalid status; raw native JSON and artifacts remain separate hashed evidence.")
}

func setNonPass(envelope *summary.Envelope, result *adapterResult, status summary.Status, outcome, code, message string) {
	envelope.Status = status
	envelope.Error = &summary.Failure{Code: code, Message: redactText(message)}
	result.Outcome = outcome
	result.AcceptanceEligible = false
	result.AcceptanceStatus = "not_evaluated"
	result.ReferenceEvidence = false
	result.PerformanceStatus = "not_measured"
}

func finishEnvelope(envelope summary.Envelope, result *adapterResult, adaptErr error) (summary.Envelope, error) {
	if adaptErr != nil {
		code := "invalid_native_report"
		var typed *adaptError
		if errors.As(adaptErr, &typed) {
			code = typed.code
		}
		setNonPass(&envelope, result, summary.StatusFailed, outcomeNativeFailed, code, redactText(adaptErr.Error()))
		result.Checks = append(result.Checks, acceptanceCheck{ID: "adapter", Status: "fail", Reason: redactText(adaptErr.Error())})
	}
	envelope.Requirements = append([]string(nil), result.RequirementIDs...)
	if envelope.Requirements == nil {
		envelope.Requirements = []string{}
	}
	if envelope.Backends == nil {
		envelope.Backends = []summary.BackendResult{}
	}
	envelope.Result = jsonRaw(result)
	if err := envelope.Validate(); err != nil {
		validationErr := fmt.Errorf("adapted envelope validation: %w", err)
		envelope.Status = summary.StatusFailed
		envelope.Error = &summary.Failure{Code: "invalid_adapter_envelope", Message: redactText(validationErr.Error())}
		envelope.Requirements = []string{}
		envelope.Backends = []summary.BackendResult{}
		envelope.Result = jsonRaw(result)
		if validateErr := envelope.Validate(); validateErr != nil {
			return envelope, errors.Join(adaptErr, validationErr, validateErr)
		}
		return envelope, errors.Join(adaptErr, validationErr)
	}
	return envelope, adaptErr
}

func decodeObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode native JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("decode native JSON: multiple top-level values")
		}
		return nil, fmt.Errorf("decode native JSON trailing data: %w", err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("native JSON top level must be an object")
	}
	return object, nil
}

func jsonRaw(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{"adapter_error":"marshal failed"}`)
	}
	return data
}

func uniqueSorted(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for value := range set {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func objectValue(object map[string]any, key string) (map[string]any, bool) {
	value, ok := object[key].(map[string]any)
	return value, ok
}
func stringValue(object map[string]any, key string) (string, bool) {
	value, ok := object[key].(string)
	return value, ok
}
func boolValue(object map[string]any, key string) (bool, bool) {
	value, ok := object[key].(bool)
	return value, ok
}
func boolField(object map[string]any, key string) bool {
	value, _ := boolValue(object, key)
	return value
}
func intValue(object map[string]any, key string) (int64, bool) {
	number, ok := object[key].(json.Number)
	if !ok {
		return 0, false
	}
	value, err := number.Int64()
	return value, err == nil
}
