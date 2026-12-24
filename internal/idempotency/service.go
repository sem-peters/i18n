package idempotency

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// closedSummaryFields is the closed non-secret result-summary field set of
// idempotent-replay-v1.schema.json. Summaries outside this set are rejected:
// the schema intentionally has no secret, token, credential, request-payload,
// response-payload, or translation-value property.
var closedSummaryFields = map[string]struct{}{
	"resourceType":       {},
	"resourceId":         {},
	"state":              {},
	"changeCounts":       {},
	"revisionVector":     {},
	"secretRedacted":     {},
	"receiptRedacted":    {},
	"receiptExpiresAt":   {},
	"desiredPayloadHash": {},
	"changeSetHash":      {},
	// P4-007 round-2 (coordinator ruling D-44): recorded completeness
	// rejections carry their {field, reason, message} details in the bounded
	// summary so idempotent replays also identify the offense. Populated only
	// for the DFF-007 completeness family (the caller's own payload positions).
	"details": {},
}

// Service coordinates idempotent execution: durable leader election through
// the scoped record primary key, in-memory single-flight waiters, bounded
// durable-record waiting for callers on other service instances, and bounded
// non-secret replay. The zero value is not usable; construct one with
// NewService.
//
// The durable record is authoritative; the in-memory in-flight map is only a
// waiter optimization (ADR-0011 section 3). A same-key/same-hash caller that
// observes a durable running record with NO local in-flight owner — the
// owner is executing on another service instance, or crashed — WAITS on the
// durable record with a bounded poll and backoff and then replays the
// completed outcome (coordinator ruling R-B, recorded in ADR-0053). A wait
// that exceeds the configured single-flight bound returns 503
// idempotency_wait_timeout (Retry-After: 1); its retry joins or replays the
// same record. 503 idempotency_recovery_required is reserved for records
// durably in the recovery_required state — a crashed owner or uncertain
// lease recorded per the ADR-0019 recovery rules — and for a leader's own
// uncertain outcome; recovery never automatically returns a record to
// running.
type Service struct {
	store  *Store
	db     DB
	policy Policy
	now    func() time.Time
	sleep  func(ctx context.Context, delay time.Duration) error

	mu       sync.Mutex
	inflight map[string]*inflightCall
	waiters  int
}

// inflightCall is one locally executing leader call. Waiters block on done;
// the leader closes it only after the outcome is durable.
type inflightCall struct {
	done chan struct{}
}

// Durable-record wait poll schedule (coordinator ruling R-B, recorded in
// ADR-0053): a caller waiting on a running record owned by another service
// instance polls the durable record with exponential backoff, starting at
// durablePollBaseInterval and capped at durablePollMaxInterval, until the
// record leaves the running state or the configured single-flight wait
// bound elapses (503 idempotency_wait_timeout). The sleep timer is the
// injected service sleep, so tests drive the poll deterministically with a
// manual clock.
const (
	durablePollBaseInterval = 10 * time.Millisecond
	durablePollMaxInterval  = 500 * time.Millisecond
)

// ServiceOption customizes a Service.
type ServiceOption func(*Service)

// WithServiceClock overrides the wall-clock time source used for expiry and
// timestamps (tests).
func WithServiceClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithServiceSleep overrides the single-flight wait timer (tests). Production
// uses a monotonic real timer; expiry decisions always use the wall clock
// above, never this timer.
func WithServiceSleep(sleep func(ctx context.Context, delay time.Duration) error) ServiceOption {
	return func(s *Service) {
		if sleep != nil {
			s.sleep = sleep
		}
	}
}

// NewService builds the coordination service over db for backend. A zero
// policy selects DefaultPolicy; an invalid explicit policy is rejected here,
// before any listener opens. The validated policy is passed to the store so
// cleanup decides deletability on the same current-policy basis as the
// request path. The backend parameter is used to build the store; the
// service itself keeps no backend field.
func NewService(db DB, backend contract.Backend, policy Policy, options ...ServiceOption) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("idempotency: service requires a database handle")
	}
	if policy == (Policy{}) {
		policy = DefaultPolicy()
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	s := &Service{
		db:       db,
		policy:   policy,
		now:      realClock,
		sleep:    realSleep,
		inflight: make(map[string]*inflightCall),
	}
	for _, option := range options {
		option(s)
	}
	s.store = NewStore(db, backend, s.policy)
	return s, nil
}

