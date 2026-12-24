package reference

import (
	"fmt"

	"github.com/sempeters/i18n/benchmark/runner"
)

// MergeRoot builds the root native report of one suite invocation from its two
// leg reports. The aggregation is deliberately conservative: the root claims
// acceptance only when both legs completed validly and every leg claims
// acceptance; any miss or technical failure propagates as a blocker.
func MergeRoot(suite string, profile ProfileIdentity, legs []LegReport) RootReport {
	root := RootReport{
		Suite:          suite,
		Kind:           "benchmark",
		Mode:           runner.ModeReference,
		RequirementIDs: RequirementIDsForSuite(suite),
		Synthetic:      false,
		Hardware:       legs[0].Hardware,
		Profile: profileEvidence{
			Path:                  profile.Path,
			SHA256:                profile.SHA256,
			Seed:                  profile.Seed,
			ProfileVersion:        profile.ProfileVersion,
			VerifiedAgainstPinned: true,
		},
		Dataset:  legs[0].Dataset,
		Backends: legs,
	}
	if len(legs) > 1 {
		// Both legs scanned the same deterministic dataset; publish the slower
		// (uncached) scan duration when they differ.
		if legs[1].Dataset.ScanDurationNanos > root.Dataset.ScanDurationNanos {
			root.Dataset.ScanDurationNanos = legs[1].Dataset.ScanDurationNanos
		}
		root.Dataset.CacheHit = root.Dataset.CacheHit && legs[1].Dataset.CacheHit
	}
	allValid := true
	allEligible := true
	allReference := true
	allMeasured := true
	allPassed := true
	var blockers []string
	var limitations []string
	for _, leg := range legs {
		if leg.Status != "valid" {
			allValid = false
		}
		if !leg.AcceptanceEligible {
			allEligible = false
		}
		if !leg.ReferenceEvidence {
			allReference = false
		}
		if leg.PerformanceStatus != "measured" {
			allMeasured = false
		}
		if leg.AcceptanceStatus != "passed" {
			allPassed = false
		}
		if leg.Synthetic {
			root.Synthetic = true
			root.Mode = runner.ModeSmoke
		}
		blockers = append(blockers, leg.Blockers...)
		limitations = append(limitations, leg.Limitations...)
		if leg.Error != "" {
			blockers = append(blockers, fmt.Sprintf("%s leg error: %s", leg.Backend, leg.Error))
		}
	}
	root.Status = "valid"
	if !allValid {
		root.Status = "invalid"
	}
	root.AcceptanceEligible = allValid && allEligible && allReference && allPassed
	root.ReferenceEvidence = allReference
	root.PerformanceStatus = "measured"
	if !allMeasured {
		root.PerformanceStatus = "not_measured"
	}
	root.AcceptanceStatus = "passed"
	if !root.AcceptanceEligible {
		root.AcceptanceStatus = "blocked"
	}
	root.Blockers = dedupeStrings(blockers)
	root.Limitations = dedupeStrings(append(limitations,
		"DFF-006 budgets are calibrated for equivalent 2-vCPU/4-GiB reference nodes; this sandbox hardware differs and is published in hardware per the coordinator honest-measurement ruling (ADR-0059); any missed target is recorded as a blocker, never hidden or weakened",
	))
	for _, leg := range legs {
		if leg.Backend == "sqlite" {
			root.Limitations = append(root.Limitations,
				"embedded SQLite memory mapping: the application and database engine share one process, so the application cgroup boundary contains the dominant database memory by construction; the database boundary is a real holder process keeping the leg snapshot database file open; both components are published raw per sample and combined as their sum per PERF-004 (ADR-0059)")
			break
		}
	}
	if root.Status != "valid" && root.Error == "" {
		root.Error = "one or more legs did not complete a valid measurement"
	}
	return root
}

// dedupeStrings returns the unique strings in order.
func dedupeStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
