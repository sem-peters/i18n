package audit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// captureErrors is a thread-safe onError collector for bridge tests.
type captureErrors struct {
	mu     sync.Mutex
	errors []error
}

func (c *captureErrors) record(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errors = append(c.errors, err)
}

func (c *captureErrors) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.errors)
}

func (c *captureErrors) snapshot() []error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]error(nil), c.errors...)
}

// newAppBridgeTestAppender builds an Appender over a fresh migrated SQLite database
// with a static key source (the same seam the access bridge tests use).
func newAppBridgeTestAppender(t *testing.T, handle *contract.Handle) *Appender {
	t.Helper()
	keySource := KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
		return []byte("0123456789abcdef0123456789abcdef"), nil
	})
	appender, err := NewAppender(handle.DB, handle.Backend, keySource)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	if _, err := appender.EnsureActiveKey(context.Background()); err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	return appender
}

func openAppBridgeTestDB(t *testing.T) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	// Apply only the audit migrations needed for the appender.
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS audit_keys (key_id TEXT PRIMARY KEY, state TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS audit_events (
			sequence INTEGER PRIMARY KEY,
			occurred_at TEXT NOT NULL,
			schema_version TEXT NOT NULL,
			kind TEXT NOT NULL,
			actor_type TEXT NOT NULL,
			actor_id TEXT NOT NULL,
			scope_type TEXT NOT NULL,
			scope_id TEXT,
			action TEXT NOT NULL,
			request_id TEXT,
			correlation_id TEXT,
			idempotency_key TEXT,
			content_revision INTEGER,
			structure_revision INTEGER,
			change_counts TEXT NOT NULL,
			previous_event_hash TEXT NOT NULL,
			key_id TEXT NOT NULL,
			event_hmac TEXT NOT NULL
		)`,
	} {
		if _, err := handle.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("apply audit DDL: %v", err)
		}
	}
	return handle
}

// validApplicationEvent returns a well-formed contract event.
func validApplicationEvent() applications.AuditEvent {
	return applications.AuditEvent{
		Action:            applications.ActionApplicationCreated,
		ActorType:         ActorTypeUser,
		ActorID:           "user-1",
		ApplicationSlug:   "acme",
		StructureRevision: 7,
		ChangeCounts:      map[string]string{"languages": "2", "namespaces": "1", "environments": "2"},
		IdempotencyKey:    "01KDVDNA000000000000000001",
	}
}

// TestApplicationBridgeAppendsValidEvent is the positive control: a
// well-formed event appends durably with the correct shape.
func TestApplicationBridgeAppendsValidEvent(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	appender := newAppBridgeTestAppender(t, handle)
	errs := &captureErrors{}
	bridge := NewApplicationBridge(appender, errs.record)

	bridge.RecordAudit(context.Background(), validApplicationEvent())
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
	if stored.Action != string(applications.ActionApplicationCreated) {
		t.Errorf("action = %q, want %q", stored.Action, applications.ActionApplicationCreated)
	}
	if stored.ActorType != ActorTypeUser || stored.ActorID != "user-1" {
		t.Errorf("actor = %s/%s, want user/user-1", stored.ActorType, stored.ActorID)
	}
	if stored.ScopeType != ScopeTypeApplication || stored.ScopeID != "acme" {
		t.Errorf("scope = %s/%s, want application/acme", stored.ScopeType, stored.ScopeID)
	}
	if stored.StructureRevision == nil || *stored.StructureRevision != 7 {
		t.Errorf("structure revision = %v, want 7", stored.StructureRevision)
	}
	if stored.ContentRevision != nil {
		t.Errorf("content revision = %v, want nil (not applicable for application.*)", stored.ContentRevision)
	}
	if stored.IdempotencyKey != "01KDVDNA000000000000000001" {
		t.Errorf("idempotency key = %q", stored.IdempotencyKey)
	}
	for key, want := range map[string]string{"languages": "2", "namespaces": "1", "environments": "2"} {
		if got := stored.ChangeCounts[key]; got != want {
			t.Errorf("change_counts[%q] = %q, want %q", key, got, want)
		}
	}
}

// TestApplicationBridgeOwnerEvent maps the initial-owner designation event
// with the owner user ID in change_counts.
func TestApplicationBridgeOwnerEvent(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	appender := newAppBridgeTestAppender(t, handle)
	errs := &captureErrors{}
	bridge := NewApplicationBridge(appender, errs.record)

	bridge.RecordAudit(context.Background(), applications.AuditEvent{
		Action:            applications.ActionInitialOwnerDesignated,
		ActorType:         ActorTypeUser,
		ActorID:           "admin-1",
		ApplicationSlug:   "acme",
		OwnerUserID:       "owner-42",
		StructureRevision: 7,
		ChangeCounts:      map[string]string{"grants": "9"},
		IdempotencyKey:    "01KDVDNA000000000000000002",
	})
	if got := errs.count(); got != 0 {
		t.Fatalf("onError count = %d, want 0: %v", got, errs.snapshot())
	}
	stored, err := ReadEvent(context.Background(), handle, handle.Backend, 1)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if stored.Action != string(applications.ActionInitialOwnerDesignated) {
		t.Errorf("action = %q", stored.Action)
	}
	if got := stored.ChangeCounts["ownerUserId"]; got != "owner-42" {
		t.Errorf("change_counts[ownerUserId] = %q, want owner-42", got)
	}
	if got := stored.ChangeCounts["grants"]; got != "9" {
		t.Errorf("change_counts[grants] = %q, want 9", got)
	}
}

// TestApplicationBridgeRejectsInvalidEvents proves the closed-set rejections
// fail closed: unknown actor types and actions are reported through onError
// and write nothing.
func TestApplicationBridgeRejectsInvalidEvents(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	appender := newAppBridgeTestAppender(t, handle)
	errs := &captureErrors{}
	bridge := NewApplicationBridge(appender, errs.record)
	bg := context.Background()

	cases := []struct {
		name        string
		mutate      func(*applications.AuditEvent)
		wantMessage string
	}{
		{"unknown actor type", func(e *applications.AuditEvent) { e.ActorType = "service-account" }, "unknown application audit actor type"},
		{"missing actor type", func(e *applications.AuditEvent) { e.ActorType = "" }, "unknown application audit actor type"},
		{"unknown action", func(e *applications.AuditEvent) { e.Action = applications.AuditAction("application.evil") }, "unknown application audit action"},
		{"missing action", func(e *applications.AuditEvent) { e.Action = "" }, "unknown application audit action"},
		{"missing application slug", func(e *applications.AuditEvent) { e.ApplicationSlug = "" }, "lacks an application slug"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := validApplicationEvent()
			tc.mutate(&event)
			before := errs.count()
			bridge.RecordAudit(bg, event)
			if got := errs.count(); got != before+1 {
				t.Fatalf("onError count = %d, want %d", got, before+1)
			}
			reported := errs.snapshot()[before]
			if !strings.Contains(reported.Error(), tc.wantMessage) {
				t.Errorf("error = %q, want it to contain %q", reported, tc.wantMessage)
			}
		})
	}

	var count int
	if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("audit_events = %d, want 0 (rejections wrote nothing)", count)
	}
}

// TestApplicationBridgeAppendFailureReported proves the fire-and-forget
// posture: an append failure is reported through onError, never returned.
func TestApplicationBridgeAppendFailureReported(t *testing.T) {
	handle := openAppBridgeTestDB(t)
	// An appender whose key source always fails.
	failingAppender, err := NewAppender(handle.DB, handle.Backend,
		KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
			return nil, errors.New("injected key source failure")
		}))
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	if _, err := failingAppender.EnsureActiveKey(context.Background()); err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	errs := &captureErrors{}
	bridge := NewApplicationBridge(failingAppender, errs.record)

	bridge.RecordAudit(context.Background(), validApplicationEvent())
	if got := errs.count(); got != 1 {
		t.Fatalf("onError count = %d, want 1 (append failure must be reported)", got)
	}
	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("audit_events = %d, want 0 (failed append wrote nothing)", count)
	}
}

// TestNewApplicationBridgeNilAppender pins the constructor convention.
func TestNewApplicationBridgeNilAppender(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("NewApplicationBridge(nil, nil) did not panic")
		}
	}()
	_ = NewApplicationBridge(nil, nil)
}
