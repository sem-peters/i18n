package conformance

import "testing"

// TestDelegationSuite_AUTH_005_AUTH_006_API_008_OPS_004 is the executable
// mapping for `make security SUITE=delegation` (P2-003). With no PostgreSQL
// DSN, the SQLite leg runs and the PostgreSQL parent is an explicit skip,
// exactly like the other suites; verification legs supply the DSN through
// the adapter.
func TestDelegationSuite_AUTH_005_AUTH_006_API_008_OPS_004(t *testing.T) {
	DelegationSuite().Run(t)
}
