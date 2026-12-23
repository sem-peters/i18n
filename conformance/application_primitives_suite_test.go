package conformance

import "testing"

// TestApplicationPrimitivesSuite_DOM_001_DOM_002_DOM_003_DOM_011_AUTH_001 is
// the executable mapping for `make conformance SUITE=application_primitives`
// (P1-006). With no PostgreSQL DSN, the SQLite leg runs and the PostgreSQL
// parent is an explicit skip, exactly like the migrations suite; verification
// legs supply the DSN through the adapter.
func TestApplicationPrimitivesSuite_DOM_001_DOM_002_DOM_003_DOM_011_AUTH_001(t *testing.T) {
	ApplicationPrimitivesSuite().Run(t)
}
