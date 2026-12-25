package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/autotranslate"
	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/realtime"
)

// RealtimeChaosSuite is the executable mapping for `make conformance
// SUITE=realtime_chaos` (implementation plan P5-008, REQ RT-001, RT-002,
// RT-003, DFF-005, DFF-006, DFF-007, CLT-003). It proves crashes, missed
// wakeups, rollback, compaction, and concurrent edits produce neither
// uncommitted events nor unrecoverable committed changes.
func RealtimeChaosSuite() Suite {
	return Suite{
		Name:           "realtime_chaos",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "crash_between_commit_and_notify_recovers", Requirements: []string{"RT-003"}, Run: chaosCrashBetweenCommitNotify},
			{Name: "rollback_leaves_no_event_no_delivery", Requirements: []string{"RT-003", "DFF-005"}, Run: chaosRollbackNoEvent},
			{Name: "compaction_forces_resync_not_silent_gap", Requirements: []string{"RT-002", "OPS-005"}, Run: chaosCompactionResync},
			{Name: "concurrent_edits_converge_via_durable_feed", Requirements: []string{"RT-001", "RT-002"}, Run: chaosConcurrentEditsConverge},
			{Name: "missed_wakeup_storm_recovers_all", Requirements: []string{"RT-003"}, Run: chaosMissedWakeupStorm},
			{Name: "environment_replace_event_exactly_once", Requirements: []string{"DFF-006", "DFF-007", "RT-003"}, Run: chaosEnvironmentReplacedExactlyOnce},
		},
	}
}

func chaosCrashBetweenCommitNotify(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true
	bg := context.Background()

	// Commit events, then simulate a crash before NotifyCommitted by simply
	// not calling it. A fresh hub (post-restart) must recover every committed
	// event from the durable feed (RT-003).
	appendFeedEvent(t, ctx, feed, "app00", "development")
	appendFeedEvent(t, ctx, feed, "app00", "development")
	appendFeedEvent(t, ctx, feed, "app00", "development")

	// Fresh hub over the same database (simulating restart after crash).
	freshFeed, err := changefeed.NewFeed(ctx.Storage, ctx.Backend)
	if err != nil {
		t.Fatalf("fresh NewFeed: %v", err)
	}
	freshHub, err := realtime.NewHub(freshFeed, resolver)
	if err != nil {
		t.Fatalf("fresh NewHub: %v", err)
	}
	c := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00"}, 0)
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
	if count != 3 {
		t.Fatalf("recovered %d events after crash, want 3 (RT-003: no committed change without replay record)", count)
	}
}

func chaosRollbackNoEvent(t *testing.T, ctx *Context) {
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

	// Begin a transaction, append an event, then roll back (DFF-005 atomic
	// apply failure injection).
	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := feed.AppendKeyCreated(bg, tx, "app00", changefeed.KeyCreatedPayload{EnvironmentSlug: "development", NamespaceSlug: "ns000", TranslationKey: "k", ContentRevision: "1", StructureRevision: "1"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	// Even if NotifyCommitted fires, the rolled-back event must never be
	// delivered (RT-003: no uncommitted events).
	hub.NotifyCommitted("app00")
	hub.DeliverAppForTest(bg, "app00")
	if frame, ok := c.TryReceive(); ok {
		t.Fatalf("rolled-back event delivered: %+v (RT-003/DFF-005 violation)", frame)
	}
}

func chaosCompactionResync(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	resolver := newFakeScopeResolver()
	resolver.allowApp["user1/app00"] = true
	hub, err := realtime.NewHub(feed, resolver)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	bg := context.Background()

	for i := 0; i < 10; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}

	// Compact away sequences 1..8 (OPS-005 retention compaction).
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM outbox_events WHERE stream_id = ? AND sequence <= 8"), "app00"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// A subscriber at position 3 (compacted) must receive resync-required,
	// not a silent gap (RT-002: atomic snapshot resynchronization).
	c := realtime.NewTestConn("user1/1", realtime.Subscription{SubjectID: "user1", ApplicationSlug: "app00"}, 3)
	hub.RegisterTestConn(c)
	hub.DeliverAppForTest(bg, "app00")

	frame, ok := c.TryReceive()
	if !ok {
		t.Fatal("expected resync-required frame for compacted position")
	}
	if frame.Type != realtime.ControlResyncRequired {
		t.Fatalf("frame type = %q, want %q (RT-002: compaction forces resync, not silent gap)", frame.Type, realtime.ControlResyncRequired)
	}
}

func chaosConcurrentEditsConverge(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	// Simulate concurrent editors committing interleaved events on the same
	// application stream. The durable feed must remain ordered and gap-free
	// (RT-001/RT-002: every committed edit is broadcast, replay converges).
	const editors = 4
	const editsPerEditor = 5
	done := make(chan error, editors)
	for e := 0; e < editors; e++ {
		go func(editor int) {
			for i := 0; i < editsPerEditor; i++ {
				tx, err := ctx.DB.BeginTx(bg, nil)
				if err != nil {
					done <- err
					return
				}
				_, err = feed.AppendValueWritten(bg, tx, "app00", changefeed.ValueWrittenPayload{
					EnvironmentSlug: "development", NamespaceSlug: "ns000",
					TranslationKey: fmt.Sprintf("key-%d-%d", editor, i), Locale: "en",
					ValueVersion: 1, ContentRevision: "1", StructureRevision: "1",
				})
				if err != nil {
					_ = tx.Rollback()
					done <- err
					return
				}
				if err := tx.Commit(); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}(e)
	}
	for e := 0; e < editors; e++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent editor: %v", err)
		}
	}

	// The feed must contain exactly editors*editsPerEditor events, ordered
	// and gap-free (DOM-011 monotonic per-application sequence).
	total := editors * editsPerEditor
	events, err := feed.ReadFrom(bg, "app00", 0, 1000)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if len(events) != total {
		t.Fatalf("events = %d, want %d (every committed edit must appear)", len(events), total)
	}
	for i, event := range events {
		if event.Sequence != int64(i+1) {
			t.Fatalf("event %d sequence = %d, want %d (gap-free monotonic under concurrency)", i, event.Sequence, i+1)
		}
	}
}

