package conformance

import "testing"

// TestCopyOutboxIntegrationSuite_RT_003_DFF_006 is the executable mapping for
// `make conformance SUITE=copy_outbox_integration` (P4-006, REQ RT-003,
// DFF-005, DFF-006, DOM-011, API-002). With no PostgreSQL DSN the SQLite leg
// runs and the PostgreSQL parent is an explicit skip, exactly like the
// sibling suites; verification legs supply the DSN through the adapter.
func TestCopyOutboxIntegrationSuite_RT_003_DFF_006(t *testing.T) {
	CopyOutboxIntegrationSuite().Run(t)
}
