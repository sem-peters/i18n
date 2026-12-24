package conformance

import "testing"

// TestCLIDiffCopySuite_CLT_003_CLT_004_DFF_004_API_008 is the executable
// mapping for the P4-009 CLI diff/copy/replace suite. With no PostgreSQL DSN
// the SQLite leg runs and the PostgreSQL parent is an explicit skip, exactly
// like the sibling suites; verification legs supply the DSN through the
// adapter.
func TestCLIDiffCopySuite_CLT_003_CLT_004_DFF_004_API_008(t *testing.T) {
	CLIDiffCopySuite().Run(t)
}
