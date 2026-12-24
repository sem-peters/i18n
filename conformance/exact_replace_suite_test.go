package conformance

import "testing"

// TestExactReplaceSuite is the executable mapping for
// `make conformance SUITE=exact_replace` and `make security SUITE=exact_replace`
// (P4-007, REQ API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007,
// RT-003). With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL
// parent is an explicit skip, exactly like the sibling suites; verification
// legs supply the DSN through the adapter.
func TestExactReplaceSuite(t *testing.T) {
	ExactReplaceSuite().Run(t)
}
