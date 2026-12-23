package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestAdaptMechanicsValid(t *testing.T) {
	t.Run("benchmark smoke", func(t *testing.T) {
		root := mechanicsSmokeReport()
		envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		result := assertMechanicsCompleted(t, envelope, "synthetic-mechanics-only")
		if len(envelope.Backends) != 2 || envelope.Backends[0].Backend != "synthetic-postgres" || envelope.Backends[1].Backend != "synthetic-sqlite" {
			t.Fatalf("backends = %+v, want the two raw synthetic labels", envelope.Backends)
		}
		for _, backend := range envelope.Backends {
			if backend.Status != summary.StatusNotImplemented || backend.Error == nil || backend.Error.Code != "synthetic_acceptance_not_implemented" {
				t.Errorf("backend outcome = %+v", backend)
			}
			var leg map[string]any
			if err := json.Unmarshal(backend.Result, &leg); err != nil {
				t.Fatalf("decode backend result: %v", err)
			}
			rawName := strings.TrimPrefix(backend.Backend, "synthetic-")
			if leg["native_backend"] != rawName || leg["native_status"] != "mechanics_valid" {
				t.Errorf("backend raw identity = %+v, want %s/mechanics_valid", leg, rawName)
			}
			native, ok := leg["native_report"].(map[string]any)
			if !ok || native["backend"] != rawName || native["status"] != "mechanics_valid" {
				t.Errorf("backend native report was not preserved precisely: %+v", leg["native_report"])
			}
			if leg["synthetic"] != true || leg["real_backend"] != false || leg["acceptance_eligible"] != false || leg["acceptance_status"] != "not_evaluated" || leg["reference_evidence"] != false || leg["performance_status"] != "not_measured" {
				t.Errorf("backend acceptance metadata = %+v", leg)
			}
		}
		identity, ok := result.BackendIdentity.(map[string]any)
		if !ok || identity["storage_or_server_tested"] != false || len(identity["real_backends"].([]any)) != 0 {
			t.Fatalf("backend identity claims unestablished storage or real backends: %+v", result.BackendIdentity)
		}
		rawBackends := identity["raw_backends"].([]any)
		if len(rawBackends) != 2 || rawBackends[0] != "postgres" || rawBackends[1] != "sqlite" {
			t.Errorf("raw backends = %+v, want postgres and sqlite", rawBackends)
		}
	})

	t.Run("dataset smoke", func(t *testing.T) {
		root := map[string]any{
			"suite": "dataset_validation", "requirement_ids": []string{"PERF-001", "PERF-005"},
			"mode": "smoke", "status": "mechanics_valid", "status_scope": "smoke-mechanics-only-not-reference-acceptance",
			"acceptance_eligible": false, "performance_status": "not_measured",
			"limitations": []string{"small mechanics shape"},
		}
		envelope, err := Adapt(testConfig(writeNative(t, root), "dataset_validation"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		assertMechanicsCompleted(t, envelope, "developer-smoke-only")
		if len(envelope.Backends) != 0 {
			t.Fatalf("dataset smoke invented backends: %+v", envelope.Backends)
		}
	})

	t.Run("single raw backend is not expanded", func(t *testing.T) {
		root := mechanicsSmokeReport()
		root["backends"] = root["backends"].([]any)[:1]
		envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		result := assertMechanicsCompleted(t, envelope, "synthetic-mechanics-only")
		if len(envelope.Backends) != 1 || envelope.Backends[0].Backend != "synthetic-sqlite" {
			t.Fatalf("backends = %+v, want only synthetic-sqlite", envelope.Backends)
		}
		identity := result.BackendIdentity.(map[string]any)
		rawBackends := identity["raw_backends"].([]any)
		if len(rawBackends) != 1 || rawBackends[0] != "sqlite" {
			t.Fatalf("raw backends = %+v, want only sqlite", rawBackends)
		}
	})
}

func TestAdaptMechanicsValidNativeFailure(t *testing.T) {
	t.Run("nonzero native exit", func(t *testing.T) {
		cfg := testConfig(writeNative(t, mechanicsSmokeReport()), "benchmark_smoke")
		cfg.NativeExitCode = 1
		envelope, err := Adapt(cfg)
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		assertNativeFailed(t, envelope, "native_benchmark_failed")
	})

	t.Run("failed raw backend", func(t *testing.T) {
		root := mechanicsSmokeReport()
		root["backends"].([]any)[0].(map[string]any)["status"] = "failed"
		envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
		if err != nil {
			t.Fatalf("Adapt: %v", err)
		}
		result := assertNativeFailed(t, envelope, "synthetic_benchmark_failed")
		if len(envelope.Backends) != 2 {
			t.Fatalf("backends = %+v, want both raw legs preserved", envelope.Backends)
		}
		for _, backend := range envelope.Backends {
			var leg map[string]any
			if err := json.Unmarshal(backend.Result, &leg); err != nil {
				t.Fatal(err)
			}
			switch backend.Backend {
			case "synthetic-sqlite":
				if backend.Status != summary.StatusFailed || leg["native_status"] != "failed" {
					t.Errorf("failed raw leg was not preserved: backend=%+v result=%+v", backend, leg)
				}
			case "synthetic-postgres":
				if backend.Status != summary.StatusNotImplemented || leg["native_status"] != "mechanics_valid" {
					t.Errorf("successful raw leg was not preserved: backend=%+v result=%+v", backend, leg)
				}
			default:
				t.Errorf("unexpected backend %q", backend.Backend)
			}
		}
		if result.ReferenceEvidence || result.AcceptanceEligible || result.PerformanceStatus != "not_measured" {
			t.Fatalf("failed mechanics produced acceptance evidence: %+v", result)
		}
	})
}

func TestAdaptMechanicsValidWrongIdentity(t *testing.T) {
	root := mechanicsSmokeReport()
	root["synthetic"] = false
	envelope, err := Adapt(testConfig(writeNative(t, root), "benchmark_smoke"))
	if err == nil {
		t.Fatal("Adapt accepted a mechanics report with wrong synthetic identity")
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "wrong_identity" {
		t.Fatalf("envelope = %+v, want failed/wrong_identity", envelope)
	}
	assertNativeFailed(t, envelope, "wrong_identity")
}

func TestAdaptMechanicsValidReferenceSpoofing(t *testing.T) {
	directory := t.TempDir()
	schemaPath := filepath.Join(directory, "snapshot-v1.schema.json")
	writeTestFile(t, schemaPath, []byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Canonical snapshot","type":"object","properties":{}}`))
	profilePath := writeReferenceProfile(t, directory)
	sqliteArtifact := writeReferenceArtifact(t, directory, "sqlite")
	postgresArtifact := writeReferenceArtifact(t, directory, "postgres")

	root := referenceReport(t, schemaPath, sqliteArtifact, postgresArtifact)
	root["status"] = "mechanics_valid"
	root["status_scope"] = "smoke-mechanics-only-not-reference-acceptance"
	// Keep mode=reference and every self-attested reference/acceptance field.
	// None of those labels may turn mechanics_valid into reference evidence.
	cfg := testConfig(writeNative(t, root), "dataset_validation")
	cfg.ProfileFile = profilePath
	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "reference_acceptance_failed" {
		t.Fatalf("envelope = %+v, want failed/reference_acceptance_failed", envelope)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != "reference_acceptance_failed" || result.Outcome == outcomeMechanicsCompleted || result.Outcome == outcomeReferencePassed {
		t.Fatalf("outcome = %q, want reference_acceptance_failed", result.Outcome)
	}
	if result.AcceptanceScope != "reference-acceptance-not-established" || result.AcceptanceEligible || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" {
		t.Fatalf("spoofed reference metadata was promoted: %+v", result)
	}
	if len(envelope.Backends) != 0 {
		t.Fatalf("spoofed reference backends were promoted: %+v", envelope.Backends)
	}
	native := result.NativeReport.(map[string]any)
	if native["status"] != "mechanics_valid" || native["reference_evidence"] != true {
		t.Fatalf("raw spoofing evidence was not preserved separately: %+v", native)
	}
}

func mechanicsSmokeReport() map[string]any {
	root := validSmokeReport()
	root["status"] = "mechanics_valid"
	root["status_scope"] = "smoke-mechanics-only-not-reference-acceptance"
	for _, value := range root["backends"].([]any) {
		value.(map[string]any)["status"] = "mechanics_valid"
	}
	return root
}

func assertMechanicsCompleted(t *testing.T, envelope summary.Envelope, scope string) adapterResult {
	t.Helper()
	if envelope.Status != summary.StatusNotImplemented {
		t.Fatalf("status = %q, want not_implemented; error=%v", envelope.Status, envelope.Error)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeMechanicsCompleted || result.AcceptanceScope != scope || result.AcceptanceEligible || result.AcceptanceStatus != "not_evaluated" || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" {
		t.Fatalf("untruthful mechanics result: %+v", result)
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("invalid mechanics envelope: %v", err)
	}
	return result
}

func assertNativeFailed(t *testing.T, envelope summary.Envelope, code string) adapterResult {
	t.Helper()
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != code {
		t.Fatalf("envelope = %+v, want failed/%s", envelope, code)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeNativeFailed || result.AcceptanceEligible || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" {
		t.Fatalf("untruthful native failure result: %+v", result)
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("invalid native failure envelope: %v", err)
	}
	return result
}
