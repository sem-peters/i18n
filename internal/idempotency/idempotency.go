// Package idempotency implements the shared durable API-008 write-idempotency
// primitive (implementation plan P2-001; requirement API-008) that every
// public REST resource-mutation endpoint depends on, directly or transitively.
// Login, OIDC, and offline bootstrap flows are exempt and never use it.
//
// # Scope
//
// The package owns:
//
//   - Strict canonical uppercase ULID idempotency-key parsing (ADR-0011
//     section 1): lowercase, non-Crockford characters, and other lengths are
//     rejected, never normalized; the 48-bit Unix-millisecond timestamp is
//     decoded from the first ten characters.
//   - The canonical request-payload hash (ADR-0011 section 2): the CJSONv1
//     idempotency-request envelope over operation, application scope, the
//     decoded target (method, matched route template, path parameters, sorted
//     query values), and the body representation (media type, schema version,
//     payload SHA-256, record count), hashed with the production
//     internal/canonical codec. Golden tests pin byte-level compatibility
//     with docs/contract/fixtures/idempotency/hash-*.json.
//   - The durable record store over the idempotency_records table (migration
//     0009) with the ADR-0019 state machine: running, completed,
//     recovery_required, aborted.
//   - The single-flight execution service (ADR-0011 section 3): expiry from
//     the ULID timestamp checked BEFORE record lookup (410 without
//     re-execution, even after cleanup), atomic scoped lookup (409 on payload
//     mismatch), completed-record replay BEFORE any domain staleness check
//     (own-commit retry replays without rewriting), durable running-insert
//     leader election, in-memory waiter coordination, and bounded non-secret
//     result-summary replay (secret-producing first responses are never
//     stored or replayed).
//   - Retention policy validation (ADR-0019 section 1): 400-day default and
//     minimum idempotency retention, 30-day job-result retention, configurable
//     longer with NO maximum, idempotencySeconds >= jobResultSeconds (equality
//     valid), exact now >= expiry boundaries.
//
// The package deliberately does NOT implement any domain staleness check
// (receipt expiry, revision staleness, eligibility): those run only inside
// first-time execution handlers, after the completed-record lookup. It also
// does not implement the ADR-0018 section 7 logout proof table; the identity
// package's logout handler owns logout_replay_records and composes with this
// package's DoTx so the revocation, the proof row, and the completed record
// commit in one transaction.
//
// # Dependencies
//
// The package depends only on the standard library, the production canonical
// codec (internal/canonical), and the driver-neutral storage contracts in
// internal/storage/contract. It imports no concrete database adapter and no
// identity or authorization package; subjects are opaque strings, so no
// import cycle is possible (ADR-0002). Every dependency (clock, sleep,
// transaction hooks) is constructor-injected.
package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// DB is the storage contract the store and service run against: the neutral
// contract.DBTX plus transaction begin. It is satisfied by *sql.DB and
// *contract.Handle, so the same code runs unchanged on SQLite and PostgreSQL
// (ARC-003) and never selects a concrete driver (ADR-0002).
type DB interface {
	contract.DBTX
	contract.Beginner
}

// Contract defaults (ADR-0011 section 5, ADR-0019 section 1,
// docs/contract/defaults-v1.json).
const (
	// DefaultIdempotencyRetention is the 400-day default and minimum
	// idempotency metadata/result-summary retention (34,560,000 seconds).
	DefaultIdempotencyRetention = 400 * 24 * time.Hour
	// DefaultJobResultRetention is the 30-day default and minimum job-result
	// retention (2,592,000 seconds).
	DefaultJobResultRetention = 30 * 24 * time.Hour
	// DefaultSingleFlightWait is the default single-flight wait bound.
	DefaultSingleFlightWait = 30 * time.Second
	// MinimumSingleFlightWait and MaximumSingleFlightWait bound the
	// configurable single-flight wait (defaults-v1.json idempotency).
	MinimumSingleFlightWait = 5 * time.Second
	MaximumSingleFlightWait = 120 * time.Second
	// DefaultMaxSummaryBytes bounds a stored result summary (4096 canonical
	// bytes, idempotent-replay-v1.schema.json maxCanonicalBytes).
	DefaultMaxSummaryBytes = 4096
	// MaxULIDFutureSkew is the accepted future ULID clock skew (300 seconds,
	// fixed by defaults-v1.json idempotency.ulidFutureSkewSeconds).
	MaxULIDFutureSkew = 300 * time.Second
	// WaitTimeoutRetryAfterSeconds is the Retry-After hint on 503
	// idempotency_wait_timeout (ADR-0011 section 3).
	WaitTimeoutRetryAfterSeconds = 1
)

