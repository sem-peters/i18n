package conformance

import "testing"

// TestBulkUpsertSuite_API_004_API_006_API_008_DOM_013 is the executable
// mapping for `make conformance SUITE=bulk_upsert` (P3-005, REQ API-004,
// API-006, API-008, DOM-013). With no PostgreSQL DSN the SQLite leg runs and
// the PostgreSQL parent is an explicit skip, exactly like the sibling
// translation suites; verification legs supply the DSN through the adapter.
func TestBulkUpsertSuite_API_004_API_006_API_008_DOM_013(t *testing.T) {
	BulkUpsertSuite().Run(t)
}
