package conformance

import "testing"

// TestLocaleJSONExportsSuite_API_007 is the executable mapping for
// `make conformance SUITE=locale_json_exports` (P3-004, REQ API-007).
// With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling export suites; verification legs
// supply the DSN through the adapter.
func TestLocaleJSONExportsSuite_API_007(t *testing.T) {
	LocaleJSONExportsSuite().Run(t)
}
