package audit

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
)

// This file is the P2-012 round-2 companion to internal/audit/translations.go.
// Round-1 review dispositions pinned here: M1 (emission off the request path —
// RecordAudit never blocks on the appender), M2 (drops and failures are
// counted and reported with identity, never silent), quality minors 1-3
// (explicit actor-type mapping, per-action identity requirements, positive
// content-revision guard), UX minors 2-3 (AuditFailure carries the event
// identity; nil-onError falls back to kind-specific slog messages), and tests
// minor 1 (the slog fallback block is covered).

// translationEvent builds a minimal valid contract-level translation audit
// event.
func translationEvent() translations.AuditEvent {
	return translations.AuditEvent{
		Action:          translations.ActionKeyCreated,
		ActorType:       translations.AuditActorTypeUser,
		ActorID:         "user-1",
		ApplicationSlug: "acme",
		EnvironmentSlug: "dev",
		NamespaceSlug:   "app",
		Key:             "home.title",
		ContentRevision: 7,
		AuditChangeCounts: map[string]string{
			"created": "1",
		},
		IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}
}

// failureCapture collects AuditFailures from the bridge's onError path.
type failureCapture struct {
	mu       sync.Mutex
	failures []AuditFailure
}

func (c *failureCapture) record(failure AuditFailure) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failures = append(c.failures, failure)
}

func (c *failureCapture) snapshot() []AuditFailure {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]AuditFailure(nil), c.failures...)
}

func (c *failureCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.failures)
}

