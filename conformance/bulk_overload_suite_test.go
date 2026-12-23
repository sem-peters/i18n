package conformance

import "testing"

// TestBulkOverloadSuite_SEC_004_PERF_002 is the executable mapping for
// `make security SUITE=bulk_overload` (P3-008, REQ SEC-004, PERF-002). With
// no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling translation suites; verification
// legs supply the DSN through the adapter.
func TestBulkOverloadSuite_SEC_004_PERF_002(t *testing.T) {
	BulkOverloadSuite().Run(t)
}
