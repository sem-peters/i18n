package conformance

import "testing"

// TestLanguagesSuite_DOM_004_DOM_011_TR_002 is the executable mapping for
// `make conformance SUITE=languages` (P1-007). With no PostgreSQL DSN, the
// SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly like
// the application_primitives suite; verification legs supply the DSN through
// the adapter.
func TestLanguagesSuite_DOM_004_DOM_011_TR_002(t *testing.T) {
	LanguagesSuite().Run(t)
}