// blockingKeySource blocks every KeyMaterial call until release is closed,
// and signals entered on the first call. It simulates a stalled secrets store
// (round-1 M1/M2 lock-contention stand-in) deterministically.
// blockingKeySource blocks every KeyMaterial call until unblock is called,
// and signals entered on the first call. It simulates a stalled secrets store
// (round-1 M1/M2 lock-contention stand-in) deterministically. Round-2 H: the
// block is CTX-AWARE — if the caller's context expires first (the background
// append's recordAuditTimeout bound), the call fails instead of hanging
// forever — and unblock is idempotent (sync.Once), so deferred cleanup can
// never double-close or hang a failing test.
type blockingKeySource struct {
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newBlockingKeySource() *blockingKeySource {
	return &blockingKeySource{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *blockingKeySource) KeyMaterial(ctx context.Context, _ string) ([]byte, error) {
	s.enteredOnce.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return testKeyMaterial, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// unblock releases every pending and future KeyMaterial call; idempotent.
func (s *blockingKeySource) unblock() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// newTestBridge builds a bridge over a fresh appender on handle, registers the
// active key, and schedules Close. Returns the bridge and the failure capture.
// The bridge's emission clock is the fixed test clock so occurred_at stays
// deterministic (round-2 F).
func newTestBridge(t *testing.T, handle *contract.Handle, options ...TranslationBridgeOption) (*TranslationBridge, *failureCapture) {
	t.Helper()
	appender := newTestAppender(t, handle)
	if _, err := appender.EnsureActiveKey(context.Background()); err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	capture := &failureCapture{}
	options = append([]TranslationBridgeOption{WithBridgeClock(fixedClock())}, options...)
	bridge := NewTranslationBridge(appender, capture.record, options...)
	t.Cleanup(bridge.Close)
	return bridge, capture
}

// flushBridge flushes with a generous bound; tests assert durable rows only
// after this returns.
func flushBridge(t *testing.T, bridge *TranslationBridge) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := bridge.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

// TestEventFromTranslationMapsIdentity proves the contract-to-durable mapping:
// explicit actor-type constant mapping, application scope, the content
// revision binding, and the resource identity riding in change_counts alongside
// the operation's counts — with identity entries winning over any count entry
// that tries to spoof them (anti-spoofing invariant; pinned here at unit level
// per round-1 tests minor 2, noted in ADR-0037).
func TestEventFromTranslationMapsIdentity(t *testing.T) {
	event := translationEvent()
	// A count entry that collides with an identity name must not spoof the
	// resource identity: the bridge writes identity AFTER the counts.
	event.AuditChangeCounts["key"] = "spoofed"
	durable, err := eventFromTranslation(event)
	if err != nil {
		t.Fatalf("eventFromTranslation: %v", err)
	}
	if durable.ScopeType != ScopeTypeApplication || durable.ScopeID != "acme" {
		t.Errorf("scope = %s/%s, want application/acme", durable.ScopeType, durable.ScopeID)
	}
	if durable.Action != string(translations.ActionKeyCreated) {
		t.Errorf("action = %q, want %q", durable.Action, translations.ActionKeyCreated)
	}
	if durable.ActorType != ActorTypeUser || durable.ActorID != "user-1" {
		t.Errorf("actor = %s/%s, want user/user-1", durable.ActorType, durable.ActorID)
	}
	if durable.ContentRevision == nil || *durable.ContentRevision != 7 {
		t.Errorf("content revision = %v, want 7", durable.ContentRevision)
	}
	if durable.StructureRevision != nil {
		t.Errorf("structure revision = %v, want nil (not applicable to translation writes)", *durable.StructureRevision)
	}
	if durable.IdempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotency key = %q", durable.IdempotencyKey)
	}
	for key, want := range map[string]string{
		"created":     "1",
		"environment": "dev",
		"namespace":   "app",
		"key":         "home.title",
	} {
		if got := durable.ChangeCounts[key]; got != want {
			t.Errorf("changeCounts[%q] = %q, want %q", key, got, want)
		}
	}
	if _, present := durable.ChangeCounts["locale"]; present {
		t.Errorf("locale present for a key-level event, want absent")
	}

	// A value-level event carries the locale and maps the API-key actor type
	// constant explicitly (round-1 quality minor 1).
	valueEvent := translationEvent()
	valueEvent.Action = translations.ActionValueWritten
	valueEvent.ActorType = translations.AuditActorTypeAPIKey
	valueEvent.Locale = "de"
	durable, err = eventFromTranslation(valueEvent)
	if err != nil {
		t.Fatalf("eventFromTranslation value event: %v", err)
	}
	if durable.ActorType != ActorTypeAPIKey {
		t.Errorf("actor type = %q, want %q (explicit constant mapping)", durable.ActorType, ActorTypeAPIKey)
	}
	if got := durable.ChangeCounts["locale"]; got != "de" {
		t.Errorf("changeCounts[locale] = %q, want de", got)
	}
}

// TestEventFromTranslationRejectsInvalid proves the mapping fails closed on
// every round-1 quality guard: unrecognized actor type or action, missing
// per-action identity components, locale rules, and the positive
// content-revision guard — before anything reaches the appender.
func TestEventFromTranslationRejectsInvalid(t *testing.T) {
	for name, mutate := range map[string]func(*translations.AuditEvent){
		"unknown actor type":          func(e *translations.AuditEvent) { e.ActorType = "service-account" },
		"empty actor type":            func(e *translations.AuditEvent) { e.ActorType = "" },
		"unknown action":              func(e *translations.AuditEvent) { e.Action = translations.AuditAction("translation.key.evil") },
		"empty action":                func(e *translations.AuditEvent) { e.Action = "" },
		"missing application":         func(e *translations.AuditEvent) { e.ApplicationSlug = "" },
		"missing environment":         func(e *translations.AuditEvent) { e.EnvironmentSlug = "" },
		"missing namespace":           func(e *translations.AuditEvent) { e.NamespaceSlug = "" },
		"missing key":                 func(e *translations.AuditEvent) { e.Key = "" },
		"zero content revision":       func(e *translations.AuditEvent) { e.ContentRevision = 0 },
		"negative content revision":   func(e *translations.AuditEvent) { e.ContentRevision = -1 },
		"key-level event with locale": func(e *translations.AuditEvent) { e.Locale = "en" },
		"value-level event without locale": func(e *translations.AuditEvent) {
			e.Action = translations.ActionValueWritten
			e.Locale = ""
		},
	} {
		event := translationEvent()
		mutate(&event)
		if _, err := eventFromTranslation(event); err == nil {
			t.Errorf("%s: eventFromTranslation succeeded, want rejection", name)
		}
	}
}

// bulkAggregateEvent builds a minimal valid aggregate-level contract event
// (P3-005 round-2 F1: the B2 bridge fix needs bridge-level executable
// coverage — the conformance suite's recordingAudit mock never touches
// eventFromTranslation).
func bulkAggregateEvent() translations.AuditEvent {
	return translations.AuditEvent{
		Action:          translations.ActionBulkUpserted,
		ActorType:       translations.AuditActorTypeAPIKey,
		ActorID:         "key-1",
		ApplicationSlug: "acme",
		EnvironmentSlug: "dev",
		// NamespaceSlug, Key, Locale are empty BY DESIGN for aggregate events
		// (ADR-0042 §2): one batch spans many scopes.
		ContentRevision: 3,
		AuditChangeCounts: map[string]string{
			"createdKeys":     "2",
			"createdValues":   "5",
			"modifiedValues":  "3",
			"deletedValues":   "1",
			"unchangedValues": "4",
		},
		IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}
}

// TestEventFromTranslationMapsAggregateEvent proves the P3-005 B2 bridge fix:
// an aggregate-level bulk-upsert event maps correctly — environment-only
// identity (no namespace/key/locale entries in change_counts), all five
// bounded aggregate counts preserved, positive content revision required.
// Mutation-tested: reverting the B2 fix (removing ActionBulkUpserted from
// validTranslationActions or restoring the unconditional namespace/key
// requirement) makes this test fail.
func TestEventFromTranslationMapsAggregateEvent(t *testing.T) {
	durable, err := eventFromTranslation(bulkAggregateEvent())
	if err != nil {
		t.Fatalf("eventFromTranslation(aggregate): %v", err)
	}
	if durable.Action != string(translations.ActionBulkUpserted) {
		t.Errorf("action = %q, want %q", durable.Action, translations.ActionBulkUpserted)
	}
	if durable.ScopeType != ScopeTypeApplication || durable.ScopeID != "acme" {
		t.Errorf("scope = %s/%s, want application/acme", durable.ScopeType, durable.ScopeID)
	}
	if durable.ActorType != ActorTypeAPIKey || durable.ActorID != "key-1" {
		t.Errorf("actor = %s/%s, want api-key/key-1", durable.ActorType, durable.ActorID)
	}
	if durable.ContentRevision == nil || *durable.ContentRevision != 3 {
		t.Errorf("content revision = %v, want 3", durable.ContentRevision)
	}
	if durable.IdempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotency key = %q", durable.IdempotencyKey)
	}
	// All five bounded aggregate counts are preserved.
	for key, want := range map[string]string{
		"createdKeys":     "2",
		"createdValues":   "5",
		"modifiedValues":  "3",
		"deletedValues":   "1",
		"unchangedValues": "4",
		"environment":     "dev",
	} {
		if got := durable.ChangeCounts[key]; got != want {
			t.Errorf("changeCounts[%q] = %q, want %q", key, got, want)
		}
	}
	// Aggregate events carry NO namespace/key/locale identity entries — those
	// are empty by design and must be omitted, not written as empty strings.
	for _, absent := range []string{"namespace", "key", "locale"} {
		if _, present := durable.ChangeCounts[absent]; present {
			t.Errorf("changeCounts[%q] present for an aggregate event, want absent (env-only identity)", absent)
		}
	}
}

// TestEventFromTranslationRejectsInvalidAggregate proves the aggregate-level
// mapping fails closed: an aggregate event carrying namespace/key/locale
// identity is rejected (those fields are empty by design — a non-empty value
// is a wiring bug), and a non-positive content revision is rejected (the same
// positive-revision guard every translation action carries).
func TestEventFromTranslationRejectsInvalidAggregate(t *testing.T) {
	for name, mutate := range map[string]func(*translations.AuditEvent){
		"aggregate with namespace": func(e *translations.AuditEvent) { e.NamespaceSlug = "app" },
		"aggregate with key":       func(e *translations.AuditEvent) { e.Key = "home.title" },
		"aggregate with locale":    func(e *translations.AuditEvent) { e.Locale = "en" },
		"aggregate zero revision":  func(e *translations.AuditEvent) { e.ContentRevision = 0 },
		"aggregate negative revision": func(e *translations.AuditEvent) {
			e.ContentRevision = -1
		},
		"aggregate missing application": func(e *translations.AuditEvent) { e.ApplicationSlug = "" },
		"aggregate missing environment": func(e *translations.AuditEvent) { e.EnvironmentSlug = "" },
	} {
		event := bulkAggregateEvent()
		mutate(&event)
		if _, err := eventFromTranslation(event); err == nil {
			t.Errorf("%s: eventFromTranslation succeeded, want rejection", name)
		}
	}
}

// TestTranslationBridgeAppendsAggregateEvent is the positive control at the
// bridge level: a well-formed aggregate event is enqueued, appended by the
// background appender, and durable after Flush — proving the B2 fix end to
// end through the real TranslationBridge (not a mock), with the durable row
// carrying the aggregate action and counts.
func TestTranslationBridgeAppendsAggregateEvent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)

		bridge.RecordAudit(ctx, bulkAggregateEvent())
		flushBridge(t, bridge)
		if got := capture.count(); got != 0 {
			t.Fatalf("onError captured %d failures on the clean aggregate path: %v", got, capture.snapshot())
		}
		if got := countAuditEvents(t, handle); got != 1 {
			t.Fatalf("audit_events = %d, want 1 (aggregate event appended)", got)
		}
		if got := bridge.Appended(); got != 1 {
			t.Errorf("Appended() = %d, want 1", got)
		}
		if got := bridge.Failures(); got != 0 {
			t.Errorf("Failures() = %d, want 0 (the B2 fix must not reject aggregate events)", got)
		}

		stored, err := ReadEvent(ctx, handle, handle.Backend, 1)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		if stored.Action != string(translations.ActionBulkUpserted) {
			t.Errorf("stored action = %q, want %q", stored.Action, translations.ActionBulkUpserted)
		}
		for key, want := range map[string]string{
			"createdKeys": "2", "createdValues": "5", "modifiedValues": "3",
			"deletedValues": "1", "unchangedValues": "4", "environment": "dev",
		} {
			if got := stored.ChangeCounts[key]; got != want {
				t.Errorf("stored changeCounts[%q] = %q, want %q", key, got, want)
			}
		}
		for _, absent := range []string{"namespace", "key", "locale"} {
			if _, present := stored.ChangeCounts[absent]; present {
				t.Errorf("stored changeCounts[%q] present, want absent", absent)
			}
		}
	})
}

