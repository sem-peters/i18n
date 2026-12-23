package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sempeters/i18n/internal/translations"
)

// TranslationBridge adapts the durable Appender to the translations
// package's mutation audit port (translations.AuditRecorder), so every
// committed translation write records one hash-chained audit event through
// the P1-005 early durable AuditAppender (implementation plan P2-012;
// requirement OPS-004).
//
// The bridge lives in the audit package for the same reason IdentityBridge
// and AccessBridge do (internal/audit/identity.go, internal/audit/access.go):
// ADR-0002 permits internal/audit to depend on the service package's audit
// contract types, while the translations package depends only on its own port
// and never imports the audit implementation — the dependency is
// one-directional and acyclic.
//
// # Emission semantics (P2-012 round-1 M1: off the request path)
//
// The translations port is the fire-and-forget shape (RecordAudit carries no
// error return) and the service calls it only AFTER the idempotency DoTx
// transaction has committed (internal/translations service.go runMutation):
// replays never re-emit, known-failure outcomes carry no event, and a rolled
// back mutation never reaches the recorder at all.
//
// Round-1 review measured the synchronous design at +60-64% latency on every
// translation write (the durable append — own transaction, active-key lock,
// key-material load, chain-head read, canonicalize+HMAC, insert, commit — ran
// inline before the response, bounded only by recordAuditTimeout). Translation
// writes are the hot path, so the bridge now emits through a BOUNDED
// in-process queue drained by a single background appender goroutine
// (ADR-0037 section 3, disposition M1 option (a)):
//
//   - RecordAudit maps and validates the event synchronously (pure CPU, no
//     I/O), then enqueues WITHOUT blocking and returns. A stalled database
//     can never hold a request path.
//   - The single consumer appends in FIFO order, so the hash chain preserves
//     enqueue order; each append runs on its own background context bounded
//     by recordAuditTimeout — deliberately NOT derived from the request
//     context, because the mutation has already committed and audit
//     durability must not depend on the request's lifetime.
//   - When the bounded queue is full the incoming event is DROPPED and
//     reported (FailureKindQueueFull) with its identity, and the drop counter
//     increments: backpressure is visible, never silent (round-1 M2).
//   - Flush blocks until every accepted event has been processed (appended or
//     reported failed); Close rejects new events, drains the queue, and stops
//     the goroutine. Composition roots must Close on shutdown; tests Flush
//     before asserting durable rows.
//
// # Residual risk (documented, accepted — ADR-0037 section 3)
//
// A process crash between the mutation commit and the background append
// permanently loses the queued event (the queue is in-memory). The synchronous
// design had a smaller window (commit → inline append within the request);
// the asynchronous design widens it to commit → queue drain. Graceful shutdown
// (Close) drains the queue; crash loss is accepted for the hot path and is
// partially mitigated by drop/failure visibility. Stronger guarantees belong
// to P7-003's tamper-evident storage completion.
//
// # Throughput cap (round-1 M2, disposition option (c))
//
// Every append serializes on the single active audit_keys row (ADR-0014's
// single hash chain is inherently sequential: sequence contiguity and HMAC
// linking require one writer at a time). The measured instance-wide cap
// (~2-3k appends/s on the review machine) is accepted and documented: it
// exceeds any realistic single-node translation-write rate for the product's
// target deployment, per-scope chains are a P7-003 schema redesign, and
// optimistic head caching cannot remove the chain's inherent serialization.
// With the asynchronous queue, lock-contention waits no longer block request
// paths at all — they only delay the background appender, and sustained
// contention surfaces as visible queue drops (Drops) and append failures
// (Failures) instead of invisible request-path losses.
//
// # Event shape
//
// The durable event is application-scoped (scope_type "application",
// scope_id the application slug) with the caller as actor. The remaining
// resource identity — environment, namespace, key, and locale — rides in the
// bounded change_counts map alongside the operation's change counts, exactly
// like the access bridge records its target identifiers (ADR-0018 section 6:
// non-secret values only). Translation VALUE bytes are never placed in an
// audit event: the contract event carries identifiers and counts only, and
// the bridge maps nothing else (OPS-004: no old/new value history). The
// environment content revision the mutation advanced to binds the event to
// the DOM-011 revision vector through the content_revision column.
type TranslationBridge struct {
	appender *Appender
	onError  func(AuditFailure)
	// now stamps occurred_at at EMISSION time (round-2 F): the mutation's
	// commit instant, not the background append instant, so queue backlog
	// never skews the recorded event time. Defaults to real UTC time;
	// WithBridgeClock overrides it (tests, manual-clock fixtures).
	now func() time.Time

	// queue carries accepted events (and Flush barriers) to the background
	// appender. Bounded: a full queue drops the incoming event with visibility
	// rather than blocking the request path.
	queue chan queueItem

	// mu guards closed and makes the closed-check + enqueue atomic with
	// respect to Close, so no event can be stranded after the consumer's
	// final drain (every successful send completes before done closes).
	mu     sync.Mutex
	closed bool
	done   chan struct{}
	// stopped is closed by the background goroutine when it exits (after the
	// final drain); CloseCtx waits on it.
	stopped chan struct{}

	// Visibility counters (round-1 M2: drops and failures must be observable,
	// not silent). A future OPS-003 metrics adapter scrapes these.
	drops    atomic.Int64
	failures atomic.Int64
	appended atomic.Int64
}

