package conformance

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/realtime"
)

// WebSocketAuthorizationSuite is the executable mapping for `make security
// SUITE=websocket_authorization` (implementation plan P5-002, REQ RT-002,
// AUTH-009). It proves subscriptions are filtered by current scopes and
// permission revocation immediately stops unauthorized delivery.
func WebSocketAuthorizationSuite() Suite {
	return Suite{
		Name:           "websocket_authorization",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "subscription_requires_application_read_scope", Requirements: []string{"RT-002", "AUTH-009"}, Run: wszSubscriptionRequiresScope},
			{Name: "environment_subscription_requires_environment_scope", Requirements: []string{"RT-002", "AUTH-009"}, Run: wszEnvironmentSubscriptionScope},
			{Name: "revocation_immediately_stops_delivery", Requirements: []string{"RT-002", "AUTH-009"}, Run: wszRevocationStopsDelivery},
			{Name: "cross_application_subscription_denied", Requirements: []string{"RT-002", "AUTH-009"}, Run: wszCrossApplicationDenied},
			{Name: "environment_narrowed_delivery_filtered", Requirements: []string{"RT-002", "AUTH-009"}, Run: wszEnvironmentNarrowedFiltered},
			{Name: "presence_scope_filtered", Requirements: []string{"RT-004", "AUTH-009"}, Run: wszPresenceScopeFiltered},
		},
	}
}

func wszSubscriptionRequiresScope(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	// user1 has scope; mallory does not.
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	// Authorized subscriber receives events.
	c1 := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00"}, 0)
	hub.RegisterTestConn(c1)
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.DeliverAppForTest(bg, "app00")
	if _, ok := c1.TryReceive(); !ok {
		t.Fatal("authorized subscriber received no event (expected delivery)")
	}

	// Unauthorized subscriber receives nothing (AUTH-009 fail-closed).
	c2 := realtime.NewTestConn("mallory/1", realtime.Subscription{SubjectID: "mallory", ApplicationSlug: "app00"}, 0)
	hub.RegisterTestConn(c2)
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.DeliverAppForTest(bg, "app00")
	if frame, ok := c2.TryReceive(); ok {
		t.Fatalf("unauthorized subscriber received frame: %+v (AUTH-009 violation)", frame)
	}
}

func wszEnvironmentSubscriptionScope(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true
	// user1 can read only "development", not "production".
	resolver.allowEnv["user1/app00/development"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	// Subscription to an authorized environment receives its events.
	cDev := realtime.NewTestConn("user1/dev", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00", EnvironmentSlug: "development"}, 0)
	hub.RegisterTestConn(cDev)

	// Subscription to an unauthorized environment gets nothing.
	cProd := realtime.NewTestConn("user1/prod", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00", EnvironmentSlug: "production"}, 0)
	hub.RegisterTestConn(cProd)

	appendFeedEvent(t, ctx, feed, "app00", "development")
	appendFeedEvent(t, ctx, feed, "app00", "production")
	hub.DeliverAppForTest(bg, "app00")

	if _, ok := cDev.TryReceive(); !ok {
		t.Fatal("authorized environment subscriber received no event")
	}
	if frame, ok := cProd.TryReceive(); ok {
		t.Fatalf("unauthorized environment subscriber received frame: %+v (AUTH-009 violation)", frame)
	}
}

func wszRevocationStopsDelivery(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	c := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00"}, 0)
	hub.RegisterTestConn(c)

	// First event delivered while scope is held.
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.DeliverAppForTest(bg, "app00")
	if _, ok := c.TryReceive(); !ok {
		t.Fatal("expected delivery while scope is held")
	}

	// Revoke the scope; the next event must NOT be delivered (RT-002:
	// permission revocation immediately stops unauthorized delivery).
	delete(resolver.allowApp, "user1/app00")
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.DeliverAppForTest(bg, "app00")
	if frame, ok := c.TryReceive(); ok {
		t.Fatalf("frame delivered after revocation: %+v (RT-002 violation)", frame)
	}
}

func wszCrossApplicationDenied(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	// user1 has scope on app00 only, not app01.
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	// user1 subscribes to app01 (which they cannot read).
	c := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app01"}, 0)
	hub.RegisterTestConn(c)

	appendFeedEvent(t, ctx, feed, "app01", "development")
	hub.DeliverAppForTest(bg, "app01")
	if frame, ok := c.TryReceive(); ok {
		t.Fatalf("cross-application frame delivered: %+v (AUTH-009 violation)", frame)
	}
}

func wszEnvironmentNarrowedFiltered(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true
	resolver.allowEnv["user1/app00/development"] = true
	resolver.allowEnv["user1/app00/production"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	// user1 subscribes narrowed to "development" only.
	c := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00", EnvironmentSlug: "development"}, 0)
	hub.RegisterTestConn(c)

	// Events on both environments are committed.
	appendFeedEvent(t, ctx, feed, "app00", "development")
	appendFeedEvent(t, ctx, feed, "app00", "production")
	hub.DeliverAppForTest(bg, "app00")

	// Only the development event is delivered (scope-filtered delivery).
	frame, ok := c.TryReceive()
	if !ok {
		t.Fatal("expected the development event to be delivered")
	}
	if frame.Type != realtime.ControlEvent {
		t.Fatalf("frame type = %q, want %q", frame.Type, realtime.ControlEvent)
	}
	// No second frame (the production event is filtered out).
	if frame, ok := c.TryReceive(); ok {
		t.Fatalf("production event leaked to development-narrowed subscription: %+v", frame)
	}
}

func wszPresenceScopeFiltered(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["viewer/app00"] = true
	resolver.allowApp["editor/app00"] = true
	resolver.allowEnv["viewer/app00/development"] = true
	resolver.allowEnv["editor/app00/development"] = true
	resolver.allowEnv["editor/app00/production"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	// editor joins presence on production (viewer cannot read production).
	if err := hub.JoinPresence(bg, realtime.PresenceEntry{SubjectID: "editor", ApplicationSlug: "app00", EnvironmentSlug: "production"}); err != nil {
		t.Fatalf("JoinPresence(editor, production): %v", err)
	}
	if err := hub.JoinPresence(bg, realtime.PresenceEntry{SubjectID: "editor", ApplicationSlug: "app00", EnvironmentSlug: "development"}); err != nil {
		t.Fatalf("JoinPresence(editor, development): %v", err)
	}

	// viewer only sees the development presence (RT-004: scope-filtered).
	entries, err := hub.Presence(bg, "viewer", "app00")
	if err != nil {
		t.Fatalf("Presence(viewer): %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("viewer sees %d entries, want 1 (scope-filtered)", len(entries))
	}
	if entries[0].EnvironmentSlug != "development" {
		t.Fatalf("viewer sees environment %q, want development", entries[0].EnvironmentSlug)
	}

	// A subject with no application scope gets ErrScopeDenied.
	if _, err := hub.Presence(bg, "mallory", "app00"); !errors.Is(err, realtime.ErrScopeDenied) {
		t.Fatalf("Presence(mallory): expected ErrScopeDenied, got %v", err)
	}
}

// ensure changefeed import is used.
var _ = changefeed.EventValueWritten
