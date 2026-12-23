// Package composite defines and validates the benchmark_smoke composite
// evidence contract. It validates mechanics only; it never grants performance
// or reference acceptance.
package composite

import "fmt"

const (
	// SchemaVersion identifies the parent result payload inside the common
	// verification envelope.
	SchemaVersion = "i18n.benchmark-smoke-composite.v1"
	// ValidationSchemaVersion identifies this validator's machine-readable
	// output. It is deliberately separate from the parent evidence schema.
	ValidationSchemaVersion = "i18n.benchmark-smoke-composite-validation.v1"

	Kind             = "benchmark"
	Suite            = "benchmark_smoke"
	RunnerSuite      = "benchmark_smoke"
	StorageSuite     = "storage_smoke"
	EvidenceClass    = "p0-006-runner-and-storage-mechanics"
	AcceptanceScope  = "p0-006-mechanics-only"
	PerformanceScope = "not_claimed"

	StatusPass           = "pass"
	StatusFail           = "fail"
	StatusNotEvaluated   = "not_evaluated"
	StatusNotImplemented = "not_implemented"
)

// ChildDescriptor binds one child common summary to its exact identity and
// content. Path may be root-relative or absolute, but resolution and symlink
// evaluation must remain inside the configured evidence root. Root-relative
// paths are preferred so evidence can be moved as one directory.
type ChildDescriptor struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Kind   string `json:"kind"`
	Suite  string `json:"suite"`
}

// ParentResult is the versioned result payload required in the parent common
// summary. It contains descriptors, not copied child pass booleans.
type ParentResult struct {
	SchemaVersion              string          `json:"schema_version"`
	Kind                       string          `json:"kind"`
	Suite                      string          `json:"suite"`
	EvidenceClass              string          `json:"evidence_class"`
	AcceptanceScope            string          `json:"acceptance_scope"`
	PerformanceAcceptance      string          `json:"performance_acceptance"`
	PerformanceTargetsMeasured bool            `json:"performance_targets_measured"`
	ReferenceEvidence          bool            `json:"reference_evidence"`
	Runner                     ChildDescriptor `json:"runner"`
	Storage                    ChildDescriptor `json:"storage"`
}

// NewParentResult constructs the fixed mechanics-only metadata. It does not
// create a common envelope or claim that either child passed.
func NewParentResult(runner, storage ChildDescriptor) ParentResult {
	return ParentResult{
		SchemaVersion: SchemaVersion, Kind: Kind, Suite: Suite,
		EvidenceClass: EvidenceClass, AcceptanceScope: AcceptanceScope,
		PerformanceAcceptance: PerformanceScope, PerformanceTargetsMeasured: false,
		ReferenceEvidence: false, Runner: runner, Storage: storage,
	}
}

// Config identifies the explicitly supplied parent summary and the trust root
// for every referenced child and artifact. The summary flag itself may be
// outside EvidenceRoot; all paths referenced by the summary may not escape it.
type Config struct {
	SummaryPath  string
	EvidenceRoot string
}

// Blocker is one precise reason evidence cannot support a mechanics pass.
// Field uses dotted JSON paths with [backend] or [index] components.
// EvidencePath identifies a file when the blocker concerns file content.
type Blocker struct {
	Status       string `json:"status"`
	Code         string `json:"code"`
	Field        string `json:"field"`
	EvidencePath string `json:"evidence_path,omitempty"`
	Message      string `json:"message"`
	Expected     any    `json:"expected,omitempty"`
	Actual       any    `json:"actual,omitempty"`
}

// Check records an independent evaluation. Actual contains recomputed values
// when the raw format permits them; unavailable values are not replaced by
// producer-supplied booleans or numeric zero.
type Check struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
	Actual any    `json:"actual,omitempty"`
}

// ValidationResult is always mechanics-scoped, including when validation
// fails. ReferenceAcceptance and PerformanceAcceptance are intentional
// non-claims and are not blockers.
type ValidationResult struct {
	SchemaVersion              string    `json:"schema_version"`
	Status                     string    `json:"status"`
	Valid                      bool      `json:"valid"`
	EvidenceClass              string    `json:"evidence_class"`
	AcceptanceScope            string    `json:"acceptance_scope"`
	PerformanceAcceptance      Check     `json:"performance_acceptance"`
	PerformanceTargetsMeasured bool      `json:"performance_targets_measured"`
	ReferenceEvidence          bool      `json:"reference_evidence"`
	ReferenceAcceptance        Check     `json:"reference_acceptance"`
	P0006                      Check     `json:"p0_006"`
	Checks                     []Check   `json:"checks"`
	Blockers                   []Blocker `json:"blockers"`
}

// Validate independently parses and verifies a parent summary, its runner and
// storage children, and all referenced artifacts needed for the mechanics
// checks. Evidence and I/O failures are returned as blockers, not panics or
// trusted zero values.
func Validate(config Config) ValidationResult {
	v := newValidator(config)
	return v.run()
}

// ExitCode maps a validation result to the CLI contract: 0 for an independently
// supported mechanics pass, 1 for failed or unavailable evidence.
func (result ValidationResult) ExitCode() int {
	if result.Status == StatusPass && result.Valid {
		return 0
	}
	return 1
}

// ValidateIdentity checks the fixed parent payload metadata without examining
// any child evidence. It is useful to producers before they write a summary.
func (result ParentResult) ValidateIdentity() error {
	if result.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version = %q, want %q", result.SchemaVersion, SchemaVersion)
	}
	if result.Kind != Kind || result.Suite != Suite {
		return fmt.Errorf("parent identity = %s/%s, want %s/%s", result.Kind, result.Suite, Kind, Suite)
	}
	if result.EvidenceClass != EvidenceClass || result.AcceptanceScope != AcceptanceScope {
		return fmt.Errorf("parent mechanics identity is incorrect")
	}
	if result.PerformanceAcceptance != PerformanceScope || result.PerformanceTargetsMeasured || result.ReferenceEvidence {
		return fmt.Errorf("parent payload makes a forbidden performance or reference claim")
	}
	return nil
}
