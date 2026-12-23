package conformance

import "testing"

// TestDiffReceiptsSuite is the executable mapping for
// `make conformance SUITE=diff_receipts` and `make security
// SUITE=diff_receipts` (P4-003, REQ API-008, DFF-004, DOM-011). With no
// PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the sibling suites; verification legs supply
// the DSN through the adapter.
func TestDiffReceiptsSuite_API_008_DFF_004_DOM_011(t *testing.T) {
	DiffReceiptsSuite().Run(t)
}
