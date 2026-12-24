package conformance

import "testing"

// TestCLIDiffCopyIdempotencySuite_API_008_CLT_004_DFF_004 is the executable
// mapping for the P4-009 CLI diff/copy/replace idempotency suite. With no
// PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling suites; verification legs supply
// the DSN through the adapter.
func TestCLIDiffCopyIdempotencySuite_API_008_CLT_004_DFF_004(t *testing.T) {
	CLIDiffCopyIdempotencySuite().Run(t)
}