// Policy returns the service's validated retention and wait configuration.
func (s *Service) Policy() Policy { return s.policy }

// Store returns the durable record store.
func (s *Service) Store() *Store { return s.store }

// WaiterCount reports the number of currently blocked single-flight waiters.
// It is instrumentation for conformance tests; production callers do not need
// it.
func (s *Service) WaiterCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiters
}

// inFlightKey renders the process-local coordination key for one scoped ULID.
func inFlightKey(scope Scope, keyText string) string {
	return scope.Subject + "\x00" + scope.Operation + "\x00" + scope.ApplicationScope + "\x00" + keyText
}

// Do executes one idempotent mutation whose domain outcome is already durable
// (or needs no domain transaction). See the package documentation and ADR-0011
// section 3 for the normative processing order implemented here.
func (s *Service) Do(ctx context.Context, request Request, handler Handler) (Result, error) {
	if handler == nil {
		return Result{}, fmt.Errorf("idempotency: nil handler")
	}
	return s.execute(ctx, request, func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
		return handler(txCtx)
	}, false, DoTxOptions{})
}

// DoTxOptions controls the domain transaction begun for one DoTx call.
// Isolation is PER-CALL (ADR-0053 §Decision, C1b per-call DoTx isolation):
// the zero value restores the pre-C1 behavior — the backend default, read
// committed on PostgreSQL, where every statement sees the latest committed
// state. Repeatable read is an opt-in for flows that genuinely need one
// pinned snapshot across statements; it is NOT the default because under
// concurrent writers PostgreSQL aborts repeatable-read transactions with
// SQLSTATE 40001 (serialization failure), which surfaces as 503
// idempotency_recovery_required and breaks concurrent-writer flows.
type DoTxOptions struct {
	// Isolation is the sql.IsolationLevel of the domain transaction.
	// sql.LevelDefault (the zero value) means the backend default.
	Isolation sql.IsolationLevel
	// Hooks are optional transaction-boundary hooks passed through to
	// contract.WithTx — the repo's established failure-injection seam,
	// used to prove the pre-commit vs post-commit cancellation windows
	// (coordinator ruling O-1, recorded in ADR-0055 §24). Nil in production.
	Hooks contract.TxHooks
}

// DoTx executes one idempotent mutation inside a domain transaction; the
// completed record commits in the SAME transaction, so a successful database
// mutation and its completed outcome are atomic (ADR-0011 section 4). The
// domain transaction runs at the backend default isolation (read committed on
// PostgreSQL) — see DoTxWithOptions for the per-call opt-in.
func (s *Service) DoTx(ctx context.Context, request Request, handler TxHandler) (Result, error) {
	return s.DoTxWithOptions(ctx, request, handler, DoTxOptions{})
}

// DoTxWithOptions is DoTx with per-call transaction options (ADR-0053
// §Decision, C1b per-call DoTx isolation). The zero DoTxOptions is identical to
// DoTx. Flows that genuinely need one pinned snapshot across statements opt
// in with DoTxOptions{Isolation: sql.LevelRepeatableRead}; flows that must
// see the latest committed state inside the transaction (for example the
// P4-003 preview flow's phase-C revision revalidation) use the default.
func (s *Service) DoTxWithOptions(ctx context.Context, request Request, handler TxHandler, options DoTxOptions) (Result, error) {
	if handler == nil {
		return Result{}, fmt.Errorf("idempotency: nil handler")
	}
	return s.execute(ctx, request, handler, true, options)
}

