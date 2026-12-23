package conformance

import "testing"

// TestCanonicalTranslationAPISuite_API_001_API_006_API_008_AUTH_003 is the
// executable mapping for `make conformance SUITE=canonical_translation_api`
// (P2-009, REQ API-001, API-006, API-008, AUTH-003). With no PostgreSQL DSN
// the SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly
// like the sibling translation suites; verification legs supply the DSN
// through the adapter.
func TestCanonicalTranslationAPISuite_API_001_API_006_API_008_AUTH_003(t *testing.T) {
	CanonicalTranslationAPISuite().Run(t)
}
