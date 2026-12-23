package conformance

import "testing"

// TestCLITranslationSliceSuite_CLT_002_CLT_003_CLT_004_CLT_005_API_008 is the
// executable mapping for the P2-011 CLI translation slice suite. With no
// PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an explicit
// skip, exactly like the sibling suites; verification legs supply the DSN
// through the adapter.
func TestCLITranslationSliceSuite_CLT_002_CLT_003_CLT_004_CLT_005_API_008(t *testing.T) {
	CLITranslationSliceSuite().Run(t)
}