// TestTranslationBridgeRejectsInvalidAggregateThroughOnError proves the
// bridge-level fail-closed path for aggregate events: an aggregate event
// carrying namespace identity is rejected at mapping time, counted as a
// failure, and reported through onError with the event identity — never
// silently dropped and never appended.
func TestTranslationBridgeRejectsInvalidAggregateThroughOnError(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)

		event := bulkAggregateEvent()
		event.NamespaceSlug = "app" // wiring bug: aggregate events must not carry namespace
		bridge.RecordAudit(ctx, event)
		flushBridge(t, bridge)

		if got := capture.count(); got != 1 {
			t.Fatalf("onError captured %d failures, want 1 (mapping rejection)", got)
		}
		failure := capture.snapshot()[0]
		if failure.Kind != FailureKindMappingRejected {
			t.Errorf("failure kind = %q, want %q", failure.Kind, FailureKindMappingRejected)
		}
		if failure.Action != string(translations.ActionBulkUpserted) {
			t.Errorf("failure action = %q, want %q", failure.Action, translations.ActionBulkUpserted)
		}
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (rejected event never appended)", got)
		}
		if got := bridge.Failures(); got != 1 {
			t.Errorf("Failures() = %d, want 1", got)
		}
		if got := bridge.Appended(); got != 0 {
			t.Errorf("Appended() = %d, want 0", got)
		}
	})
}

