package conformance

import "testing"

// TestBootstrapAuditAppendSuite_SEC_002_OPS_004 is the executable mapping for
// `make conformance SUITE=bootstrap_audit_append` (P1-005). With no
// PostgreSQL DSN, the SQLite leg runs and the PostgreSQL parent is an
// explicit skip, exactly like the other suites; verification legs supply the
// DSN through the adapter.
func TestBootstrapAuditAppendSuite_SEC_002_OPS_004(t *testing.T) {
	BootstrapAuditAppendSuite().Run(t)
}

// TestBootstrapRecoverySuite_SEC_002_OPS_004 is the executable mapping for
// `make security SUITE=bootstrap_recovery` (P1-005).
func TestBootstrapRecoverySuite_SEC_002_OPS_004(t *testing.T) {
	BootstrapRecoverySuite().Run(t)
}