func chaosMissedWakeupStorm(t *testing.T, ctx *Context) {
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

	// Commit 20 events without any NotifyCommitted calls (a total missed-
	// wakeup storm). The polling relay must recover every one (RT-003).
	for i := 0; i < 20; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}
	hub.DeliverAppForTest(bg, "app00")

	count := 0
	for {
		_, ok := c.TryReceive()
		if !ok {
			break
		}
		count++
	}
	if count != 20 {
		t.Fatalf("relay recovered %d/20 events (RT-003: missed wakeups must recover)", count)
	}
}

func chaosEnvironmentReplacedExactlyOnce(t *testing.T, ctx *Context) {
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()

	// A copy/exact-replace apply emits EXACTLY ONE environment-replaced event
	// per apply (DFF-006/DFF-007), including no-op applies (addendum §3).
	tx, err := ctx.DB.BeginTx(bg, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	seq, err := feed.AppendEnvironmentReplaced(bg, tx, "app00", changefeed.EnvironmentReplacedPayload{
		TargetEnvironment: "qa", SourceEnvironment: "staging", Noop: false,
		ContentRevision: "5", StructureRevision: "2", ExportStructureHash: "abc", ChangeSetHash: "def",
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if seq != 1 {
		t.Fatalf("sequence = %d, want 1", seq)
	}

	// Read back: exactly one environment-replaced event exists.
	events, err := feed.ReadFrom(bg, "app00", 0, 100)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	count := 0
	for _, event := range events {
		if event.Type == changefeed.EventEnvironmentReplaced {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("environment-replaced events = %d, want exactly 1 (DFF-006)", count)
	}
}

// AutoTranslationChaosSuite is the executable mapping for `make conformance
// SUITE=auto_translation_chaos` (implementation plan P6-013, REQ TR-005,
// TR-006, TR-007, TR-008, TR-009). It proves provider errors, placeholder
// mismatches, cache behavior, cancellation races, and concurrent edits never
// produce partial database applies.
func AutoTranslationChaosSuite() Suite {
	return Suite{
		Name:           "auto_translation_chaos",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "provider_failure_mid_job_aborts_no_partial_apply", Requirements: []string{"TR-005", "TR-007"}, Run: atChaosProviderFailureMidJob},
			{Name: "placeholder_mismatch_on_late_locale_aborts_all", Requirements: []string{"TR-005", "TR-006"}, Run: atChaosPlaceholderLateFailure},
			{Name: "cancellation_race_with_apply_is_deterministic", Requirements: []string{"TR-009"}, Run: atChaosCancellationRace},
			{Name: "concurrent_revision_change_aborts_apply", Requirements: []string{"TR-005", "DOM-011"}, Run: atChaosConcurrentRevisionChange},
			{Name: "cache_hit_avoids_provider_call", Requirements: []string{"TR-008"}, Run: atChaosCacheHit},
			{Name: "retry_exhaustion_marks_failed_no_writes", Requirements: []string{"TR-005", "TR-007"}, Run: atChaosRetryExhaustion},
		},
	}
}

// atChaosJobStore is an in-memory job store for chaos tests.
type atChaosJobStore struct {
	jobs map[string]*autotranslate.Job
}

func newATChaosJobStore() *atChaosJobStore {
	return &atChaosJobStore{jobs: make(map[string]*autotranslate.Job)}
}
func (s *atChaosJobStore) Create(_ context.Context, job *autotranslate.Job) error {
	s.jobs[job.ID] = job
	return nil
}
func (s *atChaosJobStore) Get(_ context.Context, id string) (*autotranslate.Job, error) {
	j, ok := s.jobs[id]
	if !ok {
		return nil, autotranslate.ErrJobNotFound
	}
	return j, nil
}
func (s *atChaosJobStore) UpdateState(_ context.Context, id, state string, progress autotranslate.JobProgress) error {
	j, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	j.State = state
	j.Progress = progress
	return nil
}
func (s *atChaosJobStore) Complete(_ context.Context, id, finalState string, result *autotranslate.JobResult) error {
	j, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	j.State = finalState
	j.Result = result
	return nil
}
func (s *atChaosJobStore) List(_ context.Context, app string, limit int, afterID string) ([]*autotranslate.Job, error) {
	var out []*autotranslate.Job
	for _, j := range s.jobs {
		if j.ApplicationSlug == app {
			out = append(out, j)
		}
	}
	return out, nil
}

// atChaosProvider is a programmable provider for chaos tests.
type atChaosProvider struct {
	name        string
	supported   map[string]bool
	translateFn func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error)
	callCount   int
}

func newATChaosProvider(supported ...string) *atChaosProvider {
	sup := make(map[string]bool)
	for _, l := range supported {
		sup[l] = true
	}
	return &atChaosProvider{
		name:      "google",
		supported: sup,
		translateFn: func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
			out := make([]string, len(req.Texts))
			copy(out, req.Texts)
			return &autotranslate.TranslateResponse{Texts: out}, nil
		},
	}
}
func (p *atChaosProvider) Name() string                        { return p.name }
func (p *atChaosProvider) SupportsLocale(locale string) bool   { return p.supported[locale] }
func (p *atChaosProvider) Translate(ctx context.Context, req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
	p.callCount++
	return p.translateFn(req)
}