// queueItem is one unit of work for the background appender: either an event
// to append or a Flush barrier (flush non-nil).
type queueItem struct {
	durable Event
	source  translations.AuditEvent
	flush   chan struct{}
}

// Failure kinds reported through AuditFailure.Kind.
const (
	// FailureKindMappingRejected is a contract event that failed the bridge's
	// closed-set/required-field mapping validation (a wiring bug).
	FailureKindMappingRejected = "mapping_rejected"
	// FailureKindAppendFailed is a durable append that failed in the
	// background appender (storage error, lock timeout, key material
	// unavailable).
	FailureKindAppendFailed = "append_failed"
	// FailureKindQueueFull is an event dropped because the bounded queue was
	// full (backpressure under a stalled or slow appender).
	FailureKindQueueFull = "queue_full"
	// FailureKindClosed is an event rejected because the bridge was closed.
	FailureKindClosed = "closed"
)

// Sentinel errors for bridge-level rejections.
var (
	// ErrBridgeClosed reports an emission or Flush on a closed bridge.
	ErrBridgeClosed = errors.New("audit: translation bridge closed")
	// ErrAuditQueueFull reports an event dropped because the bounded queue was
	// full.
	ErrAuditQueueFull = errors.New("audit: translation audit queue full; event dropped")
)

// AuditFailure is one emission failure paired with the bounded, non-secret
// identity of the event that could not be recorded, so operators can identify
// which mutation went unaudited (P2-012 round-1 UX minor 2; round-2 E adds
// the actor identity and idempotency key). All identity fields are identifiers
// and slugs — never value content.
//
// Invocation contexts (round-2 D/G): onError runs SYNCHRONOUSLY on the
// request path for mapping rejections, queue-full drops, and closed-bridge
// rejections, and on the background appender goroutine for append failures.
// Handlers must therefore be concurrency-safe, must not block, and must not
// call Flush or Close (from the background goroutine those self-deadlock —
// see NewTranslationBridge). Under sustained overload a logging handler
// floods; production should wire a counting/rate-limited handler (the
// counters on the bridge are the aggregation point) until the OPS-003
// metrics adapter exists, rather than relying on the nil-handler slog
// fallback.
type AuditFailure struct {
	// Kind is one of the FailureKind* constants.
	Kind string
	// Err is the underlying failure.
	Err error
	// Action and the identity slugs identify the affected event.
	Action          string
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	Locale          string
	// ActorType and ActorID identify whose mutation went unaudited
	// (round-2 E).
	ActorType string
	ActorID   string
	// IdempotencyKey is the API-008 ULID the triggering mutation carried
	// (round-2 E).
	IdempotencyKey string
}

// defaultQueueCapacity bounds the in-process emission queue. Events are small
// (identifiers and counts only), so 1024 queued events cost well under a
// megabyte; the bound exists to make backpressure visible and bounded rather
// than unbounded memory growth.
const defaultQueueCapacity = 1024

// translationActionLevel classifies one translation audit action's identity
// shape for the bridge's closed-set mapping validation.
type translationActionLevel int

const (
	// translationActionKeyLevel actions carry application, environment,
	// namespace, and key identity; they must not carry a locale.
	translationActionKeyLevel translationActionLevel = iota
	// translationActionValueLevel actions additionally carry a locale.
	translationActionValueLevel
	// translationActionAggregateLevel actions (P3-005 bulk upsert) carry only
	// application and environment identity — one batch spans many namespaces,
	// keys, and locales, so namespace/key/locale are empty by design and the
	// bounded aggregate change counts are the truthful identity (ADR-0042 §2).
	translationActionAggregateLevel
)

