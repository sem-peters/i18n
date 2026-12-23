package conformance

import "testing"

// TestCanonicalExportsSuite_API_002_API_007 is the executable mapping for
// `make conformance SUITE=canonical_exports` (P3-003, REQ API-002, API-007).
// With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling translation suites; verification
// legs supply the DSN through the adapter.
func TestCanonicalExportsSuite_API_002_API_007(t *testing.T) {
	CanonicalExportsSuite().Run(t)
}
