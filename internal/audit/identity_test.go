package audit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestEventFromIdentity pins the identity-contract → durable-event mapping
// (round-1 Tests minor 3): actor resolution, instance scope, and the metadata
// ride-along in change_counts.
func TestEventFromIdentity(t *testing.T) {
	t.Parallel()
	t.Run("user actor with family and metadata", func(t *testing.T) {
		t.Parallel()
		event := eventFromIdentity(identity.AuditEvent{
			Action:        identity.ActionLoginSucceeded,
			ActorUserID:   "user-1",
			SessionFamily: "family-1",
			Metadata:      map[string]string{"method": "local_password"},
		})
		if event.ActorType != ActorTypeUser || event.ActorID != "user-1" {
			t.Errorf("actor = %s/%s, want user/user-1", event.ActorType, event.ActorID)
		}
		if event.ScopeType != ScopeTypeInstance || event.ScopeID != "" {
			t.Errorf("scope = %s/%q, want instance with no scope ID", event.ScopeType, event.ScopeID)
		}
		if event.Action != string(identity.ActionLoginSucceeded) {
			t.Errorf("action = %q, want %q", event.Action, identity.ActionLoginSucceeded)
		}
		if event.ChangeCounts["method"] != "local_password" {
			t.Errorf("change_counts missing metadata: %v", event.ChangeCounts)
		}
		if event.ChangeCounts["sessionFamily"] != "family-1" {
			t.Errorf("change_counts missing sessionFamily: %v", event.ChangeCounts)
		}
	})
	t.Run("system actor without user ID", func(t *testing.T) {
		t.Parallel()
		event := eventFromIdentity(identity.AuditEvent{
			Action:   identity.ActionLoginFailed,
			Metadata: map[string]string{"reason": "credential_lookup_failed"},
		})
		if event.ActorType != ActorTypeSystem || event.ActorID != "identity" {
			t.Errorf("actor = %s/%s, want system/identity", event.ActorType, event.ActorID)
		}
		if _, ok := event.ChangeCounts["sessionFamily"]; ok {
			t.Errorf("empty family must not produce a sessionFamily entry: %v", event.ChangeCounts)
		}
	})
}

// TestIdentityBridgeRecordAudit proves the fire-and-forget port appends a
// durable, verifiable row (round-1 Tests minor 3).
func TestIdentityBridgeRecordAudit(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		var captured []error
		bridge := NewIdentityBridge(appender, func(err error) { captured = append(captured, err) })

		bridge.RecordAudit(ctx, identity.AuditEvent{
			Action:        identity.ActionLoginSucceeded,
			ActorUserID:   "user-1",
			SessionFamily: "family-1",
			Metadata:      map[string]string{"method": "local_password"},
		})
		if len(captured) != 0 {
			t.Fatalf("RecordAudit reported errors: %v", captured)
		}

		var action, actorID string
		if err := handle.DB.QueryRowContext(ctx,
			"SELECT action, actor_id FROM audit_events WHERE sequence = 1").Scan(&action, &actorID); err != nil {
			t.Fatalf("read appended event: %v", err)
		}
		if action != string(identity.ActionLoginSucceeded) || actorID != "user-1" {
			t.Errorf("appended row = %q/%q, want login.succeeded/user-1", action, actorID)
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify after RecordAudit: %v", err)
		}
	})
}

// TestIdentityBridgeRecordAuditHonorsContext proves the append derives from
// the caller's context (round-1 M4): a canceled context fails the append and
// routes the error to onError instead of blocking or ignoring cancellation.
func TestIdentityBridgeRecordAuditHonorsContext(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(context.Background()); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		var captured []error
		bridge := NewIdentityBridge(appender, func(err error) { captured = append(captured, err) })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		bridge.RecordAudit(ctx, identity.AuditEvent{
			Action:      identity.ActionLoginFailed,
			ActorUserID: "user-1",
		})
		if len(captured) != 1 {
			t.Fatalf("canceled context: onError called %d times, want 1", len(captured))
		}
		var count int
		if err := handle.DB.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
			t.Fatalf("count events: %v", err)
		}
		if count != 0 {
			t.Errorf("canceled append wrote %d rows, want 0", count)
		}
	})
}

// TestIdentityBridgeRecordAuditReportsAppendFailure proves append failures
// reach onError (the fire-and-forget contract has no error return).
func TestIdentityBridgeRecordAuditReportsAppendFailure(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		failing := KeyMaterialSourceFunc(func(context.Context, string) ([]byte, error) {
			return nil, errors.New("key material unavailable")
		})
		appender, err := NewAppender(handle, handle.Backend, failing, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		var captured []error
		bridge := NewIdentityBridge(appender, func(err error) { captured = append(captured, err) })
		bridge.RecordAudit(ctx, identity.AuditEvent{Action: identity.ActionLoginSucceeded, ActorUserID: "user-1"})
		if len(captured) != 1 {
			t.Fatalf("onError called %d times, want 1", len(captured))
		}
		if !strings.Contains(captured[0].Error(), "key material") {
			t.Errorf("onError error = %v, want the key-material failure", captured[0])
		}
	})
}

// TestIdentityBridgeAppendAuditTx proves the transactional port commits or
// rolls back with the caller's transaction (round-1 Tests minor 3): the
// atomic bootstrap/recovery append.
func TestIdentityBridgeAppendAuditTx(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewIdentityBridge(appender, nil)
		event := identity.AuditEvent{
			Action:      identity.ActionBootstrapCompleted,
			ActorUserID: "user-1",
			Metadata:    map[string]string{"method": "local_password"},
		}

		count := func() int {
			t.Helper()
			var n int
			if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&n); err != nil {
				t.Fatalf("count events: %v", err)
			}
			return n
		}

		// Rolled-back caller transaction: no row survives.
		tx, err := handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin rollback tx: %v", err)
		}
		if err := bridge.AppendAuditTx(ctx, tx, event); err != nil {
			t.Fatalf("AppendAuditTx in rollback tx: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if n := count(); n != 0 {
			t.Fatalf("rolled-back append left %d rows, want 0", n)
		}

		// Committed caller transaction: exactly one row, and the chain
		// verifies.
		tx, err = handle.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin commit tx: %v", err)
		}
		if err := bridge.AppendAuditTx(ctx, tx, event); err != nil {
			t.Fatalf("AppendAuditTx in commit tx: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		if n := count(); n != 1 {
			t.Fatalf("committed append left %d rows, want 1", n)
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify after AppendAuditTx: %v", err)
		}
	})
}

// TestNewIdentityBridgeNilAppender pins the constructor convention added in
// P2-003 R2 (quality minor 2 / spec minor m1): a nil appender is a
// programmer error that panics at the composition root, mirroring
// TestNewAccessBridgeNilAppender so both audit bridges share one tested
// nil-dependency convention.
func TestNewIdentityBridgeNilAppender(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("NewIdentityBridge(nil, nil) did not panic, want a programmer-error panic")
		}
	}()
	_ = NewIdentityBridge(nil, nil)
}
