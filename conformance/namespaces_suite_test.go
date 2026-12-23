package conformance

import "testing"

// TestNamespacesSuite_DOM_005_DOM_011 is the executable mapping for `make
// conformance SUITE=namespaces` (P1-008). With no PostgreSQL DSN, the SQLite
// leg runs and the PostgreSQL parent is an explicit skip, exactly like the
// application_primitives suite; verification legs supply the DSN through the
// adapter.
func TestNamespacesSuite_DOM_005_DOM_011(t *testing.T) {
	NamespacesSuite().Run(t)
}
