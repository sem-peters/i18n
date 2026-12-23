package conformance

import "testing"

// TestAPIKeysSuite_AUTH_004_AUTH_007_AUTH_008_API_008 is the executable
// mapping for `make conformance SUITE=api_keys` and
// `make security SUITE=api_keys` (P2-004). With no PostgreSQL DSN, the SQLite
// leg runs and the PostgreSQL parent is an explicit skip, exactly like the
// other suites; verification legs supply the DSN through the adapter.
func TestAPIKeysSuite_AUTH_004_AUTH_007_AUTH_008_API_008(t *testing.T) {
	APIKeysSuite().Run(t)
}