// TestTranslationBridgeAppendsValidEvent is the positive control: a
// well-formed contract event is enqueued, appended by the background appender,
// and durable after Flush — so the rejection tests are proven to have teeth.
// It also proves the appended event hash-chains (the chain verifies end to
// end) and that the counters reflect the append.
func TestTranslationBridgeAppendsValidEvent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)

		bridge.RecordAudit(ctx, translationEvent())
		flushBridge(t, bridge)
		if got := capture.count(); got != 0 {
			t.Fatalf("onError captured %d failures on the clean path: %v", got, capture.snapshot())
		}
		if got := countAuditEvents(t, handle); got != 1 {
			t.Fatalf("audit_events = %d, want 1 (valid event appended)", got)
		}
		if got := bridge.Appended(); got != 1 {
			t.Errorf("Appended() = %d, want 1", got)
		}
		if got := bridge.Drops(); got != 0 {
			t.Errorf("Drops() = %d, want 0", got)
		}
		if got := bridge.Failures(); got != 0 {
			t.Errorf("Failures() = %d, want 0", got)
		}

		// The mapped durable event carries the full mutation identity.
		stored, err := ReadEvent(ctx, handle, handle.Backend, 1)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		if stored.ScopeType != ScopeTypeApplication || stored.ScopeID != "acme" {
			t.Errorf("event scope = %s/%s, want application/acme", stored.ScopeType, stored.ScopeID)
		}
		if stored.Action != string(translations.ActionKeyCreated) {
			t.Errorf("event action = %q, want %q", stored.Action, translations.ActionKeyCreated)
		}
		if stored.ActorType != ActorTypeUser || stored.ActorID != "user-1" {
			t.Errorf("event actor = %s/%s, want user/user-1", stored.ActorType, stored.ActorID)
		}
		if stored.ContentRevision == nil || *stored.ContentRevision != 7 {
			t.Errorf("event content revision = %v, want 7", stored.ContentRevision)
		}
		if stored.IdempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
			t.Errorf("event idempotency key = %q", stored.IdempotencyKey)
		}
		for key, want := range map[string]string{
			"created":     "1",
			"environment": "dev",
			"namespace":   "app",
			"key":         "home.title",
		} {
			if got := stored.ChangeCounts[key]; got != want {
				t.Errorf("change_counts[%q] = %q, want %q", key, got, want)
			}
		}

		// The appended event hash-chains: verification recomputes every link.
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	})
}