// execute implements the shared ADR-0011 section 3 processing order for Do
// and DoTx. when transactional is false the handler runs without a domain
// transaction and the completed outcome persists in an idempotency-only
// transaction afterwards. options apply only to the transactional path.
func (s *Service) execute(ctx context.Context, request Request, handler TxHandler, transactional bool, options DoTxOptions) (Result, error) {
	if err := request.Scope.Validate(); err != nil {
		return Result{}, err
	}
	key, err := ParseULID(request.KeyText)
	if err != nil {
		return Result{}, InvalidKeyError(err)
	}
	if !sha256Pattern.MatchString(request.PayloadHash) {
		return Result{}, newError(400, "invalid_idempotency_payload", 0,
			fmt.Errorf("%w: payload hash %q", ErrInvalidRequest, request.PayloadHash))
	}

	for {
		now := s.now()
		if err := validateFutureSkew(key, now); err != nil {
			return Result{}, err
		}
		// ADR-0011 step 3: expiry derives from the ULID timestamp and is
		// checked BEFORE record lookup, so it applies even when cleanup
		// already removed the record and takes precedence over mismatch and
		// every domain stale check.
		expiry := s.policy.ExpiryAt(key)
		if !now.Before(expiry) {
			return Result{}, errExpired(key, expiry)
		}

		record, err := s.store.Get(ctx, request.Scope, request.KeyText)
		if err != nil {
			return Result{}, err
		}
		if record != nil {
			result, done, err := s.followExisting(ctx, request, key, record, now)
			if done {
				return result, err
			}
			// done == false: the record is running with a local in-flight
			// owner and the waiter was released; re-read and re-evaluate.
			continue
		}

		// No durable record: elect one local leader through the in-flight
		// map, then through the durable primary-key insert.
		call, leader := s.registerInflight(request)
		if !leader {
			if err := s.waitForCall(ctx, call); err != nil {
				return Result{}, err
			}
			continue
		}
		won, err := s.store.InsertRunning(ctx, &Record{
			Scope:       request.Scope,
			KeyText:     request.KeyText,
			PayloadHash: request.PayloadHash,
			State:       StateRunning,
			CreatedAt:   now,
			ExpiresAt:   expiry,
		})
		if err != nil {
			s.finishInflight(request, call)
			return Result{}, err
		}
		if !won {
			// A concurrent insert won the durable election; re-read and
			// follow the matching/mismatch rules (ADR-0011 step 4).
			s.finishInflight(request, call)
			continue
		}
		return s.runLeader(ctx, request, call, handler, transactional, expiry, options)
	}
}

// followExisting applies the ADR-0011 step 4 rules to a durable record. It
// returns done=false only when the caller should re-read after a single-flight
// wait was released.
func (s *Service) followExisting(ctx context.Context, request Request, key ULID, record *Record, now time.Time) (result Result, done bool, err error) {
	if record.PayloadHash != request.PayloadHash {
		return Result{}, true, errPayloadMismatch()
	}
	switch record.State {
	case StateCompleted:
		return s.replayResult(record, now), true, nil
	case StateAborted:
		// Terminal recorded failure: replay the recorded failure summary; an
		// intentional rerun requires a fresh ULID (ADR-0019 section 2).
		return s.replayResult(record, now), true, nil
	case StateRecoveryRequired:
		return Result{}, true, errRecoveryRequired(nil)
	case StateRunning:
		call, ok := s.lookupInflight(request)
		if !ok {
			// No local in-flight owner: the owner is executing on another
			// service instance, or crashed. Re-read the record once before
			// waiting — the record was read by execute BEFORE this in-flight
			// check, and the two are not atomic; the local owner can commit
			// the completed record and release its in-flight entry between
			// the two reads, which must serve the replay rather than an
			// unnecessary wait.
			refreshed, rerr := s.store.Get(ctx, request.Scope, request.KeyText)
			if rerr != nil {
				return Result{}, true, rerr
			}
			if refreshed == nil {
				// The record vanished (cleanup) — re-enter the execute loop,
				// which re-checks expiry from the ULID timestamp and
				// re-elects if the key is still valid.
				return Result{}, false, nil
			}
			if refreshed.PayloadHash != request.PayloadHash {
				return Result{}, true, errPayloadMismatch()
			}
			switch refreshed.State {
			case StateCompleted, StateAborted:
				return s.replayResult(refreshed, now), true, nil
			case StateRecoveryRequired:
				return Result{}, true, errRecoveryRequired(nil)
			case StateRunning:
				// Still running with no local owner: WAIT on the durable
				// record (ruling R-B) — bounded poll with backoff, then
				// replay the completed outcome; a wait that exceeds the
				// bound returns 503 idempotency_wait_timeout. A durable
				// recovery_required record returns 503
				// idempotency_recovery_required; recovery never
				// auto-returns to running (ADR-0019 section 2).
				return s.waitForDurableOutcome(ctx, request, now)
			default:
				return Result{}, true, storageError("follow existing record", fmt.Errorf("unknown state %q", refreshed.State))
			}
		}
		if err := s.waitForCall(ctx, call); err != nil {
			return Result{}, true, err
		}
		return Result{}, false, nil
	default:
		return Result{}, true, storageError("follow existing record", fmt.Errorf("unknown state %q", record.State))
	}
}

