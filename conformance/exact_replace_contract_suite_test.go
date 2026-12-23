package conformance

import "testing"

// TestExactReplaceContractSuite is the executable mapping for
// `make security SUITE=exact_replace_contract` (P3-006, REQ API-005, API-008,
// AUTH-003, DFF-004, DFF-007, DOM-011). With no PostgreSQL DSN the SQLite
// leg runs and the PostgreSQL parent is an explicit skip, exactly like the
// sibling suites; verification legs supply the DSN through the adapter.
func TestExactReplaceContractSuite_API_005_API_008_AUTH_003_DFF_004_DFF_007_DOM_011(t *testing.T) {
	ExactReplaceContractSuite().Run(t)
}