// TestTranslationBridgeRecordAuditDoesNotBlock is the round-1 M1 evidence: with
// the appender stalled (key-material load blocked), RecordAudit still returns
// immediately — the request path never waits on the durable append.
func TestTranslationBridgeRecordAuditDoesNotBlock(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		// Rebuild the appender over a blocking source: the first append stalls
		// inside the key-material load.
		blocking := newBlockingKeySource()
		stalled, err := NewAppender(handle, handle.Backend, blocking, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := stalled.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewTranslationBridge(stalled, nil)
		// Round-2 H: defer order matters — unblock runs BEFORE Close (LIFO),
		// so a failing assertion can never hang the deferred Close on the
		// stalled source. The ctx-aware source additionally bounds any residual
		// wait by the append timeout.
		defer bridge.Close()
		defer blocking.unblock()

		start := time.Now()
		bridge.RecordAudit(ctx, translationEvent())
		elapsed := time.Since(start)
		// Round-2 H: tightened from 500ms to 10ms — the enqueue path is pure
		// CPU (map + channel send), microseconds even under -race; ADR-0037
		// claims microseconds, and the threshold must be able to catch a
		// regression to synchronous appending.
		if elapsed > 10*time.Millisecond {
			t.Fatalf("RecordAudit blocked for %v with a stalled appender; want immediate return (M1)", elapsed)
		}
		// The background appender is now stalled inside the key load.
		select {
		case <-blocking.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("background appender never reached the key-material load")
		}
		// Release the stall: the queued event lands durably.
		blocking.unblock()
		flushBridge(t, bridge)
		if got := countAuditEvents(t, handle); got != 1 {
			t.Errorf("audit_events = %d, want 1 after the stall cleared", got)
		}
	})
}

// TestTranslationBridgeQueueFullDropsWithVisibility is the round-1 M2
// evidence: when the bounded queue is full, the incoming event is dropped,
// counted, and reported through onError with its identity — never silently
// lost and never blocking the caller.
func TestTranslationBridgeQueueFullDropsWithVisibility(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		blocking := newBlockingKeySource()
		stalled, err := NewAppender(handle, handle.Backend, blocking, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := stalled.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		capture := &failureCapture{}
		bridge := NewTranslationBridge(stalled, capture.record, WithQueueCapacity(1))
		// Round-2 H: unblock is deferred AFTER Close is deferred, so it runs
		// FIRST (LIFO) — a failing assertion can never hang the deferred Close.
		defer bridge.Close()
		defer blocking.unblock()

		// Event 1 is taken by the consumer and stalls inside the key load.
		bridge.RecordAudit(ctx, translationEvent())
		select {
		case <-blocking.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("background appender never reached the key-material load")
		}
		// Event 2 fills the single queue slot; event 3 must drop.
		bridge.RecordAudit(ctx, translationEvent())
		dropped := translationEvent()
		dropped.Key = "dropped.key"
		bridge.RecordAudit(ctx, dropped)

		if got := bridge.Drops(); got != 1 {
			t.Errorf("Drops() = %d, want 1 (queue-full drop counted)", got)
		}
		failures := capture.snapshot()
		if len(failures) != 1 {
			t.Fatalf("onError captured %d failures, want 1 (the drop)", len(failures))
		}
		failure := failures[0]
		if failure.Kind != FailureKindQueueFull {
			t.Errorf("failure kind = %q, want %q", failure.Kind, FailureKindQueueFull)
		}
		if !errors.Is(failure.Err, ErrAuditQueueFull) {
			t.Errorf("failure err = %v, want ErrAuditQueueFull", failure.Err)
		}
		// Round-2 E: the failure carries the dropped event's full identity —
		// resource, actor, and idempotency key.
		if failure.Key != "dropped.key" || failure.ApplicationSlug != "acme" || failure.Action != string(translations.ActionKeyCreated) {
			t.Errorf("failure identity = %+v, want the dropped event's identity", failure)
		}
		if failure.ActorType != translations.AuditActorTypeUser || failure.ActorID != "user-1" || failure.IdempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
			t.Errorf("failure actor identity = %+v, want user/user-1 with the idempotency key", failure)
		}

		// Release the stall: the two accepted events land; the dropped one
		// never does.
		blocking.unblock()
		flushBridge(t, bridge)
		if got := countAuditEvents(t, handle); got != 2 {
			t.Errorf("audit_events = %d, want 2 (only accepted events appended)", got)
		}
		if got := bridge.Appended(); got != 2 {
			t.Errorf("Appended() = %d, want 2", got)
		}
	})
}

// TestTranslationBridgeIgnoresRequestCancellation proves the background append
// does not derive from the request context (ADR-0037 section 3): an event
// emitted on an already-canceled request context is still recorded, because
// the mutation already committed and audit durability must not depend on the
// request's lifetime.
func TestTranslationBridgeIgnoresRequestCancellation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		bridge, capture := newTestBridge(t, handle)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		bridge.RecordAudit(ctx, translationEvent())
		flushBridge(t, bridge)
		if got := capture.count(); got != 0 {
			t.Fatalf("onError captured %d failures: %v", got, capture.snapshot())
		}
		if got := countAuditEvents(t, handle); got != 1 {
			t.Errorf("audit_events = %d, want 1 (canceled request context must not lose the event)", got)
		}
	})
}

