package conformance

import "testing"

// TestOptimisticWritesSuite_RT_001_DOM_011_API_008 is the executable mapping
// for `make conformance SUITE=optimistic_writes` (P2-008, REQ RT-001, DOM-011,
// API-008). With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL
// parent is an explicit skip, exactly like the translation CRUD suite;
// verification legs supply the DSN through the adapter.
func TestOptimisticWritesSuite_RT_001_DOM_011_API_008(t *testing.T) {
	OptimisticWritesSuite().Run(t)
}
