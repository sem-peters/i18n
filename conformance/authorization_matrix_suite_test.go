package conformance

import "testing"

// TestAuthorizationMatrixSuite_AUTH_002_AUTH_003_AUTH_010 is the executable
// mapping for `make conformance SUITE=authorization_matrix` and
// `make security SUITE=authorization_matrix` (P2-001). With no PostgreSQL
// DSN, the SQLite leg runs and the PostgreSQL parent is an explicit skip,
// exactly like the other suites; verification legs supply the DSN through
// the adapter.
func TestAuthorizationMatrixSuite_AUTH_002_AUTH_003_AUTH_010(t *testing.T) {
	AuthorizationMatrixSuite().Run(t)
}

// TestWriteIdempotencySuite_API_008 is the executable mapping for
// `make conformance SUITE=write_idempotency` (P2-001).
func TestWriteIdempotencySuite_API_008(t *testing.T) {
	WriteIdempotencySuite().Run(t)
}

// TestPublicLogoutSuite_API_008 is the executable mapping for
// `make security SUITE=public_logout` (P2-001).
func TestPublicLogoutSuite_API_008(t *testing.T) {
	PublicLogoutSuite().Run(t)
}
