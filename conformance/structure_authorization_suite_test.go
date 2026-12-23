package conformance

import "testing"

// TestStructureAuthorizationSuite_AUTH_003_DOM_001_API_001 is the executable
// mapping for `make security SUITE=structure_authorization` (P2-014, REQ
// AUTH-003, DOM-001, API-001). With no PostgreSQL DSN the SQLite leg runs and
// the PostgreSQL parent is an explicit skip, exactly like the sibling suites;
// verification legs supply the DSN through the adapter.
func TestStructureAuthorizationSuite_AUTH_003_DOM_001_API_001(t *testing.T) {
	StructureAuthorizationSuite().Run(t)
}
