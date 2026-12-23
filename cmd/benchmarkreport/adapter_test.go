package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestAdaptNativeValidSynthetic(t *testing.T) {
	t.Run("benchmark smoke", func(t *testing.T) {
		root := validSmokeReport()
		envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusNotImplemented {
			t.Fatalf("status = %q, want not_implemented", envelope.Status)
		}
		result := decodeAdapterResult(t, envelope)
		if result.Outcome != outcomeMechanicsCompleted || result.AcceptanceEligible || result.PerformanceStatus != "not_measured" || result.ReferenceEvidence {
			t.Fatalf("untruthful synthetic result: %+v", result)
		}
		if len(envelope.Backends) != 2 || envelope.Backends[0].Backend != "synthetic-postgres" || envelope.Backends[1].Backend != "synthetic-sqlite" {
			t.Fatalf("backends = %+v", envelope.Backends)
		}
		for _, backend := range envelope.Backends {
			if backend.Status != summary.StatusNotImplemented || backend.Error == nil {
				t.Errorf("backend outcome = %+v", backend)
			}
		}
		assertRequirementsAndLimitations(t, envelope, "synthetic limitation")
	})

	t.Run("dataset SMOKE", func(t *testing.T) {
		root := map[string]any{
			"suite": "dataset_validation", "requirement_ids": []string{"PERF-001", "PERF-005"},
			"mode": "smoke", "status": "valid", "limitations": []string{"small synthetic shape"},
		}
		envelope, err := Adapt(testConfig(writeNative(t, root), "dataset_validation"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusNotImplemented {
			t.Fatalf("status = %q, want not_implemented", envelope.Status)
		}
		result := decodeAdapterResult(t, envelope)
		if result.Outcome != outcomeMechanicsCompleted || result.AcceptanceScope != "developer-smoke-only" || result.ReferenceEvidence {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestAdaptConstructedReferenceIdentityIsNotAcceptance(t *testing.T) {
	directory := t.TempDir()
	schemaPath := filepath.Join(directory, "snapshot-v1.schema.json")
	writeTestFile(t, schemaPath, []byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Canonical snapshot","type":"object","properties":{}}`))
	profilePath := writeReferenceProfile(t, directory)
	sqliteArtifact := writeReferenceArtifact(t, directory, "sqlite")
	postgresArtifact := writeReferenceArtifact(t, directory, "postgres")

	root := referenceReport(t, schemaPath, sqliteArtifact, postgresArtifact)
	nativePath := writeNative(t, root)
	root = decodeNativeFile(t, nativePath)
	cfg := testConfig(nativePath, "dataset_validation")
	cfg.ProfileFile = profilePath
	identityResult := &adapterResult{Checks: []acceptanceCheck{}}
	profileFailed, profileMissing, profileEvidence := normativeProfileChecks(cfg, root, identityResult)
	if profileFailed || profileMissing || profileEvidence == nil || profileEvidence.SHA256 != normativeProfileSHA256 {
		t.Fatalf("controlling profile rejected: failed=%t missing=%t evidence=%+v checks=%+v", profileFailed, profileMissing, profileEvidence, identityResult.Checks)
	}
	operationFailed, operationMissing := normativeOperationEvidenceChecks(root, identityResult)
	if operationFailed || operationMissing {
		t.Fatalf("controlling operation identity rejected: failed=%t missing=%t checks=%+v", operationFailed, operationMissing, identityResult.Checks)
	}
	for _, value := range root["backends"].([]any) {
		leg := value.(map[string]any)
		backend, _ := stringValue(leg, "backend")
		missing, failed := referenceIdentityProblems(leg, backend)
		if len(missing) != 0 || len(failed) != 0 {
			t.Errorf("final backend identity rejected for %s: missing=%v failed=%v", backend, missing, failed)
		}
	}

	// The constructed report has final identity structure but no genuine product
	// evidence. It must not become a passed reference or measured performance result.
	blocked := referenceReport(t, schemaPath, sqliteArtifact, postgresArtifact)
	blocked["product_schema_status"] = "not_confirmed"
	readView := blocked["sustained_read_view"].(map[string]any)
	readView["product_api_schema_confirmed"] = false
	readView["product_canonical_confirmed"] = false
	readView["reference_acceptance_valid"] = false
	delete(readView, "product_api_schema_evidence")
	blockedCfg := testConfig(writeNative(t, blocked), "dataset_validation")
	blockedCfg.ProfileFile = profilePath
	envelope, err := Adapt(blockedCfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusNotImplemented {
		t.Fatalf("status = %q, want not_implemented; error=%v", envelope.Status, envelope.Error)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeMechanicsCompleted || result.AcceptanceEligible || result.ReferenceEvidence || result.AcceptanceStatus != "not_evaluated" || result.PerformanceStatus != "not_measured" {
		t.Fatalf("constructed evidence was promoted: %+v", result)
	}
	if len(envelope.Backends) != 0 {
		t.Fatalf("constructed backends were promoted: %+v", envelope.Backends)
	}
	requireAcceptanceCheck(t, result, "normative_profile_binding", "pass")
	requireAcceptanceCheck(t, result, "normative_independent_profile_identity", "pass")
	requireAcceptanceCheck(t, result, "normative_write_coverage_identity", "pass")
	requireAcceptanceCheck(t, result, "product_canonical_schema", "not_evaluated")
	assertRequirementsAndLimitations(t, envelope, "reference limitation")

	t.Run("synthetic not measured leg cannot pass", func(t *testing.T) {
		forged := referenceReport(t, schemaPath, sqliteArtifact, postgresArtifact)
		leg := forged["backends"].([]any)[0].(map[string]any)
		leg["synthetic"] = true
		leg["real_backend"] = false
		leg["acceptance_eligible"] = false
		leg["performance_status"] = "not_measured"
		forgedCfg := testConfig(writeNative(t, forged), "dataset_validation")
		forgedCfg.ProfileFile = profilePath
		envelope, err := Adapt(forgedCfg)
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		if envelope.Status != summary.StatusFailed {
			t.Fatalf("status = %q, want failed", envelope.Status)
		}
		result := decodeAdapterResult(t, envelope)
		if result.AcceptanceEligible || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" || len(envelope.Backends) != 0 {
			t.Fatalf("forged leg was promoted: result=%+v backends=%+v", result, envelope.Backends)
		}
	})
}

func TestAdaptMixedFullDatasetReportCannotPass(t *testing.T) {
	nativePath := filepath.Join("testdata", "dataset-mixed-evidence.json")
	raw, err := os.ReadFile(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	const wantSHA256 = "47824cdec7e60626eb264c30aee7f437dd93b59bba51748dec2882893df9415e"
	if hex.EncodeToString(digest[:]) != wantSHA256 {
		t.Fatalf("mixed fixture SHA-256 = %x, want %s", digest, wantSHA256)
	}
	cfg := testConfig(nativePath, "dataset_validation")
	cfg.ProfileFile = filepath.Join("testdata", "benchmark-profile-v1.json")
	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status == summary.StatusPassed {
		t.Fatalf("mixed native-valid report became passed: %s", envelope.Result)
	}
	if envelope.Status != summary.StatusFailed {
		t.Fatalf("status = %q, want failed with precise blockers", envelope.Status)
	}
	result := decodeAdapterResult(t, envelope)
	if result.AcceptanceEligible || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" {
		t.Fatalf("untruthful acceptance result: %+v", result)
	}
	if result.Outcome != "reference_acceptance_failed" {
		t.Fatalf("outcome = %q, want reference_acceptance_failed", result.Outcome)
	}
	if result.NativeReportFile == nil || result.NativeReportFile.SHA256 != wantSHA256 {
		t.Fatalf("native raw hash not preserved: %+v", result.NativeReportFile)
	}
	native := result.NativeReport.(map[string]any)
	if native["status"] != "valid" || native["reference_shape_confirmed"] != true {
		t.Fatalf("native mixed identity was not preserved: status=%v shape=%v", native["status"], native["reference_shape_confirmed"])
	}
	readView := native["sustained_read_view"].(map[string]any)
	if readView["valid"] != false || readView["content_valid"] != true || readView["product_canonical_confirmed"] != false {
		t.Fatalf("mixed read-view evidence was not preserved: %+v", readView)
	}
	foundBlocker := false
	for _, limitation := range result.Limitations {
		if strings.Contains(limitation, "product CJSONv1 snapshot schema evidence") {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Errorf("product blocker missing from common result: %v", result.Limitations)
	}
}

func TestAdaptNativeFailure(t *testing.T) {
	root := map[string]any{
		"suite": "dataset_validation", "requirement_ids": []string{"PERF-001", "PERF-005"},
		"mode": "reference", "status": "invalid", "error": "generator failed",
		"limitations": []string{"preserved failure limitation"},
	}
	cfg := testConfig(writeNative(t, root), "dataset_validation")
	cfg.NativeExitCode = 1
	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "native_benchmark_failed" {
		t.Fatalf("envelope = %+v", envelope)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeNativeFailed || result.AcceptanceEligible {
		t.Fatalf("result = %+v", result)
	}
	assertRequirementsAndLimitations(t, envelope, "preserved failure limitation")
}

func TestAdaptMalformedJSONWritesFailedEnvelope(t *testing.T) {
	directory := t.TempDir()
	nativePath := filepath.Join(directory, "native.json")
	writeTestFile(t, nativePath, []byte(`{"suite":`))
	summaryPath := filepath.Join(directory, "summary.json")
	var stdout, stderr bytes.Buffer
	exitCode := run([]string{
		"-expected-suite", "dataset_validation", "-native-report", nativePath,
		"-summary", summaryPath, "-native-exit-code", "1",
	}, &stdout, &stderr)
	if exitCode == 0 {
		t.Fatal("run exited zero for malformed native JSON")
	}
	data, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	envelope, err := summary.ValidateJSON(data)
	if err != nil {
		t.Fatalf("invalid common summary: %v", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "invalid_native_report" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if !bytes.Equal(data, stdout.Bytes()) {
		t.Error("stdout and retained summary differ")
	}
}

func TestAdaptWrongBackendOrIdentity(t *testing.T) {
	root := validSmokeReport()
	root["backends"] = []any{
		map[string]any{"backend": "mysql", "integration_status": "synthetic-adapter-only-not-a-backend-benchmark", "status": "valid"},
		map[string]any{"backend": "postgres", "integration_status": "synthetic-adapter-only-not-a-backend-benchmark", "status": "valid"},
	}
	envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
	if err == nil || !strings.Contains(err.Error(), "wrong or duplicate backend") {
		t.Fatalf("error = %v, want wrong backend", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "wrong_backend" {
		t.Fatalf("envelope = %+v", envelope)
	}

	wrongSuite := validSmokeReport()
	wrongSuite["suite"] = "dataset_validation"
	envelope, err = Adapt(testConfig(writeNative(t, wrongSuite), "benchmark_smoke"))
	if err == nil || envelope.Error == nil || envelope.Error.Code != "wrong_suite" {
		t.Fatalf("wrong suite: envelope=%+v err=%v", envelope, err)
	}
}

func TestAdaptRedactsSecretsAndDSNs(t *testing.T) {
	const secret = "s3cr3t-value-DO-NOT-PUBLISH"
	const dsn = "postgresql://benchmark_user:" + secret + "@127.0.0.1:15432/i18n_phase0?sslmode=disable"
	root := map[string]any{
		"suite": "dataset_validation", "requirement_ids": []string{"PERF-001", "PERF-005"},
		"mode": "smoke", "status": "valid", "dsn": dsn,
		"nested":      map[string]any{"password": secret},
		"limitations": []string{"keep this limitation", "raw DSN " + dsn},
	}
	nativePath := writeNative(t, root)
	cfg := testConfig(nativePath, "dataset_validation")
	cfg.Command = "go run ./cmd/benchmark dataset_validation -smoke --dsn=" + dsn
	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	published, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, "benchmark_user", dsn} {
		if bytes.Contains(published, []byte(forbidden)) {
			t.Errorf("published envelope contains %q: %s", forbidden, published)
		}
	}
	if !bytes.Contains(published, []byte("keep this limitation")) || !bytes.Contains(published, []byte("[REDACTED]")) {
		t.Errorf("redaction did not preserve safe limitations: %s", published)
	}
	raw, err := os.ReadFile(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(secret)) {
		t.Error("adapter mutated the preserved native raw report instead of redacting only the common envelope")
	}
	assertRequirementsAndLimitations(t, envelope, "keep this limitation")
}

func validSmokeReport() map[string]any {
	return map[string]any{
		"suite": "benchmark_smoke", "mode": "smoke", "status": "valid",
		"synthetic": true, "acceptance_eligible": false, "performance_status": "not_measured",
		"requirement_ids_by_suite": map[string]any{
			"sustained_mixed_load":          []string{"PERF-002", "PERF-004", "PERF-005"},
			"cold_full_environment_export":  []string{"PERF-003", "PERF-005"},
			"large_atomic_copy":             []string{"DFF-006", "PERF-004", "PERF-005"},
			"large_atomic_exact_replace":    []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"},
			"large_atomic_auto_translation": []string{"TR-005", "PERF-004", "PERF-005"},
		},
		"backends": []any{
			map[string]any{"backend": "sqlite", "integration_status": "synthetic-adapter-only-not-a-backend-benchmark", "status": "valid"},
			map[string]any{"backend": "postgres", "integration_status": "synthetic-adapter-only-not-a-backend-benchmark", "status": "valid"},
		},
		"limitations": []string{"synthetic limitation"},
	}
}

func referenceProfile(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "benchmark-profile-v1.json"))
	if err != nil {
		t.Fatalf("read controlling profile: %v", err)
	}
	profile, err := decodeObject(data)
	if err != nil {
		t.Fatalf("decode controlling profile: %v", err)
	}
	return profile
}

func writeReferenceProfile(t *testing.T, directory string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "benchmark-profile-v1.json"))
	if err != nil {
		t.Fatalf("read controlling profile: %v", err)
	}
	path := filepath.Join(directory, "benchmark-profile-v1.json")
	writeTestFile(t, path, data)
	return path
}

func writeReferenceArtifact(t *testing.T, directory, backend string) fileEvidence {
	t.Helper()
	contents := []byte("{\"backend\":\"" + backend + "\",\"operation\":\"namespace_read\",\"duration_nanos\":125}\n" +
		"{\"backend\":\"" + backend + "\",\"operation\":\"metadata_read\",\"duration_nanos\":75}\n")
	path := filepath.Join(directory, backend+"-reference.ndjson")
	writeTestFile(t, path, contents)
	digest := sha256.Sum256(contents)
	return fileEvidence{Path: path, Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])}
}

func referenceReport(t *testing.T, schemaPath string, artifacts ...fileEvidence) map[string]any {
	t.Helper()
	if len(artifacts) != 2 {
		panic("referenceReport requires distinct sqlite and postgres artifacts")
	}
	profile := referenceProfile(t)
	environments := make([]any, 100)
	for index := range environments {
		environments[index] = map[string]any{"values": 200000, "expected_values": 200000}
	}
	namespaces := make([]any, 5000)
	for index := range namespaces {
		namespaces[index] = map[string]any{"values": 4000, "expected_values": 4000}
	}
	return map[string]any{
		"suite": "dataset_validation", "requirement_ids": []string{"PERF-001", "PERF-005"},
		"mode": "reference", "status": "valid", "reference_shape_confirmed": true,
		"synthetic": false, "real_backend": true,
		"acceptance_eligible": true, "acceptance_status": "passed",
		"performance_status": "measured", "reference_evidence": true,
		"acceptance_scope":           "real-dual-backend-reference",
		"profile_conformance_status": "passed", "product_schema_status": "confirmed",
		"validation": map[string]any{
			"profile":                   map[string]any{"kind": normativeProfileKind, "schemaVersion": 1, "profileVersion": normativeProfileVersion},
			"profile_sha256":            normativeProfileSHA256,
			"seed":                      profile["seed"],
			"shape":                     map[string]any{"applications": 25, "environments": 4, "namespaces": 50, "keys_per_namespace": 200, "locales": 20},
			"value_length_distribution": profile["valueLengthDistribution"], "key_length_distribution": profile["keyLengthDistribution"],
			"locales_in_order": profile["localesInOrder"],
			"complete":         true, "valid": true, "all_present": true, "all_non_empty": true,
			"total_values": 20000000, "present_values": 20000000, "non_empty_values": 20000000,
			"per_application_environment": environments, "per_namespace": namespaces,
		},
		"independent_profile": map[string]any{
			"profile_schema_version": 1, "profile_version": normativeProfileVersion,
			"profile_sha256": normativeProfileSHA256, "operation_digest": normativeOperationDigest,
			"profile_seed": normativeProfileSeed,
		},
		"write_sequence_coverage": map[string]any{
			"profile_sha256": normativeProfileSHA256, "operation_digest": normativeOperationDigest,
		},
		"sustained_read_view": map[string]any{
			"valid": true, "content_valid": true, "reference_acceptance_valid": true,
			"all_present_non_empty": true, "deterministic": true,
			"expected_values": 4000, "observed_values": 4000,
			"format": "canonical-json", "acceptance_mode": "reference-product-cjsonv1",
			"product_api_schema_confirmed": true, "product_canonical_confirmed": true,
			"product_canonical_json": true, "cjson_v1_compliant": true,
			"product_api_schema_evidence": schemaPath,
			"synthetic":                   false, "acceptance_eligible": true, "acceptance_status": "passed",
			"performance_status": "measured", "reference_evidence": true,
		},
		"backends": []any{
			referenceBackendReport("sqlite", artifacts[0]),
			referenceBackendReport("postgres", artifacts[1]),
		},
		"limitations": []string{"reference limitation"},
	}
}

func referenceBackendReport(backend string, artifact fileEvidence) map[string]any {
	return map[string]any{
		"backend": backend, "status": "valid", "integration_status": "real-product-adapter-reference",
		"synthetic": false, "real_backend": true,
		"acceptance_eligible": true, "acceptance_status": "passed",
		"performance_status": "measured", "reference_evidence": true,
		"identity": map[string]any{
			"backend": backend, "server_version": "i18n-under-test-1.0.0",
			"node": "reference-node-2vCPU-4GiB", "synthetic": false,
			"identity_note": "real reference fixture",
			"dataset": map[string]any{
				"schema": "i18n.benchmark.dataset/v2", "seed": normativeProfileSeed,
				"content_sha256":         strings.Repeat("a", 64),
				"profile_schema_version": 1, "profile_version": normativeProfileVersion,
				"profile_sha256": normativeProfileSHA256, "shape": "reference",
				"total_values": 20000000, "application_environments": 100, "logical_keys": 250000,
				"environment_value_count": 200000, "namespace_value_count": 4000,
			},
		},
		"result": map[string]any{
			"operations_completed": 200, "p95_nanos": 125,
			"raw_samples": map[string]any{
				"records": 2, "sha256": artifact.SHA256, "format": "ndjson", "included": true,
			},
		},
		"raw_artifacts": []any{map[string]any{
			"path": artifact.Path, "bytes": artifact.Bytes, "sha256": artifact.SHA256,
		}},
	}
}

func testConfig(nativePath, suite string) Config {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	return Config{ExpectedKind: "benchmark", ExpectedSuite: suite, NativeReport: nativePath, NativeExitCode: 0, StartedAt: now, FinishedAt: now.Add(time.Second), Command: "go run ./cmd/benchmark " + suite}
}

func writeNative(t *testing.T, value any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.json")
	writeTestFile(t, path, marshalTest(t, value))
	return path
}

func decodeNativeFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read native fixture: %v", err)
	}
	root, err := decodeObject(data)
	if err != nil {
		t.Fatalf("decode native fixture: %v", err)
	}
	return root
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func marshalTest(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return data
}

func decodeAdapterResult(t *testing.T, envelope summary.Envelope) adapterResult {
	t.Helper()
	var result adapterResult
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatalf("decode adapter result: %v", err)
	}
	return result
}

func requireAcceptanceCheck(t *testing.T, result adapterResult, id, status string) {
	t.Helper()
	for _, check := range result.Checks {
		if check.ID == id {
			if check.Status != status {
				t.Errorf("check %s status = %q, want %q; reason=%s", id, check.Status, status, check.Reason)
			}
			return
		}
	}
	t.Errorf("check %s is missing; all checks=%+v", id, result.Checks)
}

func assertRequirementsAndLimitations(t *testing.T, envelope summary.Envelope, limitation string) {
	t.Helper()
	result := decodeAdapterResult(t, envelope)
	if len(envelope.Requirements) == 0 || len(result.RequirementIDs) == 0 {
		t.Error("requirement IDs were not preserved")
	}
	found := false
	for _, candidate := range result.Limitations {
		if candidate == limitation {
			found = true
		}
	}
	if !found {
		t.Errorf("limitation %q not preserved in %v", limitation, result.Limitations)
	}
	if err := envelope.Validate(); err != nil {
		t.Errorf("invalid envelope: %v", err)
	}
}
