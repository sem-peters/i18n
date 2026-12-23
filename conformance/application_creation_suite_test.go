package conformance

import "testing"

// TestApplicationCreationSuite_DOM_003_AUTH_004_AUTH_010_OPS_004_API_001_API_008
// is the executable mapping for `make conformance SUITE=application_creation`
// and `make security SUITE=application_creation` (P2-013, REQ DOM-003,
// AUTH-004, AUTH-010, OPS-004, API-001, API-008). With no PostgreSQL DSN the
// SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly like
// the sibling suites; verification legs supply the DSN through the adapter.
func TestApplicationCreationSuite_DOM_003_AUTH_004_AUTH_010_OPS_004_API_001_API_008(t *testing.T) {
	ApplicationCreationSuite().Run(t)
}
