package conformance

import "testing"

// TestLocalSessionsSuite_AUTH_001_SEC_001_SEC_003 is the executable mapping
// for `make security SUITE=local_sessions` (P1-003). With no PostgreSQL DSN,
// the SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly
// like the harness smoke, config, and migrations suites; verification legs
// supply the DSN through the adapter.
func TestLocalSessionsSuite_AUTH_001_SEC_001_SEC_003(t *testing.T) {
	LocalSessionsSuite().Run(t)
}
