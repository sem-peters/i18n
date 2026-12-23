package main

import (
	"sort"
	"strings"

	"github.com/sempeters/i18n/scripts/build/summary"
)

// referenceBackendResults promotes only explicit, independently checked real
// dual-backend evidence. Missing evidence is not a failure of generated content,
// but it always prevents a passed common envelope.
func referenceBackendResults(root map[string]any, result *adapterResult) ([]summary.BackendResult, bool, bool) {
	missing, failed := referenceMetadataProblems(root, false)
	appendReferenceProblemCheck(result, "reference_acceptance_metadata", missing, failed)
	anyMissing := len(missing) != 0
	anyFailed := len(failed) != 0

	value := root["backends"]
	legs, ok := value.([]any)
	if !ok || len(legs) != 2 {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_real_backends", Status: "not_evaluated", Reason: "exactly one real sqlite and one real postgres leg with raw evidence is required"})
		return nil, anyFailed, true
	}

	seen := map[string]bool{}
	usedArtifacts := map[string]bool{}
	backends := make([]summary.BackendResult, 0, 2)
	for _, value := range legs {
		leg, ok := value.(map[string]any)
		if !ok {
			result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_real_backends", Status: "fail", Reason: "backend leg must be an object"})
			return nil, true, anyMissing
		}
		backend, _ := stringValue(leg, "backend")
		if (backend != "sqlite" && backend != "postgres") || seen[backend] {
			result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_real_backends", Status: "fail", Reason: "wrong or duplicate reference backend " + backend})
			return nil, true, anyMissing
		}
		seen[backend] = true
		prefix := "reference_" + backend

		legMissing, legFailed := referenceMetadataProblems(leg, true)
		if status, exists := leg["status"]; !exists {
			legMissing = append(legMissing, "status")
		} else if status != "valid" {
			legFailed = append(legFailed, "status must be valid")
		}
		integration, exists := leg["integration_status"].(string)
		if !exists || strings.TrimSpace(integration) == "" {
			legMissing = append(legMissing, "integration_status")
		} else if strings.Contains(strings.ToLower(integration), "synthetic") {
			legFailed = append(legFailed, "integration_status must identify a real adapter")
		}
		appendReferenceProblemCheck(result, prefix+"_metadata", legMissing, legFailed)
		anyMissing = anyMissing || len(legMissing) != 0
		anyFailed = anyFailed || len(legFailed) != 0

		identityMissing, identityFailed := referenceIdentityProblems(leg, backend)
		appendReferenceProblemCheck(result, prefix+"_identity", identityMissing, identityFailed)
		anyMissing = anyMissing || len(identityMissing) != 0
		anyFailed = anyFailed || len(identityFailed) != 0

		commonResult, evidenceMissing, evidenceFailed := referenceRawResult(leg, backend, result.Artifacts, usedArtifacts)
		appendReferenceProblemCheck(result, prefix+"_raw_evidence", evidenceMissing, evidenceFailed)
		anyMissing = anyMissing || len(evidenceMissing) != 0
		anyFailed = anyFailed || len(evidenceFailed) != 0
		if len(legMissing) != 0 || len(legFailed) != 0 || len(identityMissing) != 0 || len(identityFailed) != 0 || len(evidenceMissing) != 0 || len(evidenceFailed) != 0 {
			continue
		}
		backends = append(backends, summary.BackendResult{Backend: backend, Status: summary.StatusPassed, Result: jsonRaw(commonResult)})
	}
	if !seen["sqlite"] || !seen["postgres"] {
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_real_backends", Status: "not_evaluated", Reason: "both real sqlite and real postgres legs are required"})
		anyMissing = true
	}
	if anyFailed || anyMissing {
		return nil, anyFailed, anyMissing
	}
	sort.Slice(backends, func(i, j int) bool {
		if backends[i].Backend == backends[j].Backend {
			return false
		}
		return backends[i].Backend == "sqlite"
	})
	return backends, false, false
}

