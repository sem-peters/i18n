package conformance

import "testing"

// TestSPADiffCopySuite_CLT_001_CLT_003_CLT_006_DFF_004_API_008 is the
// executable mapping for the P4-008 SPA diff/copy/replace review suite. The
// suite drives the generated production SPA bundle in real headless Chromium
// against the production HTTP surface, so it runs only when the SPA driver
// prerequisites are provisioned (node, playwright + chromium, and the
// generated cmd/server/spa/dist bundle — the e2e wrapper provides all of
// them); otherwise it skips explicitly, exactly like the sibling suites skip
// an unavailable PostgreSQL leg. `make e2e SUITE=spa_diff_copy` always
// provisions and runs it.
func TestSPADiffCopySuite_CLT_001_CLT_003_CLT_006_DFF_004_API_008(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v", err)
	}
	if err := SPADriverAvailable(root); err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v (run `make e2e SUITE=spa_diff_copy` to provision and run)", err)
	}
	SPADiffCopySuite().Run(t)
}
