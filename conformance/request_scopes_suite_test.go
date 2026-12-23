package conformance

import "testing"

// TestRequestScopesSuite_AUTH_009_API_001 is the executable mapping for
// `make security SUITE=request_scopes` (P2-005). With no PostgreSQL DSN, the
// SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly like
// the other suites; verification legs supply the DSN through the adapter.
func TestRequestScopesSuite_AUTH_009_API_001(t *testing.T) {
	RequestScopesSuite().Run(t)
}
