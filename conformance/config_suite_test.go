package conformance

import "testing"

// TestConfigSuite_ARC_002_ARC_005_SEC_003 is the executable mapping for
// `make conformance SUITE=config` (P1-001). With no PostgreSQL DSN, the SQLite
// leg runs and the PostgreSQL parent is an explicit skip, exactly like the
// harness smoke suite; verification legs supply the DSN through the adapter.
func TestConfigSuite_ARC_002_ARC_005_SEC_003(t *testing.T) {
	ConfigSuite().Run(t)
}
