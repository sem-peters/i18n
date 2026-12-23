package conformance

import "testing"

// TestOutboxPrimitive_RT_003 is the executable mapping for
// `make conformance SUITE=outbox_primitive` (P4-005, REQ RT-003). With no
// PostgreSQL DSN the SQLite leg runs and the PostgreSQL parent is an explicit
// skip, exactly like the sibling suites; verification legs supply the DSN
// through the adapter.
func TestOutboxPrimitive_RT_003(t *testing.T) {
	OutboxPrimitiveSuite().Run(t)
}
