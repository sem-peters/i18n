package conformance

import "testing"

// TestMigrationsSuite_ARC_002_ARC_003_OPS_002_OPS_003 is the executable
// mapping for `make conformance SUITE=migrations` (P1-002). With no
// PostgreSQL DSN, the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the harness smoke and config suites;
// verification legs supply the DSN through the adapter.
func TestMigrationsSuite_ARC_002_ARC_003_OPS_002_OPS_003(t *testing.T) {
	MigrationsSuite().Run(t)
}
