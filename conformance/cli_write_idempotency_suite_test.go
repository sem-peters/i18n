package conformance

import "testing"

// TestCLIWriteIdempotencySuite_API_008_CLT_004 is the executable mapping for
// the P2-011 CLI write idempotency suite. With no PostgreSQL DSN the SQLite
// leg runs and the PostgreSQL parent is an explicit skip, exactly like the
// sibling suites; verification legs supply the DSN through the adapter.
func TestCLIWriteIdempotencySuite_API_008_CLT_004(t *testing.T) {
	CLIWriteIdempotencySuite().Run(t)
}