// Sentinel errors. Callers classify them with errors.Is; the HTTP layer maps
// them to the stable contract error codes via the Error Status/Code fields.
var (
	// ErrInvalidKey reports an Idempotency-Key that is not one canonical
	// uppercase ULID (400 invalid_idempotency_key).
	ErrInvalidKey = errors.New("idempotency: invalid idempotency key")
	// ErrClockSkew reports a ULID timestamp more than 300 seconds in the
	// future (400 idempotency_clock_skew).
	ErrClockSkew = errors.New("idempotency: ulid clock skew exceeds 300 seconds")
	// ErrExpired reports a ULID past its retention boundary (410
	// idempotency_key_expired). Expiry derives from the ULID timestamp, so it
	// applies even when cleanup already removed the record.
	ErrExpired = errors.New("idempotency: key expired")
	// ErrPayloadMismatch reports the same scoped key with a different
	// canonical payload hash (409 idempotency_payload_mismatch).
	ErrPayloadMismatch = errors.New("idempotency: payload mismatch")
	// ErrWaitTimeout reports a single-flight waiter still blocked after the
	// configured wait (503 idempotency_wait_timeout, Retry-After: 1).
	ErrWaitTimeout = errors.New("idempotency: single-flight wait timeout")
	// ErrRecoveryRequired reports a durable running/recovery_required record
	// whose outcome is uncertain (503 idempotency_recovery_required). It is
	// never automatically re-executed.
	ErrRecoveryRequired = errors.New("idempotency: recovery required")
	// ErrInvalidRetention reports an invalid retention policy (positivity,
	// minima, or idempotency < jobResult ordering).
	ErrInvalidRetention = errors.New("idempotency: invalid retention policy")
	// ErrInvalidPolicy reports an invalid non-retention policy field
	// (single-flight wait range, summary byte bound). Split from
	// ErrInvalidRetention so callers classify retention misconfiguration
	// separately from wait/bound misconfiguration.
	ErrInvalidPolicy = errors.New("idempotency: invalid policy field")
	// ErrInvalidRequest reports a malformed scope, envelope, or payload hash
	// (400 invalid_idempotency_payload / invalid_idempotency_scope).
	ErrInvalidRequest = errors.New("idempotency: invalid request")
	// ErrInvalidOutcome reports a handler outcome that violates the result
	// contract: HTTP status outside 100-599, missing/extra failure metadata,
	// or a summary over the 4096-byte bound or outside the closed non-secret
	// field set. Split from the former catch-all ErrSummaryTooLarge so
	// callers distinguish "bad status/metadata" from "summary too large"
	// The outcome is uncertain and follows recovery rather than automatic
	// re-execution.
	ErrInvalidOutcome = errors.New("idempotency: invalid handler outcome")
	// ErrSummaryTooLarge reports a handler result summary over the 4096-byte
	// bound or outside the closed non-secret field set. The outcome is
	// uncertain and follows recovery rather than automatic re-execution.
	ErrSummaryTooLarge = errors.New("idempotency: result summary too large or not closed")
	// ErrStorageUnavailable marks an infrastructure failure in the storage
	// layer. Domain sentinels are never wrapped with this error.
	ErrStorageUnavailable = errors.New("idempotency: storage unavailable")
)

// Error is a contract error carrying the stable HTTP mapping for one
// rejection. The HTTP layer reads Status/Code/RetryAfterSeconds; callers
// classify the wrapped sentinel with errors.Is.
type Error struct {
	Status            int
	Code              string
	RetryAfterSeconds int
	Err               error
}

