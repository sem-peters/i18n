package conformance

import "testing"

// TestAtomicCopySuite_DFF_003_DFF_004_DFF_005_DFF_006 is the executable
// mapping for `make conformance SUITE=atomic_copy` (P4-006, REQ DFF-003,
// DFF-004, DFF-005, DFF-006, RT-003, API-008, AUTH-003). With no PostgreSQL
// DSN the SQLite leg runs and the PostgreSQL parent is an explicit skip,
// exactly like the sibling suites; verification legs supply the DSN through
// the adapter.
func TestAtomicCopySuite_DFF_003_DFF_004_DFF_005_DFF_006(t *testing.T) {
	AtomicCopySuite().Run(t)
}