func referenceMetadataProblems(object map[string]any, realBackend bool) (missing, failed []string) {
	for _, key := range []string{"acceptance_eligible", "reference_evidence"} {
		value, exists := object[key]
		if !exists {
			missing = append(missing, key)
			continue
		}
		boolean, ok := value.(bool)
		if !ok || !boolean {
			failed = append(failed, key+" must be true")
		}
	}
	value, exists := object["synthetic"]
	if !exists {
		missing = append(missing, "synthetic")
	} else if boolean, ok := value.(bool); !ok || boolean {
		failed = append(failed, "synthetic must be false")
	}
	if realBackend {
		value, exists := object["real_backend"]
		if !exists {
			missing = append(missing, "real_backend")
		} else if boolean, ok := value.(bool); !ok || !boolean {
			failed = append(failed, "real_backend must be true")
		}
	}
	performance, exists := object["performance_status"]
	if !exists {
		missing = append(missing, "performance_status")
	} else if text, ok := performance.(string); !ok || text != "measured" {
		failed = append(failed, "performance_status must be measured")
	}
	acceptance, exists := object["acceptance_status"]
	if !exists {
		missing = append(missing, "acceptance_status")
	} else if text, ok := acceptance.(string); !ok || !clearReferenceStatus(text) {
		failed = append(failed, "acceptance_status must clearly pass")
	}
	return missing, failed
}

func clearReferenceStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pass", "passed", "eligible", "accepted", "valid", "measured", "reference_dataset_acceptance_passed":
		return true
	default:
		return false
	}
}

func referenceIdentityProblems(leg map[string]any, backend string) (missing, failed []string) {
	identityValue, exists := leg["identity"]
	if !exists {
		return []string{"identity"}, nil
	}
	identity, ok := identityValue.(map[string]any)
	if !ok {
		return nil, []string{"identity must be an object"}
	}
	if value, exists := identity["backend"]; !exists {
		missing = append(missing, "identity.backend")
	} else if value != backend {
		failed = append(failed, "identity.backend does not match leg")
	}
	if value, exists := identity["synthetic"]; !exists {
		missing = append(missing, "identity.synthetic")
	} else if boolean, ok := value.(bool); !ok || boolean {
		failed = append(failed, "identity.synthetic must be false")
	}
	for _, key := range []string{"server_version", "node"} {
		if value, exists := identity[key]; !exists {
			missing = append(missing, "identity."+key)
		} else if text, ok := value.(string); !ok || strings.TrimSpace(text) == "" {
			failed = append(failed, "identity."+key+" must be nonempty")
		}
	}
	datasetValue, exists := identity["dataset"]
	if !exists {
		return missing, failed
	}
	dataset, ok := datasetValue.(map[string]any)
	if !ok {
		return missing, append(failed, "identity.dataset must be an object")
	}
	for _, key := range []string{"schema", "content_sha256"} {
		if value, exists := dataset[key]; !exists {
			missing = append(missing, "identity.dataset."+key)
		} else if text, ok := value.(string); !ok || strings.TrimSpace(text) == "" {
			failed = append(failed, "identity.dataset."+key+" must be nonempty")
		}
	}
	for _, check := range []struct {
		key  string
		want int64
	}{
		{"profile_schema_version", 1},
		{"total_values", 20000000},
		{"environment_value_count", 200000},
		{"namespace_value_count", 4000},
	} {
		if _, exists := dataset[check.key]; !exists {
			missing = append(missing, "identity.dataset."+check.key)
		} else if actual, ok := intValue(dataset, check.key); !ok || actual != check.want {
			failed = append(failed, "identity.dataset."+check.key+" has wrong reference value")
		}
	}
	for _, check := range []struct {
		key  string
		want string
	}{
		{"seed", normativeProfileSeed},
		{"profile_version", normativeProfileVersion},
		{"profile_sha256", normativeProfileSHA256},
		{"shape", "reference"},
	} {
		if value, exists := dataset[check.key]; !exists {
			missing = append(missing, "identity.dataset."+check.key)
		} else if value != check.want {
			failed = append(failed, "identity.dataset."+check.key+" has wrong reference value")
		}
	}
	return missing, failed
}

