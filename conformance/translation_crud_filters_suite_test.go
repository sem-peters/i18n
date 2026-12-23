package conformance

import "testing"

// TestTranslationCRUDFiltersSuite_DOM_007_DOM_012 is the executable mapping
// for `make conformance SUITE=translation_crud_filters` (P2-007, REQ DOM-007,
// DOM-010, DOM-012, API-008). With no PostgreSQL DSN the SQLite leg runs and
// the PostgreSQL parent is an explicit skip, exactly like the translation
// semantics suite; verification legs supply the DSN through the adapter.
func TestTranslationCRUDFiltersSuite_DOM_007_DOM_012(t *testing.T) {
	TranslationCRUDFiltersSuite().Run(t)
}
