package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/sempeters/i18n/scripts/build/summary"
)

// referenceLargeRequirements is the policy-exact requirement set of the P4-010
// reference large-operation suites (scripts/build/summary/policy.go).
var referenceLargeRequirements = map[string][]string{
	"reference_copy":          {"DFF-006", "PERF-004", "PERF-005"},
	"reference_exact_replace": {"DFF-006", "DFF-007", "PERF-004", "PERF-005"},
}

// adaptReferenceLargeOperation adapts one P4-010 reference large-operation
// native report (reference_copy | reference_exact_replace) into the common
// envelope. It independently verifies the normative profile binding, the root
// acceptance metadata, both real backend legs (identity, raw samples, raw
// artifacts), the policy-required ten runs per leg, every per-target
// evaluation, and the PERF-004 memory evidence. A native report that honestly
// declares unmet targets (acceptance_eligible=false with blockers) produces a
// FAILED envelope carrying those blockers — never a passed one, never a
// hidden miss (the coordinator honest-measurement ruling, ADR-0059).
func adaptReferenceLargeOperation(cfg Config, root map[string]any, envelope *summary.Envelope, result *adapterResult, suite string) error {
	requirements, ok := referenceLargeRequirements[suite]
	if !ok {
		return adaptationError("wrong_suite", "unsupported reference large-operation suite %q", suite)
	}
	if err := requireRequirements(result.RequirementIDs, requirements); err != nil {
		return err
	}
	mode, _ := stringValue(root, "mode")
	if mode != "reference" {
		// Developer smoke dry-run reports are mechanics evidence only.
		result.AcceptanceScope = "developer-smoke-only"
		setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "acceptance_smoke_only",
			"native smoke dry-run mechanics completed; smoke legs are not reference acceptance evidence")
		result.Checks = append(result.Checks, acceptanceCheck{ID: "reference_acceptance", Status: "not_evaluated", Reason: "developer smoke dry-run is explicitly non-acceptance evidence"})
		return nil
	}

	// The normative profile file must hash to the pinned constant.
	if cfg.ProfileFile != "" {
		data, err := readFile(cfg.ProfileFile)
		if err != nil {
			return adaptationError("profile_read_failed", "read normative profile: %v", err)
		}
		digest := sha256.Sum256(data)
		sum := hex.EncodeToString(digest[:])
		if sum != normativeProfileSHA256 {
			return adaptationError("wrong_profile", "supplied profile sha256 %s does not match the pinned %s", sum, normativeProfileSHA256)
		}
		evidence, err := makeFileEvidence(cfg.ProfileFile, "", "normative-profile", "", data)
		if err != nil {
			return adaptationError("profile_evidence_failed", "hash normative profile: %v", err)
		}
		result.Profile = &evidence
		result.Checks = append(result.Checks, acceptanceCheck{ID: "normative_profile", Status: "pass", Reason: "supplied profile hashes to the pinned normative profile", Actual: map[string]string{"sha256": sum}})
	}

	// Root acceptance metadata.
	missing, failed := referenceMetadataProblems(root, false)
	appendReferenceProblemCheck(result, "reference_acceptance_metadata", missing, failed)

	// Honest-miss path: the native report declares unmet targets with
	// blockers. The envelope fails and carries them verbatim.
	if eligible, ok := boolValue(root, "acceptance_eligible"); ok && !eligible {
		blockers := stringArrayValue(root, "blockers")
		message := "one or more DFF-006/PERF-004 targets were not met on this hardware and are recorded as blockers per the coordinator honest-measurement ruling (ADR-0059)"
		if len(blockers) != 0 {
			message += ": " + strings.Join(blockers, "; ")
		}
		setNonPass(envelope, result, summary.StatusFailed, "reference_target_blocker_recorded", "reference_target_blocker_recorded", message)
		result.Checks = append(result.Checks, acceptanceCheck{ID: "target_blockers", Status: "fail", Reason: message, Actual: map[string]any{"blockers": blockers}})
		return nil
	}
	if len(failed) != 0 {
		setNonPass(envelope, result, summary.StatusFailed, "reference_acceptance_failed", "reference_acceptance_failed",
			"native root acceptance metadata is invalid: "+strings.Join(failed, "; "))
		return nil
	}
	if len(missing) != 0 {
		result.AcceptanceScope = "reference-evidence-incomplete"
		setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "reference_evidence_not_implemented",
			"native root acceptance metadata is incomplete: "+strings.Join(missing, ", "))
		return nil
	}

	// Both real backend legs with independently verified identity, raw
	// samples, and raw artifacts.
	backendResults, backendFailed, backendMissing := referenceBackendResults(root, result)

	// Additional P4-010 leg checks: the policy-required ten runs, every
	// per-target evaluation passing, and the PERF-004 memory evidence.
	legsValue, ok := root["backends"].([]any)
	if !ok {
		return adaptationError("wrong_backend", "native backends is not an array")
	}
	extraFailed := false
	extraMissing := false
	for _, value := range legsValue {
		leg, ok := value.(map[string]any)
		if !ok {
			extraFailed = true
			continue
		}
		backend, _ := stringValue(leg, "backend")
		prefix := "reference_" + backend
		legResult, ok := leg["result"].(map[string]any)
		if !ok {
			extraMissing = true
			continue
		}
		if runs, ok := intValue(legResult, "runs_completed"); !ok || runs != 10 {
			extraFailed = true
			result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_ten_runs", Status: "fail", Reason: fmt.Sprintf("runs_completed %v, want the policy-required 10", legResult["runs_completed"])})
		} else {
			result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_ten_runs", Status: "pass", Reason: "ten measured runs published"})
		}
		targets, ok := legResult["targets"].(map[string]any)
		if !ok || len(targets) == 0 {
			extraMissing = true
			result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_targets", Status: "not_evaluated", Reason: "per-target evaluations are missing"})
		} else {
			for name, raw := range targets {
				target, ok := raw.(map[string]any)
				if !ok {
					extraFailed = true
					continue
				}
				status, _ := stringValue(target, "status")
				if status != "pass" {
					extraFailed = true
					reason, _ := stringValue(target, "reason")
					result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_target_" + name, Status: "fail", Reason: reason})
				}
			}
			if !extraFailed {
				result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_targets", Status: "pass", Reason: "every DFF-006/PERF-004 target evaluation passed"})
			}
		}
		mem, ok := legResult["memory"].(map[string]any)
		if !ok {
			extraMissing = true
			result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_memory", Status: "not_evaluated", Reason: "PERF-004 memory evidence is missing"})
		} else {
			for _, phase := range []string{"load", "idle"} {
				phaseEval, ok := mem[phase].(map[string]any)
				if !ok {
					extraMissing = true
					continue
				}
				eligible, _ := boolValue(phaseEval, "eligible")
				status, _ := stringValue(phaseEval, "status")
				if !eligible || status != "pass" {
					extraFailed = true
					result.Checks = append(result.Checks, acceptanceCheck{ID: prefix + "_memory_" + phase, Status: "fail", Reason: fmt.Sprintf("%s memory evaluation eligible=%v status=%q", phase, eligible, status)})
				}
			}
		}
	}
	if extraFailed || backendFailed {
		setNonPass(envelope, result, summary.StatusFailed, "reference_target_blocker_recorded", "reference_target_blocker_recorded",
			"one or more reference large-operation targets or leg checks failed; see result.checks for the recorded blockers")
		return nil
	}
	if extraMissing || backendMissing {
		result.AcceptanceScope = "reference-evidence-incomplete"
		setNonPass(envelope, result, summary.StatusNotImplemented, outcomeMechanicsCompleted, "reference_evidence_not_implemented",
			"reference large-operation evidence is incomplete; see result.checks")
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
		"Passed scope is bounded to the supplied real sqlite/postgres reference identities, acceptance metadata, per-target evaluations, PERF-004 memory evaluations, and hashed raw result artifacts; no synthetic leg was promoted.")
	return nil
}

// stringArrayValue returns a root string array field as []string.
func stringArrayValue(object map[string]any, key string) []string {
	value, ok := object[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(value))
	for _, item := range value {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