func referenceRawResult(leg map[string]any, backend string, verified []fileEvidence, used map[string]bool) (map[string]any, []string, []string) {
	var missing, failed []string
	rawValue, exists := leg["result"]
	if !exists {
		return nil, []string{"result"}, nil
	}
	raw, ok := rawValue.(map[string]any)
	if !ok || len(raw) == 0 {
		return nil, nil, []string{"result must be a nonempty object"}
	}
	samplesValue, exists := raw["raw_samples"]
	if !exists {
		return nil, []string{"result.raw_samples"}, nil
	}
	samples, ok := samplesValue.(map[string]any)
	if !ok {
		return nil, nil, []string{"result.raw_samples must be an object"}
	}
	records, recordsOK := intValue(samples, "records")
	if recordsOK && records <= 0 {
		failed = append(failed, "result.raw_samples.records must be positive")
	} else if !recordsOK {
		missing = append(missing, "result.raw_samples.records")
	}
	if included, exists := samples["included"]; !exists {
		missing = append(missing, "result.raw_samples.included")
	} else if boolean, ok := included.(bool); !ok || !boolean {
		failed = append(failed, "result.raw_samples.included must be true")
	}
	if format, exists := samples["format"]; !exists {
		missing = append(missing, "result.raw_samples.format")
	} else if format != "ndjson" {
		failed = append(failed, "result.raw_samples.format must be ndjson")
	}
	sampleHash, _ := stringValue(samples, "sha256")
	if sampleHash == "" {
		missing = append(missing, "result.raw_samples.sha256")
	}
	for _, key := range []string{"operations_completed", "p95_nanos"} {
		value, ok := intValue(raw, key)
		if !ok {
			missing = append(missing, "result."+key)
		} else if value <= 0 {
			failed = append(failed, "result."+key+" must be positive")
		}
	}

	artifactValue, exists := leg["raw_artifacts"]
	if !exists {
		return nil, missing, failed
	}
	declared, ok := artifactValue.([]any)
	if !ok || len(declared) == 0 {
		missing = append(missing, "raw_artifacts")
		return nil, missing, failed
	}
	artifacts := make([]fileEvidence, 0, len(declared))
	matchedSamples := false
	for _, value := range declared {
		object, ok := value.(map[string]any)
		if !ok {
			failed = append(failed, "raw artifact must be an object")
			continue
		}
		path, _ := stringValue(object, "path")
		hash, _ := stringValue(object, "sha256")
		found := false
		for _, evidence := range verified {
			if evidence.Role != "native-artifact" || evidence.Path != redactText(path) || evidence.SHA256 != hash {
				continue
			}
			found = true
			if evidence.Bytes <= 0 {
				failed = append(failed, "raw artifact must be nonempty")
			}
			if used[evidence.ResolvedPath] {
				failed = append(failed, "sqlite and postgres must not reuse the same raw artifact")
			}
			used[evidence.ResolvedPath] = true
			evidence.Backend = backend
			artifacts = append(artifacts, evidence)
			if hash == sampleHash {
				matchedSamples = true
			}
			break
		}
		if !found {
			failed = append(failed, "raw artifact path/hash was not independently verified")
		}
	}
	if sampleHash != "" && !matchedSamples {
		failed = append(failed, "result.raw_samples.sha256 does not match a verified leg artifact")
	}
	if len(missing) != 0 || len(failed) != 0 {
		return nil, missing, failed
	}
	integration, _ := stringValue(leg, "integration_status")
	return map[string]any{
		"native_backend": backend, "integration_status": redactText(integration),
		"real_backend": true, "synthetic": false,
		"acceptance_eligible": true, "acceptance_status": "passed",
		"performance_status": "measured", "reference_evidence": true,
		"identity": redactJSON(leg["identity"]), "raw_result": redactJSON(raw),
		"raw_artifacts": artifacts,
	}, nil, nil
}

func appendReferenceProblemCheck(result *adapterResult, id string, missing, failed []string) {
	check := acceptanceCheck{ID: id, Status: "pass", Reason: "explicit reference metadata and raw evidence verified"}
	if len(missing) != 0 {
		check.Status = "not_evaluated"
		check.Reason = "missing required reference evidence: " + strings.Join(missing, ", ")
	}
	if len(failed) != 0 {
		check.Status = "fail"
		check.Reason = "invalid reference evidence: " + strings.Join(failed, ", ")
	}
	if len(missing) != 0 || len(failed) != 0 {
		check.Actual = map[string]any{"missing": missing, "invalid": failed}
	}
	result.Checks = append(result.Checks, check)
}
