package realtime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// fakeResolver is a test ScopeResolver with programmable allow/deny decisions.
type fakeResolver struct {
	mu          sync.Mutex
	allowApp    map[string]bool
	allowEnv    map[string]bool
	denyAll     bool
}

func newFakeResolver() *fakeResolver {
	return &fakeResolver{
		allowApp: make(map[string]bool),
		allowEnv: make(map[string]bool),
	}
}

func (f *fakeResolver) allowApplication(subjectID, app string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowApp[subjectID+"/"+app] = true
}

func (f *fakeResolver) revokeApplication(subjectID, app string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.allowApp, subjectID+"/"+app)
}

func (f *fakeResolver) allowEnvironment(subjectID, app, env string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allowEnv[subjectID+"/"+app+"/"+env] = true
}

func (f *fakeResolver) CanReadApplication(_ context.Context, subjectID, applicationSlug string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyAll {
		return false, nil
	}
	return f.allowApp[subjectID+"/"+applicationSlug], nil
}

func (f *fakeResolver) CanReadEnvironment(_ context.Context, subjectID, applicationSlug, environmentSlug string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyAll {
		return false, nil
	}
	return f.allowEnv[subjectID+"/"+applicationSlug+"/"+environmentSlug], nil
}

// openTestFeed opens an isolated SQLite database with production migrations
// and builds a change feed over it.
func openTestFeed(t *testing.T) (*changefeed.Feed, *contract.Handle) {
	t.Helper()
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:   contract.BackendSQLite,
		Directory: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	feed, err := changefeed.NewFeed(handle, handle.Backend)
	if err != nil {
		t.Fatalf("NewFeed: %v", err)
	}
	return feed, handle
}