// TestTranslationBridgeFlushPreservesOrder proves the single consumer appends
// in enqueue order: five events flush to five contiguous sequences in order.
func TestTranslationBridgeFlushPreservesOrder(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)
		actions := []translations.AuditAction{
			translations.ActionKeyCreated,
			translations.ActionValueWritten,
			translations.ActionValueWritten,
			translations.ActionValueDeleted,
			translations.ActionKeyDeleted,
		}
		for index, action := range actions {
			event := translationEvent()
			event.Action = action
			if action == translations.ActionValueWritten || action == translations.ActionValueDeleted {
				event.Locale = "en"
			}
			event.ContentRevision = int64(index + 1)
			bridge.RecordAudit(ctx, event)
		}
		flushBridge(t, bridge)
		if got := capture.count(); got != 0 {
			t.Fatalf("onError captured %d failures: %v", got, capture.snapshot())
		}
		if got := countAuditEvents(t, handle); got != len(actions) {
			t.Fatalf("audit_events = %d, want %d", got, len(actions))
		}
		for index, action := range actions {
			stored, err := ReadEvent(ctx, handle, handle.Backend, int64(index+1))
			if err != nil {
				t.Fatalf("ReadEvent(%d): %v", index+1, err)
			}
			if stored.Action != string(action) {
				t.Errorf("event %d action = %q, want %q (enqueue order)", index+1, stored.Action, action)
			}
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	})
}

// TestTranslationBridgeCloseDrains proves Close flushes every accepted event
// before stopping the goroutine: no Flush call, yet all events land.
// TestTranslationBridgeCloseDrains proves Close drains every accepted event
// before stopping the goroutine — deterministically (round-2 H): the
// appender is stalled inside the first event's key-material load while Close
// runs, so a no-drain mutant returns immediately and fails the
// still-blocked assertion, while the real Close cannot return until the stall
// clears and the drain finishes.
func TestTranslationBridgeCloseDrains(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		blocking := newBlockingKeySource()
		stalled, err := NewAppender(handle, handle.Backend, blocking, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := stalled.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewTranslationBridge(stalled, nil)
		defer bridge.Close()
		defer blocking.unblock()

		// Three events: the consumer takes the first and stalls inside its
		// key-material load; the other two queue behind it.
		for i := 0; i < 3; i++ {
			bridge.RecordAudit(ctx, translationEvent())
		}
		select {
		case <-blocking.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("background appender never reached the key-material load")
		}

		// Close must BLOCK while the appender is stalled: it cannot finish
		// the in-flight append, let alone drain the two queued events.
		started := make(chan struct{})
		returned := make(chan struct{})
		go func() {
			close(started)
			bridge.Close()
			close(returned)
		}()
		<-started
		select {
		case <-returned:
			t.Fatal("Close returned while the appender was stalled with 2 events queued — the drain is missing")
		case <-time.After(50 * time.Millisecond):
			// Still blocked: correct. A no-drain mutant returns here.
		}

		// Clear the stall: the in-flight append lands, the drain processes the
		// two queued events, and Close returns.
		blocking.unblock()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("Close did not return after the stall cleared")
		}
		if got := countAuditEvents(t, handle); got != 3 {
			t.Errorf("audit_events = %d after Close, want 3 (Close drains the queue)", got)
		}

		// Emissions after Close are rejected with visibility, not silently
		// accepted into a dead queue.
		capture := &failureCapture{}
		closed := NewTranslationBridge(stalled, capture.record)
		closed.Close()
		closed.RecordAudit(ctx, translationEvent())
		if got := closed.Drops(); got != 1 {
			t.Errorf("Drops() after closed emission = %d, want 1", got)
		}
		failures := capture.snapshot()
		if len(failures) != 1 || failures[0].Kind != FailureKindClosed {
			t.Errorf("onError after closed emission = %v, want one closed-kind failure", failures)
		}
		if err := closed.Flush(ctx); !errors.Is(err, ErrBridgeClosed) {
			t.Errorf("Flush after Close error = %v, want ErrBridgeClosed", err)
		}
	})
}

