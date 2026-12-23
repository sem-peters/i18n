package conformance

import "testing"

// TestDeletionPrimitivesSuite_DOM_010_OPS_004 is the executable mapping for
// `make conformance SUITE=deletion_primitives` (P1-010). With no PostgreSQL
// DSN, the SQLite leg runs and the PostgreSQL parent is an explicit skip,
// exactly like the environments suite; verification legs supply the DSN
// through the adapter.
func TestDeletionPrimitivesSuite_DOM_010_OPS_004(t *testing.T) {
	DeletionPrimitivesSuite().Run(t)
}