// waitForDurableOutcome waits on a durable running record owned by another
// service instance (or a crashed owner): it polls the record with bounded
// exponential backoff until the record leaves the running state, then
// replays the completed outcome (coordinator ruling R-B, recorded in
// ADR-0053). The wait is bounded by the configured single-flight wait; a
// wait that expires returns 503 idempotency_wait_timeout (Retry-After: 1) —
// the caller's retry joins or replays the same record (ADR-0011 section 3).
// 503 idempotency_recovery_required is returned only when the record is
// durably in the recovery_required state (ADR-0019 section 2: recovery never
// automatically returns to running).
//
// The poll timer is the injected service sleep and every deadline decision
// uses the injected clock, so tests drive the wait deterministically with a
// manual clock. It returns done=false only when the record vanished (the
// execute loop then re-checks expiry and re-elects).
func (s *Service) waitForDurableOutcome(ctx context.Context, request Request, now time.Time) (result Result, done bool, err error) {
	deadline := now.Add(s.policy.SingleFlightWait)
	delay := durablePollBaseInterval
	for {
		record, rerr := s.store.Get(ctx, request.Scope, request.KeyText)
		if rerr != nil {
			return Result{}, true, rerr
		}
		if record == nil {
			// The record vanished (cleanup) — re-enter the execute loop,
			// which re-checks expiry from the ULID timestamp.
			return Result{}, false, nil
		}
		if record.PayloadHash != request.PayloadHash {
			return Result{}, true, errPayloadMismatch()
		}
		switch record.State {
		case StateCompleted, StateAborted:
			return s.replayResult(record, s.now()), true, nil
		case StateRecoveryRequired:
			return Result{}, true, errRecoveryRequired(nil)
		case StateRunning:
			// Still running — check the wait bound below.
		default:
			return Result{}, true, storageError("wait for durable outcome", fmt.Errorf("unknown state %q", record.State))
		}
		current := s.now()
		if !current.Before(deadline) {
			return Result{}, true, errWaitTimeout()
		}
		// Cap the sleep at the remaining bound so the deadline is
		// re-checked promptly instead of overshooting it.
		sleepFor := delay
		if remaining := deadline.Sub(current); sleepFor > remaining {
			sleepFor = remaining
		}
		if err := s.sleep(ctx, sleepFor); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Result{}, true, ctxErr
			}
			return Result{}, true, err
		}
		delay *= 2
		if delay > durablePollMaxInterval {
			delay = durablePollMaxInterval
		}
	}
}

// replayResult builds the bounded non-secret replay answer from a completed
// (or aborted) record. Completed-record lookup happens before any domain
// staleness check, so an own-commit retry replays without rewriting
// (ADR-0011 sections 3-4).
func (s *Service) replayResult(record *Record, now time.Time) Result {
	result := Result{
		Status:         record.OriginalStatus,
		Summary:        []byte(record.Summary),
		Replayed:       true,
		PayloadHash:    record.PayloadHash,
		SecretRedacted: record.SecretRedacted,
		Record:         *record,
	}
	// TR-007 job-result expiry: at or after J but before I the same key
	// returns the original job ID/state with resultExpired=true. The 410
	// branch (now >= I) already took precedence in execute before lookup,
	// including when I == J.
	if record.JobCreatedAt != nil && !now.Before(record.JobCreatedAt.Add(s.policy.JobResultRetention)) {
		result.ResultExpired = true
	}
	return result
}

