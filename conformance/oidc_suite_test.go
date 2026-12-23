package conformance

import "testing"

// TestOIDCSuite_AUTH_001_SEC_001 is the executable mapping for
// `make security SUITE=oidc` (P1-004). With no PostgreSQL DSN, the SQLite leg
// runs and the PostgreSQL parent is an explicit skip, exactly like the other
// suites; verification legs supply the DSN through the adapter.
func TestOIDCSuite_AUTH_001_SEC_001(t *testing.T) {
	OIDCSuite().Run(t)
}
