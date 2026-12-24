package conformance

import "testing"

// TestSPADiffCopyIdempotencySuite_API_008_CLT_003_CLT_006_DFF_004 is the
// executable mapping for the P4-008 SPA review idempotency suite. The suite
// drives the generated production SPA bundle in real headless Chromium
// against the production HTTP surface, so it runs only when the SPA driver
// prerequisites are provisioned (node, playwright + chromium, and the
// generated cmd/server/spa/dist bundle — the e2e wrapper provides all of
// them); otherwise it skips explicitly, exactly like the sibling suites skip
// an unavailable PostgreSQL leg. `make e2e SUITE=spa_diff_copy_idempotency`
// always provisions and runs it.
func TestSPADiffCopyIdempotencySuite_API_008_CLT_003_CLT_006_DFF_004(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v", err)
	}
	if err := SPADriverAvailable(root); err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v (run `make e2e SUITE=spa_diff_copy_idempotency` to provision and run)", err)
	}
	SPADiffCopyIdempotencySuite().Run(t)
}
