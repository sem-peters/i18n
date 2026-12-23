package conformance

import "testing"

// TestBulkWorkflowsSuite_CLT_003_CLT_004_API_008 is the executable mapping
// for `make e2e SUITE=bulk_workflows` (P3-007, REQ CLT-003, CLT-004,
// API-008). The suite includes SPA cases that drive the generated production
// bundle in real headless Chromium, so it runs only when the SPA driver
// prerequisites are provisioned (node, playwright + chromium, and the
// generated cmd/server/spa/dist bundle — the e2e wrapper provides all of
// them); otherwise it skips explicitly (P3-007 round-1 tests: the guard every
// sibling SPA suite has was missing, so the suite FAILED without Chromium
// instead of SKIPPING). `make e2e SUITE=bulk_workflows` always provisions and
// runs it.
func TestBulkWorkflowsSuite_CLT_003_CLT_004_API_008(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v", err)
	}
	if err := SPADriverAvailable(root); err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v (run `make e2e SUITE=bulk_workflows` to provision and run)", err)
	}
	BulkWorkflowsSuite().Run(t)
}

// TestBulkWorkflowsIdempotencySuite_API_008_CLT_004 is the executable mapping
// for `make e2e SUITE=bulk_workflows_idempotency` (P3-007, REQ API-008,
// CLT-004). Same SPA driver prerequisite guard as the parent suite.
func TestBulkWorkflowsIdempotencySuite_API_008_CLT_004(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v", err)
	}
	if err := SPADriverAvailable(root); err != nil {
		t.Skipf("SPA driver prerequisites unavailable: %v (run `make e2e SUITE=bulk_workflows_idempotency` to provision and run)", err)
	}
	BulkWorkflowsIdempotencySuite().Run(t)
}