// TestTranslationBridgeCloseCtxBoundsDrain is the round-2 A evidence: with
// the appender stalled, CloseCtx returns the context's error when the drain
// exceeds the bound — while shutdown still proceeds in the background — and a
// later CloseCtx returns nil once the drain completes. Close remains the
// unbounded variant.
func TestTranslationBridgeCloseCtxBoundsDrain(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		blocking := newBlockingKeySource()
		stalled, err := NewAppender(handle, handle.Backend, blocking, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := stalled.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewTranslationBridge(stalled, nil)
		// Round-2 H: Close is deferred FIRST so the later-declared unblock
		// runs before it (LIFO) — a failing assertion can never hang Close.
		defer bridge.Close()
		defer blocking.unblock()

		bridge.RecordAudit(ctx, translationEvent())
		select {
		case <-blocking.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("background appender never reached the key-material load")
		}

		// The drain cannot finish within 50ms while the appender is stalled.
		shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := bridge.CloseCtx(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("CloseCtx with a 50ms bound error = %v, want context.DeadlineExceeded", err)
		}
		// Shutdown was still initiated: emissions are now rejected.
		bridge.RecordAudit(ctx, translationEvent())
		if got := bridge.Drops(); got != 1 {
			t.Errorf("Drops() after CloseCtx-initiated shutdown = %d, want 1", got)
		}

		// Clear the stall: the drain completes in the background, and a fresh
		// CloseCtx returns nil once the goroutine has exited.
		blocking.unblock()
		boundCtx, cancelBound := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelBound()
		if err := bridge.CloseCtx(boundCtx); err != nil {
			t.Errorf("CloseCtx after the stall cleared = %v, want nil", err)
		}
		if got := countAuditEvents(t, handle); got != 1 {
			t.Errorf("audit_events = %d, want 1 (the drain completed in the background)", got)
		}
	})
}

// TestTranslationBridgeStampsOccurredAtAtEmission is the round-2 F evidence:
// occurred_at is stamped in RecordAudit with the bridge's clock — the
// mutation's commit instant — not at background append time with the
// appender's clock, so queue backlog never skews the recorded event time.
func TestTranslationBridgeStampsOccurredAtAtEmission(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		// The appender's clock (fixedClock: 2026-01-02) differs deliberately
		// from the bridge's emission clock: the stored occurred_at must be the
		// EMISSION time, proving the bridge — not the appender — stamped it.
		emissionTime := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		bridge := NewTranslationBridge(appender, nil, WithBridgeClock(func() time.Time { return emissionTime }))
		defer bridge.Close()

		bridge.RecordAudit(ctx, translationEvent())
		flushBridge(t, bridge)
		stored, err := ReadEvent(ctx, handle, handle.Backend, 1)
		if err != nil {
			t.Fatalf("ReadEvent: %v", err)
		}
		if !stored.OccurredAt.Equal(emissionTime) {
			t.Errorf("occurred_at = %v, want the emission time %v (not the appender clock %v)",
				stored.OccurredAt, emissionTime, fixedClock()())
		}
	})
}

// TestTranslationBridgeRejectsInvalidEvents reports mapping rejections
// synchronously through onError with the event identity (UX minor 2) and
// writes nothing — the fail-closed posture at the bridge level.
func TestTranslationBridgeRejectsInvalidEvents(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)

		event := translationEvent()
		event.Action = translations.AuditAction("translation.key.evil")
		bridge.RecordAudit(ctx, event)
		failures := capture.snapshot()
		if len(failures) != 1 {
			t.Fatalf("onError captured %d failures, want 1 (synchronous mapping rejection)", len(failures))
		}
		failure := failures[0]
		if failure.Kind != FailureKindMappingRejected {
			t.Errorf("failure kind = %q, want %q", failure.Kind, FailureKindMappingRejected)
		}
		if !strings.Contains(failure.Err.Error(), "unknown translation audit action") {
			t.Errorf("failure err = %v, want unknown-action rejection", failure.Err)
		}
		if failure.ApplicationSlug != "acme" || failure.Key != "home.title" {
			t.Errorf("failure identity = %+v, want the rejected event's identity", failure)
		}
		if got := bridge.Failures(); got != 1 {
			t.Errorf("Failures() = %d, want 1", got)
		}
		flushBridge(t, bridge)
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (rejection wrote nothing)", got)
		}
	})
}

// TestTranslationBridgeAppendFailureGoesToOnError proves the best-effort
// contract end to end: when the durable append itself fails (here: no active
// audit key registered), the failure is reported through onError with the
// event identity after Flush, nothing is written, and the caller was never
// blocked or failed — the already-committed mutation is unaffected (ADR-0037
// section 3).
func TestTranslationBridgeAppendFailureGoesToOnError(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		// No EnsureActiveKey: every append fails with ErrNoActiveKey.
		appender := newTestAppender(t, handle)
		capture := &failureCapture{}
		bridge := NewTranslationBridge(appender, capture.record)
		defer bridge.Close()

		bridge.RecordAudit(ctx, translationEvent())
		flushBridge(t, bridge)
		failures := capture.snapshot()
		if len(failures) != 1 {
			t.Fatalf("onError captured %d failures, want 1", len(failures))
		}
		failure := failures[0]
		if failure.Kind != FailureKindAppendFailed {
			t.Errorf("failure kind = %q, want %q", failure.Kind, FailureKindAppendFailed)
		}
		if !errors.Is(failure.Err, ErrNoActiveKey) {
			t.Errorf("failure err = %v, want errors.Is(_, ErrNoActiveKey)", failure.Err)
		}
		if failure.Action != string(translations.ActionKeyCreated) || failure.ApplicationSlug != "acme" {
			t.Errorf("failure identity = %+v, want the event's identity", failure)
		}
		if got := bridge.Failures(); got != 1 {
			t.Errorf("Failures() = %d, want 1", got)
		}
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (failed append wrote nothing)", got)
		}
	})
}