// validTranslationActions is the closed set of translation audit actions the
// translations package can emit, keyed by action; the value classifies the
// action's identity shape. The bridge rejects any other action rather than
// stringifying it unvalidated, so a wiring bug fails closed instead of
// writing an unrecognized action into the durable chain (the same posture as
// validAccessActions and the P2-013 ApplicationBridge's
// validApplicationActions). Round-2 C: the set lives here as a map so the
// sibling bridges' and ADR-0037's references to it resolve.
var validTranslationActions = map[translations.AuditAction]translationActionLevel{
	translations.ActionKeyCreated:   translationActionKeyLevel,
	translations.ActionKeyDeleted:   translationActionKeyLevel,
	translations.ActionValueWritten: translationActionValueLevel,
	translations.ActionValueDeleted: translationActionValueLevel,
	translations.ActionBulkUpserted: translationActionAggregateLevel,
}

// TranslationBridgeOption customizes a TranslationBridge.
type TranslationBridgeOption func(*TranslationBridge)

// WithQueueCapacity overrides the bounded emission queue capacity (tests and
// composition roots with measured backpressure needs). Non-positive values
// keep the default.
func WithQueueCapacity(capacity int) TranslationBridgeOption {
	return func(b *TranslationBridge) {
		if capacity > 0 {
			b.queue = make(chan queueItem, capacity)
		}
	}
}

// WithBridgeClock overrides the clock used to stamp occurred_at at emission
// time (round-2 F). Tests and manual-clock conformance fixtures inject their
// clock here so recorded event times stay deterministic; the appender's own
// clock is NOT used for bridge-emitted events because the bridge stamps
// before enqueueing.
func WithBridgeClock(now func() time.Time) TranslationBridgeOption {
	return func(b *TranslationBridge) {
		if now != nil {
			b.now = now
		}
	}
}

