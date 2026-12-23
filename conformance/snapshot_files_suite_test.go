package conformance

import "testing"

// TestSnapshotFilesSuite_API_003_SEC_004 is the executable mapping for
// `make conformance SUITE=snapshot_files` (P3-002, REQ API-003, SEC-004). With
// no PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling translation suites; verification
// legs supply the DSN through the adapter.
func TestSnapshotFilesSuite_API_003_SEC_004(t *testing.T) {
	SnapshotFilesSuite().Run(t)
}