// runLeader executes the first-time handler and persists the known outcome.
// The in-flight entry is released only after the outcome is durable, so
// waiters always observe the durable result. The expiry is passed from
// execute so the returned Record is constructed directly — no post-completion
// re-read round trip.
func (s *Service) runLeader(ctx context.Context, request Request, call *inflightCall, handler TxHandler, transactional bool, expiry time.Time, options DoTxOptions) (Result, error) {
	defer s.finishInflight(request, call)

	var outcome Outcome
	completedAt := s.now()
	if transactional {
		// The domain transaction runs at the PER-CALL isolation (ADR-0053
		// §Decision, C1b per-call DoTx isolation): the default is the backend
		// default — read committed on PostgreSQL, where every statement sees
		// the latest committed state (what the P4-003 preview flow's phase-C
		// revalidation needs) — and repeatable read is an opt-in via
		// DoTxWithOptions for flows that genuinely need one pinned snapshot.
		// A global repeatable-read default caused SQLSTATE 40001 serialization
		// failures under concurrent writers on PostgreSQL (surfacing as 503
		// idempotency_recovery_required), which is why isolation is per-call.
		// On SQLite the modernc.org/sqlite driver ignores TxOptions.Isolation
		// entirely (a plain begin; WAL provides the snapshot semantics).
		//
		// SQLite self-deadlock safety at MaxOpenConns(1): the whole
		// handler + outcome path runs through the supplied tx and never
		// touches s.db inside the callback — the handler contract requires
		// every database access to go through the provided tx (see
		// TxHandler), validateOutcome is pure, and completeTx writes through
		// tx. MarkRecoveryRequired below runs only after WithTx has returned
		// and the tx is closed.
		err := contract.WithTx(ctx, s.db, contract.TxOptions{Isolation: options.Isolation, Hooks: options.Hooks}, func(txCtx context.Context, tx *sql.Tx) error {
			var err error
			outcome, err = handler(txCtx, tx)
			if err != nil {
				return err
			}
			if err := s.validateOutcome(outcome); err != nil {
				return err
			}
			// The completed outcome commits in the SAME transaction as the
			// domain mutation (ADR-0011 section 4).
			completedAt = s.now()
			return s.store.completeTx(txCtx, tx, request.Scope, request.KeyText, outcome, completedAt)
		})
		if err != nil {
			// All post-error record cleanup runs on a cancellation-stripped
			// context: under a request cancellation the request ctx itself is
			// done, and a cleanup issued through it would fail and leave the
			// record running (coordinator ruling O-1, ADR-0055 §24).
			cleanupCtx := context.WithoutCancel(ctx)
			// The domain transaction rolled back (or its commit outcome is
			// unknown). A handler abort without recording (P4-006 fix round
			// ruling G-2) removes the running record so a same-key retry
			// re-elects and re-executes fresh, and returns the handler's cause
			// unchanged — never a recorded outcome, never recovery_required.
			var signal *abortSignal
			if errors.As(err, &signal) {
				if derr := s.store.DeleteRunning(cleanupCtx, request.Scope, request.KeyText); derr != nil {
					// Fail closed: if the running record cannot be removed,
					// fall back to recovery_required rather than leaving a
					// running record no owner will complete.
					_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
					return Result{}, errRecoveryRequired(err)
				}
				return Result{}, &AbortError{Cause: signal.cause}
			}
			// Coordinator ruling O-1 (P4-006 fix round, recorded in ADR-0055
			// §24) — cancellation window semantics. contract.WithTx
			// distinguishes the windows: a callback/begin/before-commit
			// failure rolls back (the outcome is KNOWN — nothing committed),
			// while *CommitOutcomeUnknown / *PostCommitError mean the commit
			// may have or did happen (the outcome is UNCERTAIN).
			var commitUnknown *contract.CommitOutcomeUnknown
			var postCommit *contract.PostCommitError
			if errors.As(err, &commitUnknown) || errors.As(err, &postCommit) {
				// Ambiguous post-commit window: the existing designed
				// behavior — recovery_required, never auto-re-executed.
				_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
				return Result{}, errRecoveryRequired(err)
			}
			// Pre-commit cancellation: the request context was canceled or
			// its deadline passed and the error surfaced before commit, so
			// the transaction rolled back with certainty. The key must NOT be
			// poisoned: remove the running record (fail-closed fallback to
			// recovery_required if the removal fails) and return the
			// cancellation fresh — a same-key retry re-elects and re-executes.
			// The cause is the context error itself when the request context
			// is done: the cancellation is the root cause and the storage
			// error that surfaced it is only the messenger (domain storage
			// wrapping flattens causes to text, so the chain alone cannot
			// carry it). The HTTP layer maps a deadline to the registered
			// retryable 503 overloaded. A raw client cancellation returns
			// fresh from this primitive, which defines no HTTP mapping of its
			// own — the API layer maps it per its own contract (the
			// diff_receipts suite pins raw cancellation → 500 internal_error
			// on the diff preview route; the cancelled client is gone either
			// way).
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				if derr := s.store.DeleteRunning(cleanupCtx, request.Scope, request.KeyText); derr != nil {
					_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
					return Result{}, errRecoveryRequired(err)
				}
				cause := err
				if ctxErr := ctx.Err(); ctxErr != nil {
					cause = ctxErr
				}
				return Result{}, &AbortError{Cause: cause}
			}
			// Persist recovery_required in an idempotency-only
			// transaction; the content changes are gone either way, and the
			// record is never automatically re-executed.
			_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
			return Result{}, errRecoveryRequired(err)
		}
	} else {
		var err error
		outcome, err = handler(ctx, nil)
		if err != nil {
			// Non-transactional path: no rollback guarantee exists, so the
			// O-1 pre-commit cancellation conversion does NOT apply here —
			// only the explicit handler abort (G-2) removes the record.
			cleanupCtx := context.WithoutCancel(ctx)
			var signal *abortSignal
			if errors.As(err, &signal) {
				if derr := s.store.DeleteRunning(cleanupCtx, request.Scope, request.KeyText); derr != nil {
					_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
					return Result{}, errRecoveryRequired(err)
				}
				return Result{}, &AbortError{Cause: signal.cause}
			}
			_ = s.store.MarkRecoveryRequired(cleanupCtx, request.Scope, request.KeyText)
			return Result{}, errRecoveryRequired(err)
		}
		if err := s.validateOutcome(outcome); err != nil {
			_ = s.store.MarkRecoveryRequired(ctx, request.Scope, request.KeyText)
			return Result{}, errRecoveryRequired(err)
		}
		completedAt = s.now()
		if err := s.store.Complete(ctx, request.Scope, request.KeyText, outcome, completedAt); err != nil {
			// The outcome could not be persisted: the record stays running
			// and follows recovery rather than automatic re-execution.
			return Result{}, errRecoveryRequired(err)
		}
	}

	// Construct the Record directly from the known outcome — the post-
	// completion re-read was an extra DB round trip on every first execution
	// All fields are known: the outcome was just persisted with
	// completedAt, and expiry was computed in execute.
	record := Record{
		Scope:           request.Scope,
		KeyText:         request.KeyText,
		PayloadHash:     request.PayloadHash,
		State:           StateCompleted,
		OriginalStatus:  outcome.Status,
		Summary:         string(outcome.Summary),
		SecretRedacted:  outcome.SecretRedacted,
		ReceiptRedacted: outcome.ReceiptRedacted,
		JobCreatedAt:    outcome.JobCreatedAt,
		CreatedAt:       completedAt,
		CompletedAt:     &completedAt,
		ExpiresAt:       expiry,
	}
	if outcome.Failure != nil {
		record.FailureCode = outcome.Failure.Code
		record.FailureRetryable = outcome.Failure.Retryable
		record.FailureRetryAfter = outcome.Failure.RetryAfterSeconds
	}
	result := Result{
		Status:         outcome.Status,
		Summary:        append([]byte(nil), outcome.Summary...),
		FirstResponse:  append([]byte(nil), outcome.FirstResponse...),
		Replayed:       false,
		PayloadHash:    request.PayloadHash,
		SecretRedacted: outcome.SecretRedacted,
		Record:         record,
	}
	return result, nil
}

