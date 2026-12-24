// Package reference implements the P4-010 reference 200,000-value copy and
// exact-replace benchmark legs (DFF-006, DFF-007, PERF-004, PERF-005; ADR-0059).
//
// The package drives the REAL P4-006 apply flow (Service.PreviewPreviousCopy +
// Service.ApplyPreviousCopy) and the REAL P4-007 apply flow
// (Service.PreviewExactReplace + Service.ApplyExactReplace) over the real
// production migrations on both backends, inside the runner's large-operation
// mechanics (benchmark/runner.RunLargeOperation), and attaches the resource
// evidence the reference envelope requires: write-lock hold windows (via the
// additive translations ApplyTxHooks instrumentation), per-operation temporary
// storage peaks, PERF-004 cgroup memory evaluations, backend compaction and
// fresh desired-state database sizes, atomicity proofs by independent reads,
// and durable post-commit outbox event counts.
//
// Scope (recorded in ADR-0059): one reference application (app00) carrying the
// complete reference structure — 20 locales in profile order, 50 namespaces,
// 4 environments in profile order. One environment is one operation's scope
// (50 namespaces × 200 keys × 20 locales = 200,000 values, per
// docs/contract/benchmark-profile-v1.json). The copy target environment starts
// empty and is mirrored from its immediate predecessor (a maximal 200,000-value
// apply); the exact-replace target starts empty and receives the complete
// generated desired-state payload for the same environment.
package reference

import (
	"github.com/sempeters/i18n/benchmark/runner"
)

// Suite names registered in scripts/build/summary/policy.go.
const (
	SuiteReferenceCopy         = "reference_copy"
	SuiteReferenceExactReplace = "reference_exact_replace"
)

// Reference scope coordinates (docs/contract/benchmark-profile-v1.json).
const (
	// ApplicationSlug is the single reference application loaded per leg.
	ApplicationSlug = "app00"
	// ApplicationIndex is the generator index of ApplicationSlug.
	ApplicationIndex = 0
	// SourceEnvironmentIndex is the generator index of the copy source
	// environment ("staging" — the immediate predecessor of the target).
	SourceEnvironmentIndex = 1
	// TargetEnvironmentIndex is the generator index of the operation target
	// environment ("qa").
	TargetEnvironmentIndex = 2
	// ReferenceValueCount is one environment's value count (50×200×20).
	ReferenceValueCount = 200000
)

// OperationForSuite maps a registered suite name to its large operation.
func OperationForSuite(suite string) (runner.LargeOperation, bool) {
	switch suite {
	case SuiteReferenceCopy:
		return runner.LargeOperationCopy, true
	case SuiteReferenceExactReplace:
		return runner.LargeOperationExactReplace, true
	default:
		return "", false
	}
}

// RequirementIDsForSuite returns the policy-exact requirement set of a suite
// (scripts/build/summary/policy.go registry).
func RequirementIDsForSuite(suite string) []string {
	switch suite {
	case SuiteReferenceCopy:
		return []string{"DFF-006", "PERF-004", "PERF-005"}
	case SuiteReferenceExactReplace:
		return []string{"DFF-006", "DFF-007", "PERF-004", "PERF-005"}
	default:
		return nil
	}
}