func (e *Error) Error() string { return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// AbortError is returned by Do/DoTx when a handler aborted the execution
// WITHOUT recording any outcome (P4-006 fix round ruling G-2, recorded in
// ADR-0055): the domain transaction rolled back, the durable running record
// was REMOVED, and Cause is the handler's own error, returned fresh. A
// same-key retry therefore re-elects and re-executes instead of replaying a
// recorded outcome or hitting recovery_required — the semantics the
// registered replay contract requires for non-recordable rejections such as
// an in-transaction permission_denied (403 is absent from
// x-api008-replay-contract.recordableStatuses and present in
// freshStructuredErrorOnlyCodes).
type AbortError struct {
	Cause error
}

func (e *AbortError) Error() string {
	return fmt.Sprintf("idempotency: execution aborted without recording: %v", e.Cause)
}
func (e *AbortError) Unwrap() error { return e.Cause }

// abortSignal is the handler-return wrapper that requests the abort
// semantics. Handlers build it with AbortWithoutRecord.
type abortSignal struct{ cause error }

func (e *abortSignal) Error() string { return "idempotency: abort without record: " + e.cause.Error() }
func (e *abortSignal) Unwrap() error { return e.cause }

// AbortWithoutRecord wraps cause as a handler return value meaning: roll back
// the domain transaction, remove the durable running record, and return cause
// to the caller fresh (never recorded, never recovery_required). It is the
// primitive's non-recordable-rejection mechanism for rejections the
// registered replay contract forbids recording (P4-006 fix round ruling G-2;
// the known=false classification precedent of internal/translations
// classifyDomainError, extended so the key is not poisoned). Handlers must
// only use it for rejections that made NO content or revision write — the
// domain transaction rolls back either way, but the record removal is only
// honest when nothing partial committed (the rollback guarantees that).
func AbortWithoutRecord(cause error) error {
	if cause == nil {
		cause = errors.New("idempotency: abort without record (nil cause)")
	}
	return &abortSignal{cause: cause}
}

// newError builds one contract error.
func newError(status int, code string, retryAfterSeconds int, err error) error {
	return &Error{Status: status, Code: code, RetryAfterSeconds: retryAfterSeconds, Err: err}
}

// InvalidKeyError maps err to 400 invalid_idempotency_key.
func InvalidKeyError(err error) error { return newError(400, "invalid_idempotency_key", 0, err) }

// Scope patterns from ADR-0011 section 1 and the contract fixtures.
var (
	subjectPattern          = regexp.MustCompile(`^(user|api-key):[A-Za-z0-9_-]{1,128}$`)
	applicationScopePattern = regexp.MustCompile(`^(instance|application:[a-z0-9]+(?:-[a-z0-9]+)*)$`)
	operationPattern        = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	sha256Pattern           = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Scope is the API-008 uniqueness boundary: (subject, operation,
// application_scope). The durable primary key adds the idempotency key.
type Scope struct {
	// Subject is "user:<stable-user-id>" or "api-key:<stable-key-id>", never
	// a password, token, or key secret.
	Subject string
	// Operation is the exact OpenAPI operationId (ADR-0010).
	Operation string
	// ApplicationScope is "application:<application-slug>" or the literal
	// "instance". The structured prefix prevents collision with an
	// application named "instance".
	ApplicationScope string
}

// Validate checks the scope against the contract patterns.
func (s Scope) Validate() error {
	if !subjectPattern.MatchString(s.Subject) {
		return newError(400, "invalid_idempotency_subject", 0,
			fmt.Errorf("%w: subject %q", ErrInvalidRequest, s.Subject))
	}
	if !operationPattern.MatchString(s.Operation) {
		return newError(400, "invalid_idempotency_scope", 0,
			fmt.Errorf("%w: operation %q", ErrInvalidRequest, s.Operation))
	}
	if !applicationScopePattern.MatchString(s.ApplicationScope) {
		return newError(400, "invalid_idempotency_scope", 0,
			fmt.Errorf("%w: application scope %q", ErrInvalidRequest, s.ApplicationScope))
	}
	return nil
}

// Request identifies one logical mutation attempt: the uniqueness scope, the
// canonical ULID key text, and the canonical payload hash computed over the
// ADR-0011 envelope.
type Request struct {
	Scope       Scope
	KeyText     string
	PayloadHash string
}

// NewRequest validates the scope, strictly parses the ULID key, and validates
// the payload hash representation. The payload hash itself is computed with
// HashEnvelope (or HashNoBodyEnvelope for a no-body mutation).
func NewRequest(scope Scope, keyText, payloadHash string) (Request, error) {
	if err := scope.Validate(); err != nil {
		return Request{}, err
	}
	if _, err := ParseULID(keyText); err != nil {
		return Request{}, InvalidKeyError(err)
	}
	if !sha256Pattern.MatchString(payloadHash) {
		return Request{}, newError(400, "invalid_idempotency_payload", 0,
			fmt.Errorf("%w: payload hash %q", ErrInvalidRequest, payloadHash))
	}
	return Request{Scope: scope, KeyText: keyText, PayloadHash: payloadHash}, nil
}

// Record states (the migration CHECK constraint allows exactly these values
// on both backends; ADR-0019 section 2).
type State string

const (
	StateRunning          State = "running"
	StateCompleted        State = "completed"
	StateRecoveryRequired State = "recovery_required"
	StateAborted          State = "aborted"
)

// Record is one durable idempotency_records row. Summary is the bounded
// non-secret canonical JSON summary; FirstResponse is never part of a stored
// record. OriginalStatus == 0 means no status was recorded (NULL column);
// FailureRetryAfter == 0 means no Retry-After was recorded. The separate
// HasOriginalStatus/HasFailureRetryAfter booleans were removed as dead code
// HTTP statuses are always 100-599, so zero unambiguously means absent.
type Record struct {
	Scope             Scope
	KeyText           string
	PayloadHash       string
	State             State
	OriginalStatus    int
	Summary           string
	FailureCode       string
	FailureRetryable  bool
	FailureRetryAfter int
	SecretRedacted    bool
	ReceiptRedacted   bool
	JobCreatedAt      *time.Time
	CreatedAt         time.Time
	CompletedAt       *time.Time
	ExpiresAt         time.Time
}

// Failure describes a recorded final failure outcome (originalStatus >= 400)
// replayed inside the idempotent-replay envelope's failure object.
type Failure struct {
	Code              string
	Retryable         bool
	RetryAfterSeconds int
}

// Outcome is a handler's known final outcome. A non-nil handler error means
// the outcome is UNCERTAIN and follows recovery; it is never automatically
// retried.
type Outcome struct {
	// Status is the original HTTP status, recorded even for domain failures
	// (for example a known 409) so a retry does not repeat them.
	Status int
	// Summary is the bounded non-secret canonical JSON result summary
	// (closed idempotent-replay-v1 field set, at most 4096 bytes).
	Summary []byte
	// Failure is required when Status >= 400.
	Failure *Failure
	// SecretRedacted marks that a secret-producing first response omits the
	// secret on replay; the summary must carry secretRedacted: true.
	SecretRedacted bool
	// ReceiptRedacted marks that a receipt-producing first response omits the
	// raw receipt on replay; the summary must carry receiptRedacted: true.
	ReceiptRedacted bool
	// JobCreatedAt is the durable job creation instant for TR-007 job
	// operations; required when the operation produces a job.
	JobCreatedAt *time.Time
	// FirstResponse is returned only to the executing leader and is NEVER
	// stored; it may carry a one-time secret under the endpoint-specific
	// schema.
	FirstResponse []byte
}

// Result is the service's answer to one Do/DoTx call.
type Result struct {
	Status        int
	Summary       []byte
	FirstResponse []byte // nil on replay
	Replayed      bool
	ResultExpired bool
	PayloadHash   string
	// SecretRedacted reports that the operation produces a one-time secret
	// and the stored summary carries secretRedacted:true, so a replay never
	// returns a reusable secret (API-008). It is surfaced directly on the
	// Result so callers need not dig through Record.
	SecretRedacted bool
	Record         Record
}

// Err returns a non-nil *Error when the result represents a recorded failure
// outcome — a completed record whose original status is an error (>= 400)
// carrying a failure code — so callers can handle the recorded-rejection
// channel (which returns a nil error) uniformly with the error-returning
// channels (request validation, non-recorded rejections, and contract errors
// such as payload-mismatch 409, expiry 410, and recovery 503). It returns nil
// for successful outcomes and for results carrying no recorded failure code.
// The returned error's Code is the registered failure code; where two
// recorded outcomes share a code (for example a duplicate-grant conflict and
// a last-owner rejection both report resource_conflict), the bounded Summary
// state field remains the discriminator.
func (r Result) Err() error {
	if r.Status < 400 || r.Record.FailureCode == "" {
		return nil
	}
	return &Error{
		Status:            r.Status,
		Code:              r.Record.FailureCode,
		RetryAfterSeconds: r.Record.FailureRetryAfter,
		Err:               fmt.Errorf("recorded %s outcome", r.Record.FailureCode),
	}
}

// Handler executes a first-time mutation whose outcome is already durable
// (or needs no domain transaction). A non-nil error means the outcome is
// uncertain.
type Handler func(ctx context.Context) (Outcome, error)

// TxHandler executes a first-time mutation inside the supplied transaction;
// the completed idempotency record commits in the SAME transaction, so a
// successful database mutation and its completed outcome are atomic
// (ADR-0011 section 4). Returning a nil error commits whatever the handler
// wrote plus the completed record; handlers must return a known-failure
// Outcome (Status >= 400) only when the transaction carries no domain writes.
// A non-nil error rolls the transaction back and follows recovery.
//
// Every database access the handler needs MUST go through the provided tx —
// never through the service's database handle — so the path cannot
// self-deadlock on SQLite at MaxOpenConns(1) (coordinator ruling R-C,
// recorded in ADR-0053). The transaction's isolation is per-call
// (ADR-0053 §Decision, C1b per-call DoTx isolation): DoTx uses the backend
// default (read committed on PostgreSQL — every statement sees the latest
// committed state); flows that need one pinned snapshot opt in via
// DoTxWithOptions with DoTxOptions{Isolation: sql.LevelRepeatableRead}.
type TxHandler func(ctx context.Context, tx *sql.Tx) (Outcome, error)

// Policy is the validated retention and wait configuration.
type Policy struct {
	IdempotencyRetention time.Duration
	JobResultRetention   time.Duration
	SingleFlightWait     time.Duration
	MaxSummaryBytes      int
}

// DefaultPolicy returns the ADR-0011/ADR-0019 defaults.
func DefaultPolicy() Policy {
	return Policy{
		IdempotencyRetention: DefaultIdempotencyRetention,
		JobResultRetention:   DefaultJobResultRetention,
		SingleFlightWait:     DefaultSingleFlightWait,
		MaxSummaryBytes:      DefaultMaxSummaryBytes,
	}
}

// Validate enforces positivity, the 400/30-day minima, the
// idempotency >= jobResult ordering (equality valid), the single-flight wait
// range, and the summary bound. NO maximum retention is enforced (ADR-0019
// section 1 withdraws the former ceiling; a 4,000-day configuration is
// valid).
func (p Policy) Validate() error {
	if p.IdempotencyRetention <= 0 || p.JobResultRetention <= 0 {
		return fmt.Errorf("%w: durations must be positive", ErrInvalidRetention)
	}
	if p.IdempotencyRetention < DefaultIdempotencyRetention {
		return fmt.Errorf("%w: idempotency retention %s below the 400-day minimum", ErrInvalidRetention, p.IdempotencyRetention)
	}
	if p.JobResultRetention < DefaultJobResultRetention {
		return fmt.Errorf("%w: job-result retention %s below the 30-day minimum", ErrInvalidRetention, p.JobResultRetention)
	}
	if p.IdempotencyRetention < p.JobResultRetention {
		return fmt.Errorf("%w: idempotency retention shorter than job-result retention", ErrInvalidRetention)
	}
	if p.SingleFlightWait < MinimumSingleFlightWait || p.SingleFlightWait > MaximumSingleFlightWait {
		return fmt.Errorf("%w: single-flight wait %s outside %s..%s", ErrInvalidPolicy, p.SingleFlightWait, MinimumSingleFlightWait, MaximumSingleFlightWait)
	}
	if p.MaxSummaryBytes < 1 || p.MaxSummaryBytes > DefaultMaxSummaryBytes {
		return fmt.Errorf("%w: summary bound %d outside 1..%d", ErrInvalidPolicy, p.MaxSummaryBytes, DefaultMaxSummaryBytes)
	}
	return nil
}

// ExpiryAt returns the idempotency expiry instant for one ULID: the ULID
// timestamp plus the configured retention. The boundary is inclusive: now >=
// expiry means expired.
func (p Policy) ExpiryAt(key ULID) time.Time {
	return key.Timestamp().Add(p.IdempotencyRetention)
}

// realClock is the production time source; tests inject manual clocks.
func realClock() time.Time { return time.Now().UTC() }

// realSleep is the production single-flight wait timer (monotonic).
func realSleep(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// formatTimestamp renders a timestamp for storage: RFC3339Nano in UTC, the
// TEXT convention every production migration uses on both backends (ARC-003).
func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// parseTimestamp reads a stored RFC3339Nano UTC timestamp.
func parseTimestamp(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

// scanBool normalizes the SQLite INTEGER and PostgreSQL BOOLEAN driver
// representations of a boolean column.
func scanBool(raw any) (bool, error) {
	switch value := raw.(type) {
	case bool:
		return value, nil
	case int64:
		return value != 0, nil
	default:
		return false, fmt.Errorf("idempotency: boolean column scanned as %T", raw)
	}
}

// storageError wraps a storage-layer failure with ErrStorageUnavailable.
// The driver error is wrapped with %w, so errors.Is/As root-cause mapping
// works while ErrStorageUnavailable stays in the chain for the 503
// database_unavailable mapping.
func storageError(op string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrStorageUnavailable, op, err)
}

// isUniqueViolation reports whether err is a backend unique-constraint
// violation. Both adapters surface the constraint in the error text; the
// scoped primary key is the only realistic unique path because every column
// of the key is caller-supplied contract data (ADR-0002 keeps this package
// driver-free, so the classification is textual, exactly like the domain and
// identity packages).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	// Same case-insensitive substring pattern as internal/domain and
	// internal/identity.
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate")
}