// validateOutcome enforces the bounded non-secret summary contract before an
// outcome is persisted: canonical JSON, the closed field set, the size bound,
// failure metadata for status >= 400, and the redaction markers. Status and
// failure-metadata violations use ErrInvalidOutcome; summary size/field-set
// violations use ErrSummaryTooLarge.
func (s *Service) validateOutcome(outcome Outcome) error {
	if outcome.Status < 100 || outcome.Status > 599 {
		return fmt.Errorf("%w: status %d", ErrInvalidOutcome, outcome.Status)
	}
	if outcome.Status >= 400 && outcome.Failure == nil {
		return fmt.Errorf("%w: status %d requires failure metadata", ErrInvalidOutcome, outcome.Status)
	}
	if outcome.Status < 400 && outcome.Failure != nil {
		return fmt.Errorf("%w: status %d must not carry failure metadata", ErrInvalidOutcome, outcome.Status)
	}
	if len(outcome.Summary) > s.policy.MaxSummaryBytes {
		return fmt.Errorf("%w: got %d bytes, limit %d", ErrSummaryTooLarge, len(outcome.Summary), s.policy.MaxSummaryBytes)
	}
	if len(outcome.Summary) > 0 {
		if err := canonical.ValidateCanonicalBytes(outcome.Summary); err != nil {
			return fmt.Errorf("%w: non-canonical summary: %v", ErrSummaryTooLarge, err)
		}
		var object map[string]any
		if err := json.Unmarshal(outcome.Summary, &object); err != nil {
			return fmt.Errorf("%w: summary is not a JSON object", ErrSummaryTooLarge)
		}
		if _, ok := object["resourceType"]; !ok {
			return fmt.Errorf("%w: summary lacks resourceType", ErrSummaryTooLarge)
		}
		for name := range object {
			if _, ok := closedSummaryFields[name]; !ok {
				return fmt.Errorf("%w: summary field %q is outside the closed non-secret set", ErrSummaryTooLarge, name)
			}
		}
		if outcome.SecretRedacted && object["secretRedacted"] != true {
			return fmt.Errorf("%w: secretRedacted marker missing from summary", ErrSummaryTooLarge)
		}
		if outcome.ReceiptRedacted && object["receiptRedacted"] != true {
			return fmt.Errorf("%w: receiptRedacted marker missing from summary", ErrSummaryTooLarge)
		}
	}
	return nil
}

