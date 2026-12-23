package conformance

import "testing"

// TestSnapshotReadsSuite_API_002_DOM_011_DFF_004 is the executable mapping for
// `make conformance SUITE=snapshot_reads` (P3-001, REQ API-002, DOM-011,
// DFF-004). With no PostgreSQL DSN the SQLite leg runs and the PostgreSQL
// parent is an explicit skip, exactly like the sibling translation suites;
// verification legs supply the DSN through the adapter.
func TestSnapshotReadsSuite_API_002_DOM_011_DFF_004(t *testing.T) {
	SnapshotReadsSuite().Run(t)
}
