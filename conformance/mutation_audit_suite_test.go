package conformance

import "testing"

// TestMutationAuditSuite_OPS_004 is the executable mapping for
// `make conformance SUITE=mutation_audit` (P2-012, REQ OPS-004). With no
// PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an explicit
// skip, exactly like the sibling translation suites; verification legs supply
// the DSN through the adapter.
func TestMutationAuditSuite_OPS_004(t *testing.T) {
	MutationAuditSuite().Run(t)
}