// NewTranslationBridge builds the bridge over appender and starts its
// background appender goroutine. onError receives every mapping rejection,
// append failure, and drop as an AuditFailure carrying the event identity; nil
// falls back to kind-specific slog.Error messages. A nil appender is a
// programmer error that panics at the composition root — the same convention
// as NewIdentityBridge and NewAccessBridge.
//
// onError contract (round-2 G): the callback is invoked CONCURRENTLY from many
// request goroutines (mapping rejections, queue-full drops, closed-bridge
// rejections — synchronously on the request path) and from the single
// background appender goroutine (append failures). Handlers must be
// concurrency-safe and must not block. An onError that calls Flush or Close
// self-deadlocks when invoked from the background goroutine (Flush waits for
// a barrier only that same goroutine can process; Close waits for that
// goroutine to exit); calling RecordAudit from onError is safe (non-blocking
// enqueue) but rekicks emission and should be avoided. Round-2 D: under
// sustained overload a logging onError floods the log synchronously on the
// request path — production must wire a counting or rate-limited handler (the
// bridge counters are the aggregation point) until the OPS-003 metrics
// adapter exists, rather than relying on the nil-handler slog fallback.
//
// The caller must close the bridge on shutdown: CloseCtx with the
// orchestrator's grace period (Close is the unbounded variant; see CloseCtx
// for the worst-case drain bound).
func NewTranslationBridge(appender *Appender, onError func(AuditFailure), options ...TranslationBridgeOption) *TranslationBridge {
	if appender == nil {
		panic("audit: NewTranslationBridge requires an appender")
	}
	b := &TranslationBridge{
		appender: appender,
		onError:  onError,
		now:      func() time.Time { return time.Now().UTC() },
		queue:    make(chan queueItem, defaultQueueCapacity),
		done:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	for _, option := range options {
		option(b)
	}
	go b.run()
	return b
}

// Drops returns the number of events dropped (queue full or bridge closed).
// Round-1 M2 visibility: a nonzero and growing counter means audit events are
// being lost and must alert.
func (b *TranslationBridge) Drops() int64 { return b.drops.Load() }

// Failures returns the number of mapping rejections and failed appends.
func (b *TranslationBridge) Failures() int64 { return b.failures.Load() }

// Appended returns the number of events durably appended.
func (b *TranslationBridge) Appended() int64 { return b.appended.Load() }

// Pending returns the number of queued items awaiting the background
// appender (a point-in-time approximation suitable for alerting on queue
// depth). Round-2 K: the count includes in-flight Flush barrier items, so it
// can read one higher than the number of pending events during a Flush; it is
// an approximation for alerting, not an exact event count.
func (b *TranslationBridge) Pending() int { return len(b.queue) }

// eventFromTranslation maps one contract-level translation audit event onto
// the durable audit event. It fails closed on an unrecognized actor type or
// action (never stringified into the chain), on missing per-action identity
// components, and on a non-positive content revision (round-1 quality minors
// 2-3: every emitting action advances or reads back a revision ≥ 1, so a zero
// or negative revision is a wiring bug, not data).
//
// The actor type constants are the translations contract's own
// (translations.AuditActorTypeUser/AuditActorTypeAPIKey), mapped explicitly
// onto the durable ActorType* constants — the same posture as
// AccessBridge (round-1 quality minor 1). The content revision is always
// applicable for the translation.* family, so it is mapped unconditionally
// after the positivity guard; the structure revision is not applicable
// (translation writes advance content revisions only) and stays nil.
func eventFromTranslation(event translations.AuditEvent) (Event, error) {
	var actorType string
	switch event.ActorType {
	case translations.AuditActorTypeUser:
		actorType = ActorTypeUser
	case translations.AuditActorTypeAPIKey:
		actorType = ActorTypeAPIKey
	default:
		return Event{}, fmt.Errorf("audit: unknown translation audit actor type %q", event.ActorType)
	}
	var level translationActionLevel
	var actionKnown bool
	level, actionKnown = validTranslationActions[event.Action]
	if !actionKnown {
		return Event{}, fmt.Errorf("audit: unknown translation audit action %q", event.Action)
	}
	// Identity requirements are per-action and consistent (round-1 quality
	// minor 3): key-level actions carry application, environment, namespace,
	// and key; value-level actions additionally carry a locale; aggregate-
	// level actions (P3-005 bulk upsert) carry only application and
	// environment — one batch spans many namespaces, keys, and locales, so
	// namespace/key/locale are empty by design (ADR-0042 §2) and the bounded
	// aggregate change counts are the truthful identity. An empty required
	// component is a wiring bug and fails closed rather than being silently
	// omitted from the recorded identity.
	required := []struct {
		name  string
		value string
	}{
		{"application slug", event.ApplicationSlug},
		{"environment slug", event.EnvironmentSlug},
	}
	if level != translationActionAggregateLevel {
		required = append(required,
			struct {
				name  string
				value string
			}{"namespace slug", event.NamespaceSlug},
			struct {
				name  string
				value string
			}{"key", event.Key},
		)
	}
	for _, field := range required {
		if field.value == "" {
			return Event{}, fmt.Errorf("audit: translation audit event %q lacks required %s", event.Action, field.name)
		}
	}
	if level == translationActionValueLevel && event.Locale == "" {
		return Event{}, fmt.Errorf("audit: translation audit event %q lacks a locale", event.Action)
	}
	if level != translationActionValueLevel && event.Locale != "" {
		return Event{}, fmt.Errorf("audit: non-value-level translation audit event %q carries a locale %q", event.Action, event.Locale)
	}
	if level == translationActionAggregateLevel && (event.NamespaceSlug != "" || event.Key != "") {
		return Event{}, fmt.Errorf("audit: aggregate-level translation audit event %q carries namespace %q or key %q (bulk events span many scopes; identity is the bounded change counts)", event.Action, event.NamespaceSlug, event.Key)
	}
	if event.ContentRevision <= 0 {
		return Event{}, fmt.Errorf("audit: translation audit event %q carries non-positive content revision %d (wiring bug)", event.Action, event.ContentRevision)
	}
	// Resource identity and change counts share the bounded change_counts
	// map. Identity entries are written AFTER the operation's counts so a
	// count entry can never spoof a resource identifier, and every value is
	// a non-secret identifier or bounded count — never value content. The
	// appender's field caps bound the map (64 entries, 256 bytes per value);
	// the domain grammar keeps every identity component inside those caps
	// (slugs ≤ 32 bytes, locales ≤ 95, keys ≤ 255). Aggregate-level events
	// (P3-005 bulk upsert) carry only the environment identity — namespace,
	// key, and locale are empty by design and omitted from the map rather
	// than written as empty strings.
	changeCounts := make(map[string]string, len(event.AuditChangeCounts)+4)
	for key, value := range event.AuditChangeCounts {
		changeCounts[key] = value
	}
	changeCounts["environment"] = event.EnvironmentSlug
	if level != translationActionAggregateLevel {
		changeCounts["namespace"] = event.NamespaceSlug
		changeCounts["key"] = event.Key
		if event.Locale != "" {
			changeCounts["locale"] = event.Locale
		}
	}
	contentRevision := event.ContentRevision
	return Event{
		ActorType:       actorType,
		ActorID:         event.ActorID,
		ScopeType:       ScopeTypeApplication,
		ScopeID:         event.ApplicationSlug,
		Action:          string(event.Action),
		IdempotencyKey:  event.IdempotencyKey,
		ContentRevision: &contentRevision,
		ChangeCounts:    changeCounts,
	}, nil
}

// RecordAudit implements translations.AuditRecorder: map and validate the
// contract event synchronously (pure CPU, no I/O), then enqueue it for the
// background appender WITHOUT blocking, and return. A stalled database can
// never hold the request path (round-1 M1). Mapping rejections are reported
// synchronously; a full queue or a closed bridge drops the event with
// visibility (counter + onError report carrying the event identity).
//
// The call ctx is accepted to satisfy the port but deliberately unused: the
// mutation has already committed, and audit durability must not depend on the
// request's lifetime — the background append runs on its own bounded context
// (ADR-0037 section 3).
func (b *TranslationBridge) RecordAudit(_ context.Context, event translations.AuditEvent) {
	// Accounting order (round-2 L, documented nit): mapping runs BEFORE the
	// closed check, so an invalid event emitted after Close is accounted as
	// mapping_rejected rather than closed. Every emission is still accounted
	// exactly once (failures + drops + appended == attempted); the order was
	// reviewed and is kept — mapping first reports wiring bugs with full
	// identity even on a closed bridge.
	durable, err := eventFromTranslation(event)
	if err != nil {
		b.failures.Add(1)
		b.report(failureFor(FailureKindMappingRejected, event, err))
		return
	}
	// Round-2 F: stamp occurred_at at EMISSION time (the mutation's commit
	// instant), not at background append time, so queue backlog never skews
	// the recorded event time. The appender's zero-check never fires for
	// bridge-emitted events; direct Appender callers keep append-time
	// stamping.
	durable.OccurredAt = b.now()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.drops.Add(1)
		b.report(failureFor(FailureKindClosed, event, ErrBridgeClosed))
		return
	}
	select {
	case b.queue <- queueItem{durable: durable, source: event}:
		b.mu.Unlock()
	default:
		b.mu.Unlock()
		b.drops.Add(1)
		b.report(failureFor(FailureKindQueueFull, event, ErrAuditQueueFull))
	}
}

