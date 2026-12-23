package conformance

import "testing"

// TestCLIAuthSuite_CLT_005_CLT_002_CLT_004 is the executable mapping for the
// P2-011 CLI authentication suite (implementable subset; see CLIAuthSuite for
// the blocked-scope reconciliation). With no PostgreSQL DSN the SQLite leg runs
// and the PostgreSQL parent is an explicit skip, exactly like the sibling
// suites; verification legs supply the DSN through the adapter.
func TestCLIAuthSuite_CLT_005_CLT_002_CLT_004(t *testing.T) {
	CLIAuthSuite().Run(t)
}
