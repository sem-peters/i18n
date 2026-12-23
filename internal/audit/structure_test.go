package audit

import (
	"context"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/structure"
)

// validStructureEvent returns one well-formed structure audit event for the
// bridge tests (mirrors validApplicationEvent in applications_test.go).
func validStructureEvent() structure.AuditEvent {
	return structure.AuditEvent{
		Action:            structure.ActionEnvironmentCreated,
		ActorType:         ActorTypeUser,
		ActorID:           "user-1",
		ApplicationSlug:   "acme",
		ResourceSlug:      "prod",
		StructureRevision: 3,
		IdempotencyKey:    "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		ChangeCounts:      map[string]string{"environments": "1"},
	}
}

// TestEventFromStructure pins the structure→durable event mapping (P2-014
// round-1 coherence minor 3): a valid event maps onto an application-scoped
// durable event with the structure revision bound and the resource identity
// riding in the bounded change_counts map.
func TestEventFromStructure(t *testing.T) {
	durable, err := eventFromStructure(validStructureEvent())
	if err != nil {
		t.Fatalf("eventFromStructure(valid): %v", err)
	}
	if durable.ScopeType != ScopeTypeApplication || durable.ScopeID != "acme" {
		t.Errorf("scope = (%q, %q), want (%q, %q)", durable.ScopeType, durable.ScopeID, ScopeTypeApplication, "acme")
	}
	if durable.Action != string(structure.ActionEnvironmentCreated) {
		t.Errorf("action = %q, want %q", durable.Action, structure.ActionEnvironmentCreated)
	}
	if durable.ActorType != ActorTypeUser || durable.ActorID != "user-1" {
		t.Errorf("actor = (%q, %q), want (%q, %q)", durable.ActorType, durable.ActorID, ActorTypeUser, "user-1")
	}
	if durable.StructureRevision == nil || *durable.StructureRevision != 3 {
		t.Errorf("structureRevision = %v, want 3", durable.StructureRevision)
	}
	if durable.ContentRevision != nil {
		t.Errorf("contentRevision = %v, want nil (structure mutations advance structure revisions only)", durable.ContentRevision)
	}
	if durable.ChangeCounts["resourceSlug"] != "prod" {
		t.Errorf("changeCounts[resourceSlug] = %q, want %q", durable.ChangeCounts["resourceSlug"], "prod")
	}
	if durable.ChangeCounts["environments"] != "1" {
		t.Errorf("changeCounts[environments] = %q, want %q", durable.ChangeCounts["environments"], "1")
	}
	if durable.IdempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotencyKey = %q, want the carried key", durable.IdempotencyKey)
	}
}

// TestEventFromStructureFailsClosed pins that the mapping rejects — rather
// than stringifying into the durable chain — an unrecognized actor type, an
// unrecognized action, and an empty application slug (P2-014 round-1
// coherence minor 3; the same fail-closed posture as the sibling bridges).
func TestEventFromStructureFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*structure.AuditEvent)
		want   string
	}{
		{"unknown actor type", func(e *structure.AuditEvent) { e.ActorType = "robot" }, "actor type"},
		{"unknown action", func(e *structure.AuditEvent) { e.Action = "structure.unknown" }, "action"},
		{"empty application slug", func(e *structure.AuditEvent) { e.ApplicationSlug = "" }, "application slug"},
	}
	for _, tc := range cases {
		event := validStructureEvent()
		tc.mutate(&event)
		if _, err := eventFromStructure(event); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: eventFromStructure error = %v, want an error mentioning %q", tc.name, err, tc.want)
		}
	}
}

// TestNewStructureBridgeNilAppender pins the composition-root programmer-error
// convention shared by every bridge: a nil appender panics at construction.
func TestNewStructureBridgeNilAppender(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewStructureBridge(nil, nil) did not panic")
		}
	}()
	_ = NewStructureBridge(nil, nil)
}

// TestStructureBridgeAppendsValidEvent proves a valid committed event appends
// exactly one durable hash-chained event through the P1-005 Appender (OPS-004),
// reusing the shared bridge-test helpers from applications_test.go.
func TestStructureBridgeAppendsValidEvent(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	appender := newAppBridgeTestAppender(t, handle)
	errs := &captureErrors{}
	bridge := NewStructureBridge(appender, errs.record)

	bridge.RecordAudit(context.Background(), validStructureEvent())
	if got := errs.count(); got != 0 {
		t.Fatalf("onError count = %d, want 0: %v", got, errs.snapshot())
	}

	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if count != 1 {
		t.Fatalf("audit_events = %d, want 1", count)
	}
	stored, err := ReadEvent(context.Background(), handle, handle.Backend, 1)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if stored.Action != string(structure.ActionEnvironmentCreated) {
		t.Errorf("stored action = %q, want %q", stored.Action, structure.ActionEnvironmentCreated)
	}
	if stored.ScopeID != "acme" {
		t.Errorf("stored scopeId = %q, want %q", stored.ScopeID, "acme")
	}
}

// TestStructureBridgeRejectsInvalidActionNeverAppends proves a mapping failure
// (an unrecognized action) is reported through onError and appends NOTHING —
// the bridge fails closed instead of writing an unrecognized action into the
// durable chain, and the failure never propagates to the (already-committed)
// mutation.
func TestStructureBridgeRejectsInvalidActionNeverAppends(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	appender := newAppBridgeTestAppender(t, handle)
	errs := &captureErrors{}
	bridge := NewStructureBridge(appender, errs.record)

	event := validStructureEvent()
	event.Action = "structure.unknown"
	bridge.RecordAudit(context.Background(), event)
	if got := errs.count(); got != 1 {
		t.Fatalf("onError count = %d, want 1 (the mapping failure is reported)", got)
	}
	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if count != 0 {
		t.Fatalf("audit_events = %d, want 0 (an invalid action must never be appended)", count)
	}
}