// registerInflight returns the in-flight call for the scoped key and whether
// the caller became the local leader (no entry existed).
func (s *Service) registerInflight(request Request) (call *inflightCall, leader bool) {
	key := inFlightKey(request.Scope, request.KeyText)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.inflight[key]; ok {
		return existing, false
	}
	call = &inflightCall{done: make(chan struct{})}
	s.inflight[key] = call
	return call, true
}

// lookupInflight returns the in-flight call for the scoped key when one
// exists.
func (s *Service) lookupInflight(request Request) (call *inflightCall, ok bool) {
	key := inFlightKey(request.Scope, request.KeyText)
	s.mu.Lock()
	defer s.mu.Unlock()
	call, ok = s.inflight[key]
	return call, ok
}

// finishInflight removes the local leader entry and releases every waiter.
// The outcome is durable before this runs.
func (s *Service) finishInflight(request Request, call *inflightCall) {
	key := inFlightKey(request.Scope, request.KeyText)
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.inflight[key]; ok && current == call {
		delete(s.inflight, key)
		close(call.done)
	}
}

// waitForCall blocks one single-flight waiter until the leader releases the
// call, the configured wait elapses (503 idempotency_wait_timeout with
// Retry-After: 1), or the caller's context ends. The wait uses the injected
// sleep timer; expiry decisions never use it.
func (s *Service) waitForCall(ctx context.Context, call *inflightCall) error {
	s.mu.Lock()
	s.waiters++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.waiters--
		s.mu.Unlock()
	}()

	timerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timerResult := make(chan error, 1)
	go func() { timerResult <- s.sleep(timerCtx, s.policy.SingleFlightWait) }()
	timerPending := true
	defer func() {
		cancel()
		if timerPending {
			<-timerResult
		}
	}()

	select {
	case <-call.done:
		return nil
	case err := <-timerResult:
		timerPending = false
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		// The timer fired first: confirm the leader has not completed
		// between the select and this check before declaring a timeout.
		select {
		case <-call.done:
			return nil
		default:
		}
		return errWaitTimeout()
	case <-ctx.Done():
		return ctx.Err()
	}
}
