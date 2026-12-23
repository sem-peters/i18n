package conformance

import "testing"

// TestSPAWriteIdempotencySuite_API_008_AUTH_001_CLT_003_CLT_006 is the
// executable mapping for the P2-010 SPA write-idempotency suite. Like the
// slice suite it requires the provisioned SPA driver (node, playwright +
// chromium, generated bundle) and skips explicitly when they are absent;
// `make e2e SUITE=spa_write_idempotency` always provisions and runs it.
func TestSPAWriteIdempotencySuite_API_008_AUTH_001_CLT_003_CLT_006(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v", err)
	}
	if err := SPADriverAvailable(root); err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v (run `make e2e SUITE=spa_write_idempotency` to provision and run)", err)
	}
	SPAWriteIdempotencySuite().Run(t)
}
