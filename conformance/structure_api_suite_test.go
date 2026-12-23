package conformance

import "testing"

// TestStructureAPISuite_API_001_API_008_AUTH_003_DOM_001_DOM_004_DOM_005_DOM_006
// is the executable mapping for `make conformance SUITE=structure_api`
// (P2-014, REQ API-001, API-008, AUTH-003, DOM-001, DOM-004, DOM-005, DOM-006).
// With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling suites; verification legs supply the
// DSN through the adapter.
func TestStructureAPISuite_API_001_API_008_AUTH_003_DOM_001_DOM_004_DOM_005_DOM_006(t *testing.T) {
	StructureAPISuite().Run(t)
}
