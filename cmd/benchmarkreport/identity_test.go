package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestDatasetMechanicsFixtureHasValidNonPassEnvelope(t *testing.T) {
	nativePath := filepath.Join("testdata", "dataset-mechanics.json")
	raw, err := os.ReadFile(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	const wantSHA256 = "67a0b991e3a34ee955f3f6891857832e02fcc483f4d7485469035c2124039628"
	if hex.EncodeToString(digest[:]) != wantSHA256 {
		t.Fatalf("dataset mechanics fixture SHA-256 = %x, want independently retained %s", digest, wantSHA256)
	}
	root, err := decodeObject(raw)
	if err != nil {
		t.Fatal(err)
	}
	if root["status"] != "not_evaluated" || root["acceptance_eligible"] != false || root["performance_status"] != "not_measured" || root["reference_evidence"] != false {
		t.Fatalf("fixture is not explicitly non-acceptance: %+v", root)
	}
	if backends, ok := root["backends"].([]any); !ok || len(backends) != 0 {
		t.Fatalf("mechanics fixture contains fabricated backends: %+v", root["backends"])
	}

	cfg := testConfig(nativePath, "dataset_validation")
	cfg.NativeExitCode = 1
	cfg.ProfileFile = filepath.Join("testdata", "benchmark-profile-v1.json")
	envelope, err := Adapt(cfg)
	if err != nil {
		t.Fatalf("Adapt: %v", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "native_benchmark_failed" {
		t.Fatalf("envelope = %+v, want failed/native_benchmark_failed", envelope)
	}
	result := decodeAdapterResult(t, envelope)
	if result.Outcome != outcomeNativeFailed || result.AcceptanceEligible || result.ReferenceEvidence || result.PerformanceStatus != "not_measured" {
		t.Fatalf("mechanics fixture was promoted: %+v", result)
	}
	if result.NativeReportFile == nil || result.NativeReportFile.SHA256 != wantSHA256 {
		t.Fatalf("retained fixture hash = %+v, want %s", result.NativeReportFile, wantSHA256)
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("mechanics fixture did not produce a valid envelope shape: %v", err)
	}

	// Identity structure can be checked independently without promoting the
	// dataset-mechanics report to reference acceptance.
	identityResult := &adapterResult{Checks: []acceptanceCheck{}}
	profileFailed, profileMissing, profileEvidence := normativeProfileChecks(cfg, root, identityResult)
	if profileFailed || profileMissing || profileEvidence == nil || profileEvidence.SHA256 != normativeProfileSHA256 {
		t.Fatalf("controlling identity rejected: failed=%t missing=%t evidence=%+v checks=%+v", profileFailed, profileMissing, profileEvidence, identityResult.Checks)
	}
	operationFailed, operationMissing := normativeOperationEvidenceChecks(root, identityResult)
	if operationFailed || !operationMissing {
		t.Fatalf("missing operation evidence blocker changed: failed=%t missing=%t checks=%+v", operationFailed, operationMissing, identityResult.Checks)
	}
	requireAcceptanceCheck(t, *identityResult, "normative_operation_digest", "pass")
	requireAcceptanceCheck(t, *identityResult, "normative_independent_profile_identity", "not_evaluated")
	requireAcceptanceCheck(t, *identityResult, "normative_write_coverage_identity", "not_evaluated")
}

func TestControllingProfileDigests(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "benchmark-profile-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != normativeProfileSHA256 {
		t.Fatalf("profile SHA-256 = %x, want %s", digest, normativeProfileSHA256)
	}
	operationDigest, lines, bytes := recomputeNormativeOperationDigest()
	if operationDigest != normativeOperationDigest || lines != normativeOperationLineCount || bytes != normativeOperationByteCount {
		t.Fatalf("operation identity = %s/%d/%d, want %s/%d/%d", operationDigest, lines, bytes, normativeOperationDigest, normativeOperationLineCount, normativeOperationByteCount)
	}
	profile, err := decodeObject(data)
	if err != nil {
		t.Fatal(err)
	}
	missing, failed := normativeProfileOperationProblems(profile)
	if len(missing) != 0 || len(failed) != 0 {
		t.Fatalf("controlling operation document rejected: missing=%v failed=%v", missing, failed)
	}
}

func TestStaleNativeIdentityRejected(t *testing.T) {
	t.Run("profile version", func(t *testing.T) {
		cfg, root := finalIdentityFixture(t)
		validation := root["validation"].(map[string]any)
		validation["profile"].(map[string]any)["profileVersion"] = "2026-12-21"
		result := &adapterResult{Checks: []acceptanceCheck{}}
		failed, missing, _ := normativeProfileChecks(cfg, root, result)
		if !failed || missing {
			t.Fatalf("stale profile version accepted: failed=%t missing=%t checks=%+v", failed, missing, result.Checks)
		}
		requireAcceptanceCheck(t, *result, "normative_profile_binding", "fail")
	})

	t.Run("profile hash", func(t *testing.T) {
		cfg, root := finalIdentityFixture(t)
		root["validation"].(map[string]any)["profile_sha256"] = "e027147929c744f4ed3dca14f91d3b10fe654ad146cf9ca9c8537369b8603677"
		result := &adapterResult{Checks: []acceptanceCheck{}}
		failed, missing, _ := normativeProfileChecks(cfg, root, result)
		if !failed || missing {
			t.Fatalf("stale profile hash accepted: failed=%t missing=%t checks=%+v", failed, missing, result.Checks)
		}
		requireAcceptanceCheck(t, *result, "normative_profile_sha256", "fail")
	})

	t.Run("missing profile hash", func(t *testing.T) {
		cfg, root := finalIdentityFixture(t)
		delete(root["validation"].(map[string]any), "profile_sha256")
		result := &adapterResult{Checks: []acceptanceCheck{}}
		failed, missing, _ := normativeProfileChecks(cfg, root, result)
		if failed || !missing {
			t.Fatalf("missing profile hash accepted: failed=%t missing=%t checks=%+v", failed, missing, result.Checks)
		}
		requireAcceptanceCheck(t, *result, "normative_profile_sha256", "not_evaluated")
	})

	t.Run("independent operation digest", func(t *testing.T) {
		_, root := finalIdentityFixture(t)
		root["independent_profile"].(map[string]any)["operation_digest"] = strings.Repeat("0", 64)
		result := &adapterResult{Checks: []acceptanceCheck{}}
		failed, missing := normativeOperationEvidenceChecks(root, result)
		if !failed || missing {
			t.Fatalf("stale independent operation digest accepted: failed=%t missing=%t checks=%+v", failed, missing, result.Checks)
		}
		requireAcceptanceCheck(t, *result, "normative_independent_profile_identity", "fail")
		requireAcceptanceCheck(t, *result, "normative_write_coverage_identity", "pass")
	})

	t.Run("write coverage operation digest", func(t *testing.T) {
		_, root := finalIdentityFixture(t)
		root["write_sequence_coverage"].(map[string]any)["operation_digest"] = strings.Repeat("0", 64)
		result := &adapterResult{Checks: []acceptanceCheck{}}
		failed, missing := normativeOperationEvidenceChecks(root, result)
		if !failed || missing {
			t.Fatalf("stale write operation digest accepted: failed=%t missing=%t checks=%+v", failed, missing, result.Checks)
		}
		requireAcceptanceCheck(t, *result, "normative_independent_profile_identity", "pass")
		requireAcceptanceCheck(t, *result, "normative_write_coverage_identity", "fail")
	})

	t.Run("backend identity", func(t *testing.T) {
		_, root := finalIdentityFixture(t)
		leg := root["backends"].([]any)[0].(map[string]any)
		dataset := leg["identity"].(map[string]any)["dataset"].(map[string]any)
		dataset["profile_version"] = "2026-12-21"
		dataset["profile_sha256"] = strings.Repeat("0", 64)
		missing, failed := referenceIdentityProblems(leg, "sqlite")
		joined := strings.Join(failed, " ")
		if len(missing) != 0 || !strings.Contains(joined, "identity.dataset.profile_version") || !strings.Contains(joined, "identity.dataset.profile_sha256") {
			t.Fatalf("stale backend identity accepted: missing=%v failed=%v", missing, failed)
		}
	})
}

func TestWrongSuppliedProfileRejected(t *testing.T) {
	for _, test := range []struct {
		name         string
		mutate       func(map[string]any)
		staleVersion bool
	}{
		{name: "stale version with matching declarations", staleVersion: true, mutate: func(profile map[string]any) {
			profile["profileVersion"] = "2026-12-21"
		}},
		{name: "forged bytes with final version label", mutate: func(profile map[string]any) {
			profile["forged"] = true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, root := finalIdentityFixture(t)
			data, err := os.ReadFile(cfg.ProfileFile)
			if err != nil {
				t.Fatal(err)
			}
			profile, err := decodeObject(data)
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(profile)
			forgedBytes, err := json.Marshal(profile)
			if err != nil {
				t.Fatal(err)
			}
			forgedPath := filepath.Join(t.TempDir(), "wrong-profile.json")
			writeTestFile(t, forgedPath, forgedBytes)
			forgedDigest := sha256.Sum256(forgedBytes)
			forgedHash := hex.EncodeToString(forgedDigest[:])

			// Make the native declarations consistently match the wrong file. The
			// controlling file pin must still reject them.
			validation := root["validation"].(map[string]any)
			validation["profile_sha256"] = forgedHash
			if test.staleVersion {
				validation["profile"].(map[string]any)["profileVersion"] = "2026-12-21"
			}
			cfg.ProfileFile = forgedPath
			result := &adapterResult{Checks: []acceptanceCheck{}}
			failed, missing, evidence := normativeProfileChecks(cfg, root, result)
			if !failed || missing || evidence == nil || evidence.SHA256 != forgedHash {
				t.Fatalf("wrong supplied profile accepted: failed=%t missing=%t evidence=%+v checks=%+v", failed, missing, evidence, result.Checks)
			}
			requireAcceptanceCheck(t, *result, "normative_profile_sha256", "fail")
		})
	}
}

func finalIdentityFixture(t *testing.T) (Config, map[string]any) {
	t.Helper()
	directory := t.TempDir()
	schemaPath := filepath.Join(directory, "snapshot-v1.schema.json")
	writeTestFile(t, schemaPath, []byte(`{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Canonical snapshot","type":"object","properties":{}}`))
	sqliteArtifact := writeReferenceArtifact(t, directory, "sqlite")
	postgresArtifact := writeReferenceArtifact(t, directory, "postgres")
	root := referenceReport(t, schemaPath, sqliteArtifact, postgresArtifact)
	nativePath := writeNative(t, root)
	root = decodeNativeFile(t, nativePath)
	cfg := testConfig(nativePath, "dataset_validation")
	cfg.ProfileFile = writeReferenceProfile(t, directory)
	return cfg, root
}
