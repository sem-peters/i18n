package conformance

import "testing"

// TestEnvironmentsSuite_DOM_006_DOM_011 is the executable mapping for `make
// conformance SUITE=environments` (P1-009). With no PostgreSQL DSN, the
// SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly like
// the namespaces suite; verification legs supply the DSN through the adapter.
func TestEnvironmentsSuite_DOM_006_DOM_011(t *testing.T) {
	EnvironmentsSuite().Run(t)
}
