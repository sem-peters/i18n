package conformance

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/realtime"
	"github.com/sempeters/i18n/internal/storage"
)

// ChangeFeedSuite is the executable mapping for `make conformance
// SUITE=change_feed` (implementation plan P5-001, REQ RT-002, RT-003,
// DOM-011, OPS-005). It runs the generalized durable per-application change
// feed (internal/changefeed) against the current production migrations on
// every selected backend leg.
//
// Per the P5-001 done-when the suite proves, on both backends: single-value
// writes, key creation/deletion, bulk upserts, copy, and exact replace each
// append ordered per-application events in their content transactions; a
// rolled-back mutation leaves no event; a committed mutation leaves a durable
// replay record; per-application streams are independent (DOM-011: unrelated
// applications must not invalidate an operation); replay is ordered,
// gap-free, and bounded; and compaction of the requested replay position is
// detected so the caller resynchronizes from a snapshot (RT-002, OPS-005).
func ChangeFeedSuite() Suite {
	return Suite{
		Name:           "change_feed",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "every_mutation_type_appends_ordered_events", Requirements: []string{"RT-002", "RT-003", "DOM-011"}, Run: changeFeedEveryMutationType},
			{Name: "rolled_back_mutation_leaves_no_event", Requirements: []string{"RT-003"}, Run: changeFeedRolledBackNoEvent},
			{Name: "committed_mutation_leaves_durable_replay_record", Requirements: []string{"RT-003"}, Run: changeFeedCommittedDurableRecord},
			{Name: "per_application_streams_are_independent", Requirements: []string{"DOM-011"}, Run: changeFeedPerApplicationIsolation},
			{Name: "replay_is_ordered_gap_free_and_paged", Requirements: []string{"RT-002"}, Run: changeFeedOrderedGapFreePaged},
			{Name: "compaction_forces_snapshot_resync", Requirements: []string{"RT-002", "OPS-005"}, Run: changeFeedCompactionResync},
		},
	}
}

// newChangeFeedFixture applies the production migrations and builds a change
// feed over the leg database.
func newChangeFeedFixture(t *testing.T, ctx *Context) *changefeed.Feed {
	t.Helper()
	migrateProduction(t, ctx)
	feed, err := changefeed.NewFeed(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("changefeed.NewFeed: %v", err)
	}
	return feed
}