// Flush blocks until every event accepted before the call has been processed
// by the background appender (appended or reported failed). It is the
// deterministic synchronization point for tests and graceful shutdown: assert
// durable rows only after Flush returns. A full queue retries the barrier
// enqueue until ctx bounds the wait; a closed bridge returns ErrBridgeClosed.
func (b *TranslationBridge) Flush(ctx context.Context) error {
	reply := make(chan struct{})
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return ErrBridgeClosed
		}
		select {
		case b.queue <- queueItem{flush: reply}:
			b.mu.Unlock()
			select {
			case <-reply:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			b.mu.Unlock()
		}
		// The queue is full: wait briefly for the consumer to make room.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// Close rejects new emissions, drains every accepted event through the
// background appender, and stops the goroutine. It is idempotent and blocks
// until the drain completes; composition roots must call it on shutdown so
// graceful stops lose no queued event.
//
// Close is the UNBOUNDED variant: it is CloseCtx with a background context.
// Round-2 A: the drain has no aggregate bound of its own — worst case is
// queue capacity × recordAuditTimeout (1024 × 5s ≈ 85 minutes under a fully
// stalled database), which exceeds typical orchestrator grace periods.
// Production shutdown MUST use CloseCtx with the orchestrator's grace period
// instead; Close remains for tests and fire-and-forget cleanup.
func (b *TranslationBridge) Close() {
	_ = b.CloseCtx(context.Background())
}

// CloseCtx is Close with a bounded wait (round-2 A). It ALWAYS initiates
// shutdown — marking the bridge closed and signaling the background goroutine
// to drain — and then waits for the drain to complete or for ctx to expire,
// whichever comes first. A nil error means every accepted event was processed
// (appended or reported failed) before the bridge stopped; a ctx error means
// the drain did not finish within the bound — the shutdown still proceeds in
// the background and the unprocessed remainder is lost with the process,
// counted neither as appended nor dropped (operators detect it via the
// Pending counter and the missing sequences at the next boot's chain
// verification). The worst-case drain time is queue capacity ×
// recordAuditTimeout (default 1024 × 5s ≈ 85 minutes under a fully stalled
// database), so callers must pass a bound matched to their grace period.
// CloseCtx is idempotent and safe to call concurrently.
func (b *TranslationBridge) CloseCtx(ctx context.Context) error {
	b.mu.Lock()
	alreadyClosed := b.closed
	if !alreadyClosed {
		b.closed = true
	}
	b.mu.Unlock()
	if !alreadyClosed {
		close(b.done)
	}
	select {
	case <-b.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run is the background appender goroutine: a single consumer preserves FIFO
// order, so the hash chain records events in enqueue order. On done it drains
// every remaining queued item before exiting — the mutex-guarded enqueue in
// RecordAudit guarantees no send can complete after done closes, so the drain
// cannot strand an event. stopped closes when the goroutine exits; CloseCtx
// waits on it.
func (b *TranslationBridge) run() {
	defer close(b.stopped)
	for {
		select {
		case item := <-b.queue:
			b.process(item)
		case <-b.done:
			for {
				select {
				case item := <-b.queue:
					b.process(item)
				default:
					return
				}
			}
		}
	}
}

// process handles one queue item: a Flush barrier closes its reply channel
// (every prior item has been processed — single consumer, FIFO), and an event
// is appended on its own background context bounded by recordAuditTimeout.
// Append failures are reported with the event identity and counted; they never
// panic the goroutine and never affect the already-committed mutation.
func (b *TranslationBridge) process(item queueItem) {
	if item.flush != nil {
		close(item.flush)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordAuditTimeout)
	defer cancel()
	if _, err := b.appender.Append(ctx, item.durable); err != nil {
		b.failures.Add(1)
		b.report(failureFor(FailureKindAppendFailed, item.source, err))
		return
	}
	b.appended.Add(1)
}

// failureFor builds the reported failure with the event's bounded identity
// (round-2 E: including the actor identity and idempotency key, so operators
// can tell whose mutation went unaudited).
func failureFor(kind string, source translations.AuditEvent, err error) AuditFailure {
	return AuditFailure{
		Kind:            kind,
		Err:             err,
		Action:          string(source.Action),
		ApplicationSlug: source.ApplicationSlug,
		EnvironmentSlug: source.EnvironmentSlug,
		NamespaceSlug:   source.NamespaceSlug,
		Key:             source.Key,
		Locale:          source.Locale,
		ActorType:       source.ActorType,
		ActorID:         source.ActorID,
		IdempotencyKey:  source.IdempotencyKey,
	}
}

// report surfaces one emission failure through onError, falling back to
// kind-specific slog.Error messages when no handler is wired (round-1 UX
// minor 3: mapping rejections, append failures, and drops are distinguished,
// not hidden behind one misleading message). The failure is never swallowed
// and never returned — the AuditRecorder contract has no error return and the
// triggering mutation has already committed.
func (b *TranslationBridge) report(failure AuditFailure) {
	if b.onError != nil {
		b.onError(failure)
		return
	}
	attrs := []any{
		"action", failure.Action,
		"application", failure.ApplicationSlug,
		"environment", failure.EnvironmentSlug,
		"namespace", failure.NamespaceSlug,
		"key", failure.Key,
		"locale", failure.Locale,
		"actorType", failure.ActorType,
		"actorId", failure.ActorID,
		"idempotencyKey", failure.IdempotencyKey,
		"error", failure.Err,
	}
	switch failure.Kind {
	case FailureKindMappingRejected:
		slog.Error("durable audit event rejected by mapping validation", attrs...)
	case FailureKindQueueFull:
		slog.Error("durable audit event dropped: bounded queue full", attrs...)
	case FailureKindClosed:
		slog.Error("durable audit event dropped: bridge closed", attrs...)
	default:
		slog.Error("durable audit append failed", attrs...)
	}
}
