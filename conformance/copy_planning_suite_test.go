package conformance

import "testing"

// TestCopyPlanningSuite_DFF_003_DOM_006 is the executable mapping for
// `make conformance SUITE=copy_planning` (P4-004, REQ DFF-003, DOM-006). With
// no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling suites; verification legs supply
// the DSN through the adapter.
func TestCopyPlanningSuite_DFF_003_DOM_006(t *testing.T) {
	CopyPlanningSuite().Run(t)
}