// appendKeyCreated commits one key-created event on the feed.
func appendKeyCreated(t *testing.T, feed *changefeed.Feed, handle *contract.Handle, app, env string) int64 {
	t.Helper()
	ctx := context.Background()
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	seq, err := feed.AppendKeyCreated(ctx, tx, app, changefeed.KeyCreatedPayload{
		EnvironmentSlug:   env,
		NamespaceSlug:     "ns000",
		TranslationKey:    "k",
		ContentRevision:   "1",
		StructureRevision: "1",
	})
	if err != nil {
		t.Fatalf("AppendKeyCreated: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return seq
}

func TestNewHubRequiresFeedAndResolver(t *testing.T) {
	t.Parallel()
	if _, err := NewHub(nil, newFakeResolver()); err == nil {
		t.Fatal("NewHub(nil, resolver): expected error")
	}
	feed, _ := openTestFeed(t)
	if _, err := NewHub(feed, nil); err == nil {
		t.Fatal("NewHub(feed, nil): expected error")
	}
}

func TestPresenceJoinLeaveExpiry(t *testing.T) {
	t.Parallel()
	feed, _ := openTestFeed(t)
	resolver := newFakeResolver()
	resolver.allowApplication("user1", "app00")
	resolver.allowApplication("user2", "app00")
	resolver.allowEnvironment("user1", "app00", "development")
	resolver.allowEnvironment("user2", "app00", "development")

	// Use a controllable clock so expiry is deterministic.
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clockMu := &sync.Mutex{}
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	hub, err := NewHub(feed, resolver, WithPresenceTTL(90*time.Second), WithClock(clock))
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	ctx := context.Background()

	// Denied subject cannot join presence (RT-004 scope filtering).
	if err := hub.JoinPresence(ctx, PresenceEntry{SubjectID: "mallory", ApplicationSlug: "app00"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("JoinPresence(mallory): expected ErrScopeDenied, got %v", err)
	}

	// Authorized subjects join.
	if err := hub.JoinPresence(ctx, PresenceEntry{SubjectID: "user1", ApplicationSlug: "app00", EnvironmentSlug: "development"}); err != nil {
		t.Fatalf("JoinPresence(user1): %v", err)
	}
	if err := hub.JoinPresence(ctx, PresenceEntry{SubjectID: "user2", ApplicationSlug: "app00", EnvironmentSlug: "development"}); err != nil {
		t.Fatalf("JoinPresence(user2): %v", err)
	}

	entries, err := hub.Presence(ctx, "user1", "app00")
	if err != nil {
		t.Fatalf("Presence: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("presence entries = %d, want 2", len(entries))
	}

	// Leave removes the entry (RT-004: removed on disconnect/leave).
	hub.LeavePresence("user1", "app00")
	entries, err = hub.Presence(ctx, "user2", "app00")
	if err != nil {
		t.Fatalf("Presence after leave: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("presence entries after leave = %d, want 1", len(entries))
	}
	if entries[0].SubjectID != "user2" {
		t.Fatalf("remaining entry subject = %q, want user2", entries[0].SubjectID)
	}

	// Expiry removes the entry (RT-004: removed on expiry, no configurable
	// retention). Advance the clock past the TTL; Presence filters expired
	// entries at read time.
	advance(91 * time.Second)
	entries, err = hub.Presence(ctx, "user2", "app00")
	if err != nil {
		t.Fatalf("Presence after expiry: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("presence entries after expiry = %d, want 0 (ephemeral, removed on expiry)", len(entries))
	}
}

func TestPresenceScopeFiltering(t *testing.T) {
	t.Parallel()
	feed, _ := openTestFeed(t)
	resolver := newFakeResolver()
	resolver.allowApplication("viewer", "app00")
	resolver.allowApplication("editor", "app00")
	// viewer can read only "development"; editor can read both environments.
	resolver.allowEnvironment("viewer", "app00", "development")
	resolver.allowEnvironment("editor", "app00", "development")
	resolver.allowEnvironment("editor", "app00", "production")

	hub, err := NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	ctx := context.Background()

	// editor joins presence on production (which viewer cannot read).
	if err := hub.JoinPresence(ctx, PresenceEntry{SubjectID: "editor", ApplicationSlug: "app00", EnvironmentSlug: "production"}); err != nil {
		t.Fatalf("JoinPresence(editor, production): %v", err)
	}
	if err := hub.JoinPresence(ctx, PresenceEntry{SubjectID: "editor", ApplicationSlug: "app00", EnvironmentSlug: "development"}); err != nil {
		t.Fatalf("JoinPresence(editor, development): %v", err)
	}

	// viewer only sees the development presence (RT-004: scope-filtered).
	entries, err := hub.Presence(ctx, "viewer", "app00")
	if err != nil {
		t.Fatalf("Presence(viewer): %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("viewer sees %d entries, want 1 (scope-filtered)", len(entries))
	}
	if entries[0].EnvironmentSlug != "development" {
		t.Fatalf("viewer sees environment %q, want development", entries[0].EnvironmentSlug)
	}

	// editor sees both.
	entries, err = hub.Presence(ctx, "editor", "app00")
	if err != nil {
		t.Fatalf("Presence(editor): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("editor sees %d entries, want 2", len(entries))
	}
}

func TestNotifyCommittedAfterClose(t *testing.T) {
	t.Parallel()
	feed, _ := openTestFeed(t)
	resolver := newFakeResolver()
	hub, err := NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	if err := hub.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// NotifyCommitted on a closed hub must not panic or block.
	hub.NotifyCommitted("app00")
}

func TestEventMatchesSubscription(t *testing.T) {
	t.Parallel()
	feed, _ := openTestFeed(t)
	resolver := newFakeResolver()
	hub, err := NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}

	keyCreatedPayload := `{"kind":"key-created","environmentSlug":"development","namespaceSlug":"ns000","translationKey":"k","contentRevision":"1","structureRevision":"1"}`
	replacedPayload := `{"kind":"environment-replaced","targetEnvironment":"qa","sourceEnvironment":"staging","noop":false,"contentRevision":"2","structureRevision":"1","exportStructureHash":"abc","changeSetHash":"def"}`

	// Application-wide subscription matches everything.
	appWide := Subscription{SubjectID: "u", ApplicationSlug: "app00"}
	if !hub.eventMatchesSubscription(appWide, changefeed.Event{Type: changefeed.EventKeyCreated, Payload: keyCreatedPayload}) {
		t.Fatal("app-wide subscription should match key-created")
	}
	if !hub.eventMatchesSubscription(appWide, changefeed.Event{Type: changefeed.EventEnvironmentReplaced, Payload: replacedPayload}) {
		t.Fatal("app-wide subscription should match environment-replaced")
	}

	// Environment-narrowed subscription matches only its environment.
	devOnly := Subscription{SubjectID: "u", ApplicationSlug: "app00", EnvironmentSlug: "development"}
	if !hub.eventMatchesSubscription(devOnly, changefeed.Event{Type: changefeed.EventKeyCreated, Payload: keyCreatedPayload}) {
		t.Fatal("development subscription should match development key-created")
	}
	if hub.eventMatchesSubscription(devOnly, changefeed.Event{Type: changefeed.EventEnvironmentReplaced, Payload: replacedPayload}) {
		t.Fatal("development subscription should NOT match qa environment-replaced")
	}
	qaOnly := Subscription{SubjectID: "u", ApplicationSlug: "app00", EnvironmentSlug: "qa"}
	if !hub.eventMatchesSubscription(qaOnly, changefeed.Event{Type: changefeed.EventEnvironmentReplaced, Payload: replacedPayload}) {
		t.Fatal("qa subscription should match qa environment-replaced (targetEnvironment)")
	}

	// Unparseable payload fails closed for narrowed subscriptions.
	if hub.eventMatchesSubscription(devOnly, changefeed.Event{Type: "x", Payload: "not-json"}) {
		t.Fatal("narrowed subscription should fail closed on unparseable payload")
	}
	if !hub.eventMatchesSubscription(appWide, changefeed.Event{Type: "x", Payload: "not-json"}) {
		t.Fatal("app-wide subscription should match unparseable payload")
	}
}

func TestDeliverAppRevokedScopeStopsDelivery(t *testing.T) {
	t.Parallel()
	feed, handle := openTestFeed(t)
	resolver := newFakeResolver()
	resolver.allowApplication("user1", "app00")

	hub, err := NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	ctx := context.Background()

	// Register a fake connection for user1 on app00 (no real WebSocket; the
	// hub's nil-ws guards make this safe).
	c := &conn{
		id:           "user1/1",
		sub:          Subscription{SubjectID: "user1", ApplicationSlug: "app00"},
		send:         make(chan Frame, 64),
		done:         make(chan struct{}),
		lastNotified: 0,
	}
	hub.mu.Lock()
	hub.conns[c.id] = c
	hub.byApp["app00"] = map[string]*conn{c.id: c}
	hub.mu.Unlock()

	// Commit an event; deliverApp should deliver it while scope is held.
	appendKeyCreated(t, feed, handle, "app00", "development")
	hub.deliverApp(ctx, "app00")

	select {
	case frame := <-c.send:
		if frame.Type != ControlEvent {
			t.Fatalf("frame type = %q, want %q", frame.Type, ControlEvent)
		}
	default:
		t.Fatal("expected a delivered event while scope is held")
	}

	// Revoke the scope; the next delivery must NOT send (RT-002: permission
	// revocation immediately stops unauthorized delivery).
	resolver.revokeApplication("user1", "app00")
	appendKeyCreated(t, feed, handle, "app00", "development")
	hub.deliverApp(ctx, "app00")

	select {
	case frame := <-c.send:
		t.Fatalf("unexpected frame after revocation: %+v (RT-002 violation)", frame)
	default:
		// Correct: no delivery after revocation.
	}
}