// TestTranslationBridgeRequiredFieldsSurfaceThroughOnError proves the
// appender's required-field validation reaches the bridge's error path from
// the background appender: an event whose actor ID is empty fails validation
// at append time, is reported with its identity, and writes nothing.
func TestTranslationBridgeRequiredFieldsSurfaceThroughOnError(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		bridge, capture := newTestBridge(t, handle)

		event := translationEvent()
		event.ActorID = ""
		bridge.RecordAudit(ctx, event)
		flushBridge(t, bridge)
		failures := capture.snapshot()
		if len(failures) != 1 {
			t.Fatalf("onError captured %d failures, want 1", len(failures))
		}
		if failures[0].Kind != FailureKindAppendFailed || !errors.Is(failures[0].Err, ErrInvalidEvent) {
			t.Errorf("failure = %+v, want append_failed wrapping ErrInvalidEvent", failures[0])
		}
		if got := countAuditEvents(t, handle); got != 0 {
			t.Errorf("audit_events = %d, want 0 (invalid event wrote nothing)", got)
		}
	})
}

// TestTranslationBridgeNilOnErrorFallsBackToSlog covers the last uncovered
// block (round-1 tests minor 1): with no onError handler, failures fall back
// to kind-specific slog messages (UX minor 3) — mapping rejections, append
// failures, and closed-bridge drops are distinguished, not hidden behind one
// misleading message.
func TestTranslationBridgeNilOnErrorFallsBackToSlog(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		var buf bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(previous)

		// No EnsureActiveKey: appends fail; nil onError exercises the slog
		// fallback for both mapping rejections and append failures.
		appender := newTestAppender(t, handle)
		bridge := NewTranslationBridge(appender, nil)

		invalid := translationEvent()
		invalid.Action = translations.AuditAction("translation.key.evil")
		bridge.RecordAudit(ctx, invalid)
		bridge.RecordAudit(ctx, translationEvent())
		flushBridge(t, bridge)
		bridge.Close()
		bridge.RecordAudit(ctx, translationEvent())

		out := buf.String()
		for _, want := range []string{
			"durable audit event rejected by mapping validation",
			"durable audit append failed",
			"durable audit event dropped: bridge closed",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("slog output missing %q:\n%s", want, out)
			}
		}
		// The identity attributes ride along so operators can identify the
		// unaudited mutation (UX minor 2).
		if !strings.Contains(out, "application=acme") {
			t.Errorf("slog output missing the event identity:\n%s", out)
		}
	})
}

// TestNewTranslationBridgeNilAppender pins the constructor convention: a nil
// appender is a programmer error that panics at the composition root (the
// same convention as the identity and access bridges).
func TestNewTranslationBridgeNilAppender(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("NewTranslationBridge(nil) did not panic, want a programmer-error panic")
		}
	}()
	_ = NewTranslationBridge(nil, nil)
}

// TestTranslationBridgeConcurrentEmitAndClose stresses the no-strand
// invariant: concurrent RecordAudit callers racing Close must account for
// every attempted emission exactly once — appended, dropped, or failed —
// with no event stranded in a dead queue and no goroutine leak. Run with
// -race to prove the mutex-guarded enqueue/close design.
func TestTranslationBridgeConcurrentEmitAndClose(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		capture := &failureCapture{}
		bridge := NewTranslationBridge(appender, capture.record, WithQueueCapacity(64))

		const emitters = 8
		const perEmitter = 50
		var wg sync.WaitGroup
		for e := 0; e < emitters; e++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < perEmitter; i++ {
					bridge.RecordAudit(ctx, translationEvent())
				}
			}()
		}
		// Close races the emitters.
		go func() {
			time.Sleep(time.Millisecond)
			bridge.Close()
		}()
		wg.Wait()
		bridge.Close()

		attempted := int64(emitters * perEmitter)
		accounted := bridge.Appended() + bridge.Drops() + bridge.Failures()
		if accounted != attempted {
			t.Errorf("accounted = %d (appended %d + drops %d + failures %d), want %d attempted — an event was stranded or double-counted",
				accounted, bridge.Appended(), bridge.Drops(), bridge.Failures(), attempted)
		}
		if got := countAuditEvents(t, handle); int64(got) != bridge.Appended() {
			t.Errorf("audit_events = %d, want Appended() = %d", got, bridge.Appended())
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	})
}
