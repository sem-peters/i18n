package audit

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file is the P2-003 round-1 review M1(c) and quality-minor-6 fix:
// unit tests for the AccessBridge that adapts the durable Appender to the
// access package's delegation audit port. The bridge must fail closed on an
// unrecognized actor type OR action (never stringify them into the durable
// chain), and a valid event must append — so the rejection tests have teeth.

// accessEvent builds a minimal valid contract-level delegation audit event.
func accessEvent() access.AuditEvent {
	return access.AuditEvent{
		Action:          access.ActionRoleAssigned,
		ActorType:       access.AuditActorTypeUser,
		ActorID:         "user-1",
		ApplicationSlug: "acme",
		TargetUserID:    "user-2",
		RoleSlug:        "viewer",
		IdempotencyKey:  "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}
}

// countAuditEvents returns the number of durable audit events.
func countAuditEvents(t *testing.T, handle *contract.Handle) int {
	t.Helper()
	var count int
	if err := handle.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	return count
}

// TestAccessBridgeAppendsValidEvent is the positive control: a well-formed
// delegation event maps onto the durable event and appends inside the
// caller's transaction, so the rejection tests below are proven to have
// teeth (the bridge does write when the input is valid).
func TestAccessBridgeAppendsValidEvent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewAccessBridge(appender)

		if err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			return bridge.AppendAccessAuditTx(txCtx, tx, accessEvent())
		}); err != nil {
			t.Fatalf("AppendAccessAuditTx: %v", err)
		}
		if got := countAuditEvents(t, handle); got != 1 {
			t.Fatalf("audit_events = %d, want 1 (valid event appended)", got)
		}
		// The mapped durable event carries the application scope and action.
		var scopeType, scopeID, action, actorType string
		if err := handle.QueryRowContext(ctx,
			"SELECT scope_type, scope_id, action, actor_type FROM audit_events").Scan(&scopeType, &scopeID, &action, &actorType); err != nil {
			t.Fatalf("read audit event: %v", err)
		}
		if scopeType != ScopeTypeApplication || scopeID != "acme" {
			t.Errorf("event scope = %s/%s, want application/acme", scopeType, scopeID)
		}
		if action != string(access.ActionRoleAssigned) {
			t.Errorf("event action = %q, want %q", action, access.ActionRoleAssigned)
		}
		if actorType != ActorTypeUser {
			t.Errorf("event actor_type = %q, want %q", actorType, ActorTypeUser)
		}
	})
}

// TestAccessBridgeRejectsUnknownActorType is the M1(c) proof: an
// unrecognized actor type is rejected before any write rather than silently
// recorded as a system actor (fail closed).
func TestAccessBridgeRejectsUnknownActorType(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewAccessBridge(appender)

		event := accessEvent()
		event.ActorType = "service-account" // not a known access actor kind
		var bridgeErr error
		if err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			bridgeErr = bridge.AppendAccessAuditTx(txCtx, tx, event)
			return nil
		}); err != nil {
			t.Fatalf("tx: %v", err)
		}
		if bridgeErr == nil || !strings.Contains(bridgeErr.Error(), "unknown access audit actor type") {
			t.Fatalf("error = %v, want unknown actor type rejection", bridgeErr)
		}
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (rejection wrote nothing)", got)
		}
	})
}

// TestAccessBridgeRejectsUnknownAction is the quality-minor-6 proof: an
// unrecognized action is rejected before any write rather than stringified
// unvalidated into the durable chain (fail closed), matching the actor-type
// posture.
func TestAccessBridgeRejectsUnknownAction(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewAccessBridge(appender)

		event := accessEvent()
		event.Action = access.AuditAction("access.role.evil") // not a known action
		var bridgeErr error
		if err := contract.WithTx(ctx, handle, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
			bridgeErr = bridge.AppendAccessAuditTx(txCtx, tx, event)
			return nil
		}); err != nil {
			t.Fatalf("tx: %v", err)
		}
		if bridgeErr == nil || !strings.Contains(bridgeErr.Error(), "unknown access audit action") {
			t.Fatalf("error = %v, want unknown action rejection", bridgeErr)
		}
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (rejection wrote nothing)", got)
		}
	})
}

// TestNewAccessBridgeNilAppender pins the constructor convention: a nil
// appender is a programmer error that panics at the composition root (the
// same convention as the identity bridge's required dependencies).
func TestNewAccessBridgeNilAppender(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("NewAccessBridge(nil) did not panic, want a programmer-error panic")
		}
	}()
	_ = NewAccessBridge(nil)
}