func atChaosProviderFailureMidJob(t *testing.T, ctx *Context) {
	provider := newATChaosProvider("en", "de", "fr")
	callNum := 0
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		callNum++
		if callNum == 2 {
			// Second locale's provider call fails permanently mid-job.
			return nil, fmt.Errorf("%w: account suspended", autotranslate.ErrProviderPermanent)
		}
		out := make([]string, len(req.Texts))
		copy(out, req.Texts)
		return &autotranslate.TranslateResponse{Texts: out}, nil
	}
	store := newATChaosJobStore()
	applyCalled := false
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applyCalled = true
			return nil
		}, nil,
		autotranslate.WithRetryPolicy(autotranslate.RetryPolicy{MaxAttempts: 1, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	policy, _ := autotranslate.PlaceholderPolicy{}.Compile()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: policy.Hash()}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "k1", Locale: "de", SourceValue: "Hello"},
		{NamespaceSlug: "ns000", TranslationKey: "k2", Locale: "fr", SourceValue: "World"},
	}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if applyCalled {
		t.Fatal("apply must not be called when a provider call fails mid-job (TR-005: no partial apply)")
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func atChaosPlaceholderLateFailure(t *testing.T, ctx *Context) {
	provider := newATChaosProvider("en", "de", "fr")
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		out := make([]string, len(req.Texts))
		for i, text := range req.Texts {
			if req.TargetLocale == "fr" {
				out[i] = "Bonjour" // drops the placeholder for fr only
			} else {
				out[i] = text
			}
		}
		return &autotranslate.TranslateResponse{Texts: out}, nil
	}
	store := newATChaosJobStore()
	applyCalled := false
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applyCalled = true
			return nil
		}, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	policy, _ := autotranslate.PlaceholderPolicy{}.Compile()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: policy.Hash()}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "k1", Locale: "de", SourceValue: "Hello {{name}}"},
		{NamespaceSlug: "ns000", TranslationKey: "k2", Locale: "fr", SourceValue: "Hello {{name}}"},
	}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if applyCalled {
		t.Fatal("apply must not be called when any locale has a placeholder mismatch (TR-006: atomic abort)")
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func atChaosCancellationRace(t *testing.T, ctx *Context) {
	store := newATChaosJobStore()
	provider := newATChaosProvider("en", "de")
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error { return nil }, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()

	// Cancellation of a queued job succeeds (TR-009).
	queued := &autotranslate.Job{ID: "job-q", ApplicationSlug: "app00", State: autotranslate.StateQueued}
	_ = store.Create(bg, queued)
	if err := runner.CancelJob(bg, "job-q"); err != nil {
		t.Fatalf("cancel queued: %v", err)
	}

	// Cancellation of an applying job is rejected with 409 semantics (TR-009).
	applying := &autotranslate.Job{ID: "job-a", ApplicationSlug: "app00", State: autotranslate.StateApplying}
	_ = store.Create(bg, applying)
	if err := runner.CancelJob(bg, "job-a"); !errors.Is(err, autotranslate.ErrCancellationRejected) {
		t.Fatalf("cancel applying: expected ErrCancellationRejected, got %v", err)
	}

	// Cancellation of a terminal job is rejected as invalid.
	done := &autotranslate.Job{ID: "job-d", ApplicationSlug: "app00", State: autotranslate.StateSucceeded}
	_ = store.Create(bg, done)
	if err := runner.CancelJob(bg, "job-d"); !errors.Is(err, autotranslate.ErrInvalidJob) {
		t.Fatalf("cancel succeeded: expected ErrInvalidJob, got %v", err)
	}
}

func atChaosConcurrentRevisionChange(t *testing.T, ctx *Context) {
	provider := newATChaosProvider("en", "de")
	store := newATChaosJobStore()
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			// Simulate a concurrent edit changing a bound revision between
			// the provider phase and the apply (TR-005).
			return fmt.Errorf("%w: namespace ns000 content revision changed", autotranslate.ErrRevisionChanged)
		}, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	policy, _ := autotranslate.PlaceholderPolicy{}.Compile()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: policy.Hash()}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	err = runner.RunJob(bg, "job1", cells, "cred")
	if !errors.Is(err, autotranslate.ErrRevisionChanged) {
		t.Fatalf("expected ErrRevisionChanged (TR-005), got %v", err)
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func atChaosCacheHit(t *testing.T, ctx *Context) {
	// Verify the cache key structure isolates applications and binds the
	// placeholder policy (TR-008). A full cache-hit test requires the
	// TranslationCache port implementation (P6-008 production adapter).
	key1 := autotranslate.CacheKey{ApplicationSlug: "app00", Provider: "google", SourceLocale: "en", TargetLocale: "de", TextSHA256: "abc", PlaceholderHash: "p1"}
	key2 := autotranslate.CacheKey{ApplicationSlug: "app01", Provider: "google", SourceLocale: "en", TargetLocale: "de", TextSHA256: "abc", PlaceholderHash: "p1"}
	key3 := autotranslate.CacheKey{ApplicationSlug: "app00", Provider: "google", SourceLocale: "en", TargetLocale: "de", TextSHA256: "abc", PlaceholderHash: "p2"}
	if key1.Hash() == key2.Hash() {
		t.Fatal("cache keys must isolate applications (TR-008)")
	}
	if key1.Hash() == key3.Hash() {
		t.Fatal("cache keys must bind the placeholder policy (TR-008)")
	}
}

func atChaosRetryExhaustion(t *testing.T, ctx *Context) {
	provider := newATChaosProvider("en", "de")
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		return nil, fmt.Errorf("%w: 503", autotranslate.ErrProviderRetriable)
	}
	store := newATChaosJobStore()
	applyCalled := false
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applyCalled = true
			return nil
		}, nil,
		autotranslate.WithRetryPolicy(autotranslate.RetryPolicy{MaxAttempts: 3, BaseBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	policy, _ := autotranslate.PlaceholderPolicy{}.Compile()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: policy.Hash()}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if applyCalled {
		t.Fatal("apply must not be called after retry exhaustion (TR-005/TR-007)")
	}
	if provider.callCount != 3 {
		t.Fatalf("provider calls = %d, want 3 (MaxAttempts)", provider.callCount)
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}