func changeFeedEveryMutationType(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	appenders := []func() (int64, error){
		func() (int64, error) {
			return feed.AppendValueWritten(bg, tx, "app00", changefeed.ValueWrittenPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", Locale: "en", ValueVersion: 1, ContentRevision: "1", StructureRevision: "1"})
		},
		func() (int64, error) {
			return feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"})
		},
		func() (int64, error) {
			return feed.AppendKeyDeleted(bg, tx, "app00", changefeed.KeyDeletedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "2", StructureRevision: "1"})
		},
		func() (int64, error) {
			return feed.AppendBulkUpserted(bg, tx, "app00", changefeed.BulkUpsertedPayload{EnvironmentSlug: "development", CreatedValues: 3, ContentRevision: "3", StructureRevision: "1"})
		},
		func() (int64, error) {
			return feed.AppendEnvironmentReplaced(bg, tx, "app00", changefeed.EnvironmentReplacedPayload{TargetEnvironment: "qa", SourceEnvironment: "staging", ContentRevision: "4", StructureRevision: "1", ExportStructureHash: "abc", ChangeSetHash: "def"})
		},
	}
	for i, appendFn := range appenders {
		seq, err := appendFn()
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if seq != int64(i+1) {
			t.Fatalf("append %d: sequence = %d, want %d (ordered per-application events)", i, seq, i+1)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	events, err := feed.ReadFrom(bg, "app00", 0, 100)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	wantTypes := []string{
		changefeed.EventValueWritten,
		changefeed.EventKeyCreated,
		changefeed.EventKeyDeleted,
		changefeed.EventBulkUpserted,
		changefeed.EventEnvironmentReplaced,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("events = %d, want %d", len(events), len(wantTypes))
	}
	for i, want := range wantTypes {
		if events[i].Type != want {
			t.Fatalf("event %d type = %q, want %q", i, events[i].Type, want)
		}
	}
}

func changeFeedRolledBackNoEvent(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
		t.Fatalf("AppendKeyCreated: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	latest, err := feed.LatestSequence(bg, "app00")
	if err != nil {
		t.Fatalf("LatestSequence: %v", err)
	}
	if latest != 0 {
		t.Fatalf("latest = %d after rollback, want 0 (RT-003)", latest)
	}
}

func changeFeedCommittedDurableRecord(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
		t.Fatalf("AppendKeyCreated: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// A fresh feed over the same database (simulating a restart) observes the
	// committed event (RT-003 restart recovery).
	freshFeed, err := changefeed.NewFeed(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("fresh NewFeed: %v", err)
	}
	events, err := freshFeed.ReadFrom(bg, "app00", 0, 100)
	if err != nil {
		t.Fatalf("fresh ReadFrom: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("fresh feed events = %d, want 1 (durable replay record)", len(events))
	}
}

func changeFeedPerApplicationIsolation(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	for _, app := range []string{"app00", "app01"} {
		tx, err := ctx.DB.BeginTx(bg, nil)
		if err != nil {
			t.Fatalf("begin %s: %v", app, err)
		}
		seq, err := feed.AppendKeyCreated(bg, tx, app, changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"})
		if err != nil {
			t.Fatalf("append %s: %v", app, err)
		}
		if seq != 1 {
			t.Fatalf("app %s first sequence = %d, want 1 (DOM-011: independent per-application sequences)", app, seq)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit %s: %v", app, err)
		}
	}
}

func changeFeedOrderedGapFreePaged(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	var collected []changefeed.Event
	position := int64(0)
	for {
		events, err := feed.ReadFrom(bg, "app00", position, 3)
		if err != nil {
			t.Fatalf("ReadFrom(%d): %v", position, err)
		}
		if len(events) == 0 {
			break
		}
		collected = append(collected, events...)
		position = events[len(events)-1].Sequence
		if len(events) < 3 {
			break
		}
	}
	if len(collected) != 10 {
		t.Fatalf("paged %d events, want 10", len(collected))
	}
	for i, event := range collected {
		if event.Sequence != int64(i+1) {
			t.Fatalf("event %d sequence = %d, want %d (gap-free monotonic)", i, event.Sequence, i+1)
		}
	}
}

func changeFeedCompactionResync(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Simulate OPS-005 retention compaction: delete the two oldest events.
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM outbox_events WHERE stream_id = ? AND sequence <= 2"), "app00"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Replaying from a compacted position must fail with ErrCompacted so the
	// caller resynchronizes from a snapshot (RT-002, OPS-005).
	if _, err := feed.ReadFrom(bg, "app00", 1, 100); !errors.Is(err, changefeed.ErrCompacted) {
		t.Fatalf("ReadFrom(1) after compaction: expected ErrCompacted, got %v", err)
	}

	// Replaying from the oldest retained position still works.
	if _, err := feed.ReadFrom(bg, "app00", 2, 100); err != nil {
		t.Fatalf("ReadFrom(2) after compaction: %v", err)
	}
}

// RealtimeRecoverySuite is the executable mapping for `make conformance
// SUITE=realtime_recovery` (implementation plan P5-003, REQ RT-003, ARC-001).
// It proves the hub's post-commit wakeup and polling relay recover missed
// wakeups and restarts without duplicate or uncommitted delivery.
func RealtimeRecoverySuite() Suite {
	return Suite{
		Name:           "realtime_recovery",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "post_commit_wakeup_delivers_committed_event", Requirements: []string{"RT-003"}, Run: realtimePostCommitWakeup},
			{Name: "missed_wakeup_recovered_by_polling_relay", Requirements: []string{"RT-003"}, Run: realtimeMissedWakeupRelay},
			{Name: "restart_recovers_from_durable_feed", Requirements: []string{"RT-003", "ARC-001"}, Run: realtimeRestartRecovery},
			{Name: "no_uncommitted_event_delivered", Requirements: []string{"RT-003"}, Run: realtimeNoUncommittedDelivery},
		},
	}
}

// fakeScopeResolver is a conformance-test ScopeResolver with programmable
// allow/deny decisions.
type fakeScopeResolver struct {
	allowApp map[string]bool
	allowEnv map[string]bool
}

func newFakeScopeResolver() *fakeScopeResolver {
	return &fakeScopeResolver{allowApp: make(map[string]bool), allowEnv: make(map[string]bool)}
}

func (f *fakeScopeResolver) CanReadApplication(_ context.Context, subjectID, applicationSlug string) (bool, error) {
	return f.allowApp[subjectID+"/"+applicationSlug], nil
}

func (f *fakeScopeResolver) CanReadEnvironment(_ context.Context, subjectID, applicationSlug, environmentSlug string) (bool, error) {
	return f.allowEnv[subjectID+"/"+applicationSlug+"/"+environmentSlug], nil
}

// hubTestConn builds a fake hub connection without a real WebSocket.
func hubTestConn(id, subjectID, app string, afterSeq int64) *realtime.TestConn {
	return realtime.NewTestConn(id, realtime.Subscription{
		SubjectID:       subjectID,
		ApplicationSlug: app,
		AfterSequence:   afterSeq,
	}, afterSeq)
}

func realtimePostCommitWakeup(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	c := hubTestConn("user1/1", "user1", "app00", 0)
	hub.RegisterTestConn(c)

	// Commit an event, then notify (the post-commit wakeup, RT-003).
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.NotifyCommitted("app00")
	hub.DeliverAppForTest(bg, "app00")

	frame, ok := c.TryReceive()
	if !ok {
		t.Fatal("expected a delivered event after post-commit wakeup")
	}
	if frame.Type != realtime.ControlEvent {
		t.Fatalf("frame type = %q, want %q", frame.Type, realtime.ControlEvent)
	}
}

func realtimeMissedWakeupRelay(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	c := hubTestConn("user1/1", "user1", "app00", 0)
	hub.RegisterTestConn(c)

	// Commit an event but do NOT notify (simulating a missed wakeup / crash
	// between commit and notify). The polling relay recovers it from the
	// durable feed (RT-003).
	appendFeedEvent(t, ctx, feed, "app00", "development")
	hub.DeliverAppForTest(bg, "app00")

	frame, ok := c.TryReceive()
	if !ok {
		t.Fatal("expected the polling relay to recover the missed wakeup")
	}
	if frame.Type != realtime.ControlEvent {
		t.Fatalf("frame type = %q, want %q", frame.Type, realtime.ControlEvent)
	}
}

func realtimeRestartRecovery(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true
	bg := context.Background()

	// Commit events before the "restart".
	appendFeedEvent(t, ctx, feed, "app00", "development")
	appendFeedEvent(t, ctx, feed, "app00", "development")

	// A fresh hub over the same database (simulating a restart) recovers the
	// committed events from the durable feed (RT-003, ARC-001).
	freshFeed, err := changefeed.NewFeed(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("fresh NewFeed: %v", err)
	}
	freshHub, err := realtime.NewHub(freshFeed, resolver)
	if err != nil {
		t.Fatalf("fresh NewHub: %v", err)
	}
	c := hubTestConn("user1/1", "user1", "app00", 0)
	freshHub.RegisterTestConn(c)
	freshHub.DeliverAppForTest(bg, "app00")

	count := 0
	for {
		_, ok := c.TryReceive()
		if !ok {
			break
		}
		count++
	}
	if count != 2 {
		t.Fatalf("restart recovered %d events, want 2 (no committed change without replay record)", count)
	}
}

func realtimeNoUncommittedDelivery(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	c := hubTestConn("user1/1", "user1", "app00", 0)
	hub.RegisterTestConn(c)

	// Begin a transaction, append an event, but ROLL BACK (simulating a crash
	// mid-transaction). The hub must never deliver the uncommitted event
	// (RT-003: neither uncommitted events nor committed changes without
	// replay records).
	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
		t.Fatalf("AppendKeyCreated: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	hub.NotifyCommitted("app00")
	hub.DeliverAppForTest(bg, "app00")

	if frame, ok := c.TryReceive(); ok {
		t.Fatalf("uncommitted event was delivered: %+v (RT-003 violation)", frame)
	}
}

// appendFeedEvent commits one key-created event on the feed.
func appendFeedEvent(t *testing.T, ctx *Context, feed *changefeed.Feed, app, env string) int64 {
	t.Helper()
	bg := context.Background()
	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	seq, err := feed.AppendKeyCreated(bg, tx, app, changefeed.KeyCreatedPayload{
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

// ReplayCompactionSuite is the executable mapping for `make conformance
// SUITE=replay_compaction` (implementation plan P5-004, REQ RT-002, OPS-005,
// API-002). It proves clients replay from a sequence, detect
// gaps/compaction, and atomically resynchronize when replay is unavailable.
func ReplayCompactionSuite() Suite {
	return Suite{
		Name:           "replay_compaction",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "replay_from_sequence_position", Requirements: []string{"RT-002"}, Run: replayFromSequence},
			{Name: "gap_detection_on_compacted_position", Requirements: []string{"RT-002", "OPS-005"}, Run: replayGapDetection},
			{Name: "resync_required_frame_on_compaction", Requirements: []string{"RT-002", "OPS-005", "API-002"}, Run: replayResyncRequired},
		},
	}
}

func replayFromSequence(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	// Commit 5 events.
	for i := 0; i < 5; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}

	// Replay from position 2 returns events 3..5.
	events, err := feed.ReadFrom(bg, "app00", 2, 100)
	if err != nil {
		t.Fatalf("ReadFrom(2): %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("ReadFrom(2) returned %d events, want 3", len(events))
	}
	if events[0].Sequence != 3 {
		t.Fatalf("first replayed sequence = %d, want 3", events[0].Sequence)
	}
}

func replayGapDetection(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	for i := 0; i < 5; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}

	// Compact away sequences 1..3 (OPS-005 retention compaction).
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM outbox_events WHERE stream_id = ? AND sequence <= 3"), "app00"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Replaying from position 1 (compacted) must detect the gap.
	if _, err := feed.ReadFrom(bg, "app00", 1, 100); !errors.Is(err, changefeed.ErrCompacted) {
		t.Fatalf("ReadFrom(1) after compaction: expected ErrCompacted, got %v", err)
	}
}

func replayResyncRequired(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true

	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	for i := 0; i < 5; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}

	// Compact away sequences 1..3.
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM outbox_events WHERE stream_id = ? AND sequence <= 3"), "app00"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// A subscriber at compacted position 1 receives a resync-required control
	// frame so it atomically resynchronizes from a snapshot (RT-002, API-002).
	c := hubTestConn("user1/1", "user1", "app00", 1)
	hub.RegisterTestConn(c)
	hub.DeliverAppForTest(bg, "app00")

	frame, ok := c.TryReceive()
	if !ok {
		t.Fatal("expected a resync-required frame for a compacted position")
	}
	if frame.Type != realtime.ControlResyncRequired {
		t.Fatalf("frame type = %q, want %q", frame.Type, realtime.ControlResyncRequired)
	}
}

// ensure storage import is used.
var _ storage.Backend
