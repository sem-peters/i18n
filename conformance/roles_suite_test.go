package conformance

import "testing"

// TestRolesSuite_AUTH_004_API_008 is the executable mapping for
// `make conformance SUITE=roles` (P2-002). With no PostgreSQL DSN, the
// SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly
// like the other suites; verification legs supply the DSN through the
// adapter.
func TestRolesSuite_AUTH_004_API_008(t *testing.T) {
	RolesSuite().Run(t)
}
