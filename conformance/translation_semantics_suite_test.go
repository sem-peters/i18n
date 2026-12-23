package conformance

import "testing"

// TestTranslationSemanticsSuite_DOM_007_DOM_013 is the executable mapping for
// `make conformance SUITE=translation_semantics` (P2-006, REQ DOM-007, DOM-008,
// DOM-009, DOM-011, DOM-013). With no PostgreSQL DSN, the SQLite leg runs and
// the PostgreSQL parent is an explicit skip, exactly like the environments
// suite; verification legs supply the DSN through the adapter.
func TestTranslationSemanticsSuite_DOM_007_DOM_013(t *testing.T) {
	TranslationSemanticsSuite().Run(t)
}
