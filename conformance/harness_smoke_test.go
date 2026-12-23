package conformance

import "testing"

// TestHarnessSmoke_ARC_002_ARC_003 is the executable mapping for
// `make conformance SUITE=harness_smoke`. With no PostgreSQL DSN, the SQLite
// leg runs and the PostgreSQL parent is an explicit skip.
func TestHarnessSmoke_ARC_002_ARC_003(t *testing.T) {
	HarnessSmokeSuite().Run(t)
}
