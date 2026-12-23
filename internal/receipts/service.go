package receipts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Service coordinates receipt issuance and first-time apply validation. The
// zero value is not usable; construct one with NewService.
//
// Issuance generates a fresh opaque token, persists only its SHA-256 hash
// with the complete binding, and returns the raw token exactly once. First-
// time apply validation looks up the record by token hash INSIDE the apply
// transaction (constant-time comparison), checks the fixed 15-minute
// validity, revalidates every binding against the caller-supplied current
// state, and marks the receipt consumed in the SAME transaction (ADR-0053).
// A completed API-008 retry never reaches this
// service: the idempotency primitive replays the completed record before any
// receipt check (ADR-0011 section 3 step 4).
//
// Every database access goes through the store or the caller-supplied
// transaction; the constructor takes db and backend to build the store.
type Service struct {
	store  *Store
	now    func() time.Time
	random func() (string, error)
}

// ServiceOption customizes a Service.
type ServiceOption func(*Service)

// WithServiceClock overrides the wall-clock time source (tests).
func WithServiceClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithServiceTokenGenerator overrides the token generator (tests use
// deterministic entropy; production uses the operating system CSPRNG).
func WithServiceTokenGenerator(generate func() (string, error)) ServiceOption {
	return func(s *Service) {
		if generate != nil {
			s.random = generate
		}
	}
}

// NewService builds the coordination service over db for backend.
func NewService(db DB, backend contract.Backend, options ...ServiceOption) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("receipts: service requires a database handle")
	}
	s := &Service{
		now:    realClock,
		random: GenerateToken,
	}
	for _, option := range options {
		option(s)
	}
	s.store = NewStore(db, backend)
	return s, nil
}

// Store returns the durable record store.
func (s *Service) Store() *Store { return s.store }

// IssuedReceipt is the answer to one successful Issue call: the raw token
// (returned exactly once) and the stored record metadata.
type IssuedReceipt struct {
	Token  string
	Record Record
}

// Issue generates a fresh opaque receipt token, persists only its SHA-256
// hash with the complete binding, and returns the raw token exactly once
// (ADR-0016). issuedAt and expiresAt are exactly 900 seconds apart — the
// fixed 15-minute validity that record retention never extends.
func (s *Service) Issue(ctx context.Context, binding Binding) (IssuedReceipt, error) {
	return s.issue(ctx, binding, func(ctx context.Context, record *Record) error {
		return s.store.Insert(ctx, record)
	})
}

// IssueTx is Issue inside a caller-supplied transaction, so the receipt
// record commits atomically with the surrounding domain work.
func (s *Service) IssueTx(ctx context.Context, tx *sql.Tx, binding Binding) (IssuedReceipt, error) {
	if tx == nil {
		return IssuedReceipt{}, fmt.Errorf("receipts: IssueTx requires a non-nil transaction")
	}
	return s.issue(ctx, binding, func(ctx context.Context, record *Record) error {
		if err := s.store.InsertTx(ctx, tx, record); err != nil {
			return storageError("insert receipt record", err)
		}
		return nil
	})
}

// issue is the shared issuance path of Issue and IssueTx.
//
// A binding rejection is 400 validation_failed (the registry-valid code) —
// invalid_argument is CLI-local and forbidden on the /v1 wire
// (docs/contract/error-codes-v1.json). The generator's token is validated
// against the exact grammar BEFORE hashing/inserting, so a faulty generator
// cannot persist an unreachable receipt; the error is actionable and plainly
// a server-side fault (not a client 400).
func (s *Service) issue(ctx context.Context, binding Binding, insert func(context.Context, *Record) error) (IssuedReceipt, error) {
	if err := binding.Validate(); err != nil {
		return IssuedReceipt{}, ValidationFailedError(err)
	}
	token, err := s.random()
	if err != nil {
		return IssuedReceipt{}, fmt.Errorf("receipts: issue: %w", err)
	}
	if !ValidTokenFormat(token) {
		return IssuedReceipt{}, fmt.Errorf("receipts: issue: token generator returned malformed token %q (want grammar %s); the generator is faulty", token, tokenPattern)
	}
	now := s.now()
	record := Record{
		TokenHash: HashToken(token),
		Binding:   binding,
		IssuedAt:  now,
		ExpiresAt: now.Add(Validity),
	}
	if err := insert(ctx, &record); err != nil {
		return IssuedReceipt{}, err
	}
	return IssuedReceipt{Token: token, Record: record}, nil
}

// Validation is the caller-supplied current state a first-time apply
// revalidates the receipt against (DFF-004: "First-time apply revalidates
// permissions, receipt validity, revisions, and hashes inside the
// transaction"). Every field is compared against the receipt's stored
// binding; any mismatch is a 409 receipt_stale.
type Validation struct {
	// Operation is the operation the caller is attempting. Binding is EXACT
	// (ADR-0053): it must equal the receipt's bound operation precisely — an
	// exact-replace apply presents OperationApplyExactReplace, a copy apply
	// OperationApplyPreviousCopy, a diff-review presentation consumption
	// OperationPreviewDiff. Any cross-flow presentation is 409 receipt_stale.
	Operation string
	// ApplicationSlug is the current application scope.
	ApplicationSlug string
	// TargetEnvironment is the current target environment.
	TargetEnvironment string
	// SourceEnvironment is the current source environment for copy/diff
	// applies; empty for exact-replace applies.
	SourceEnvironment string
	// ScopeNamespaces is the current complete namespace set.
	ScopeNamespaces []string
	// ScopeLocales is the current application-ordered locale list.
	ScopeLocales []string
	// TargetContentRevision is the current target content revision.
	TargetContentRevision string
	// SourceContentRevision is the current source content revision for
	// copy/diff applies; empty for exact-replace applies.
	SourceContentRevision string
	// NamespaceContentRevisions are the current per-namespace content
	// revisions.
	NamespaceContentRevisions map[string]string
	// StructureRevision is the current application structure revision.
	StructureRevision string
	// DesiredPayloadHash is the canonical desired-payload SHA-256 of the
	// apply request body for exact-replace applies; empty otherwise.
	DesiredPayloadHash string
	// ChangeSetHash is the change-set SHA-256 recomputed over the current
	// state for comparison with the receipt's bound hash.
	ChangeSetHash string
	// ChangeCounts is the current bounded change-count summary, compared
	// against the receipt's bound counts at consumption (ADR-0016 binds
	// "bounded change counts" into the receipt, so they are enforced at
	// consumption — a deterministic mismatch is 409 receipt_stale).
	ChangeCounts ChangeCounts
}

// Validate performs first-time apply revalidation of one raw receipt token
// against the caller-supplied current state, inside the caller's apply
// transaction (DFF-004, ADR-0016).
//
// The transaction is REQUIRED (ADR-0053). The entire check/consume
// sequence runs through it — the record lookup, every check, and the
// consumption mark — so a concurrent consumer is serialized by the database
// instead of being observed through a stale outside-the-transaction read. A
// nil tx is a caller programming error and is rejected loudly; it never
// silently skips consumption. The processing order is:
//
//  1. Token format check: a malformed token is 400 invalid_receipt.
//  2. Record lookup by SHA-256 token hash THROUGH tx: an unknown token is
//     400 invalid_receipt (the registry answers without executing).
//  3. Fixed validity: now >= expiresAt is 409 receipt_expired. This derives
//     from the stored timestamps, so it applies even when the metadata row
//     outlives validity under record retention.
//  4. Prior consumption: an already-consumed receipt is 409 receipt_stale.
//  5. Stored-binding revalidation: a stored binding that fails the
//     issuance rules — including the closed set of registered operationIds
//     — is 409 receipt_stale. Legacy or directly inserted rows with
//     forbidden/unknown operations can never pass exact-equality.
//  6. Binding revalidation: operation, target, scope, revision, and
//     change-count mismatches are 409 receipt_stale; desired-payload and
//     change-set hash mismatches are 409 receipt_hash_mismatch
//     (docs/contract/error-codes-v1.json).
//
// On success the receipt is marked consumed inside tx and the stored record
// is returned. The conditional consumption UPDATE serializes concurrent
// consumers: exactly one wins, and a loser is mapped to 409 receipt_stale —
// never a 500 storage error. A completed API-008 retry never reaches this
// function: the idempotency primitive replays the completed record first.
func (s *Service) Validate(ctx context.Context, tx *sql.Tx, token string, current Validation) (*Record, error) {
	if tx == nil {
		return nil, fmt.Errorf("receipts: Validate requires a non-nil apply transaction: the check/consume sequence must run inside the apply transaction; use Check for a read-only, non-authorizing validation")
	}
	if !ValidTokenFormat(token) {
		return nil, InvalidTokenError(fmt.Errorf("%w: malformed token", ErrInvalidToken))
	}
	tokenHash := HashToken(token)
	record, err := s.store.GetByHashTx(ctx, tx, tokenHash)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, InvalidTokenError(fmt.Errorf("%w: unknown token", ErrInvalidToken))
	}
	now := s.now()
	if err := s.evaluateRecord(record, tokenHash, now, current); err != nil {
		return nil, err
	}
	if err := s.store.MarkConsumedTx(ctx, tx, tokenHash, now); err != nil {
		if errors.Is(err, ErrAlreadyConsumed) {
			// Concurrent loser: another transaction consumed the receipt
			// first. Map to 409 receipt_stale, not a 500 storage error.
			return nil, StaleError(err)
		}
		return nil, storageError("mark receipt consumed", err)
	}
	record.ConsumedAt = &now
	return record, nil
}

// Check performs the same receipt checks as Validate but READ-ONLY: it never
// consumes the receipt and its result is NON-AUTHORIZING — a successful
// Check does not authorize any mutation. Only Validate inside the apply
// transaction consumes the receipt and authorizes the flow (ADR-0053).
// Check exists for preflight/inspection callers that must not burn the
// receipt; it runs outside any transaction through the store's read path.
func (s *Service) Check(ctx context.Context, token string, current Validation) (*Record, error) {
	if !ValidTokenFormat(token) {
		return nil, InvalidTokenError(fmt.Errorf("%w: malformed token", ErrInvalidToken))
	}
	tokenHash := HashToken(token)
	record, err := s.store.GetByHash(ctx, tokenHash)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, InvalidTokenError(fmt.Errorf("%w: unknown token", ErrInvalidToken))
	}
	if err := s.evaluateRecord(record, tokenHash, s.now(), current); err != nil {
		return nil, err
	}
	return record, nil
}

// evaluateRecord runs the shared check sequence of Validate and Check —
// constant-time hash equality, fixed validity, prior consumption,
// stored-binding revalidation, and binding match — against one loaded
// record. It never writes; consumption happens only in Validate.
func (s *Service) evaluateRecord(record *Record, tokenHash string, now time.Time, current Validation) error {
	// Constant-time hash equality: the lookup already matched on the hash,
	// but the explicit comparison documents and enforces the ADR-0016
	// constant-time path at the validation boundary.
	if !ConstantTimeEqual(record.TokenHash, tokenHash) {
		return InvalidTokenError(fmt.Errorf("%w: token hash mismatch", ErrInvalidToken))
	}
	// The stored validity interval must be EXACTLY the fixed 900 seconds
	// (coordinator ruling R-E, recorded in ADR-0053; ADR-0016: "issuedAt and
	// expiresAt are exactly 900 seconds apart"). A legacy or directly
	// inserted row with an extended — or shortened — interval is rejected
	// 409 receipt_stale: validity is fixed by contract, never by whatever
	// interval a row happens to store, and record retention never extends
	// it. The check precedes the expiry comparison so every non-conforming
	// row is classified uniformly as stale.
	if interval := record.ExpiresAt.Sub(record.IssuedAt); interval != Validity {
		return StaleError(fmt.Errorf("%w: stored validity interval %s is not the fixed %s (issued %s, expires %s)",
			ErrStale, interval, Validity,
			record.IssuedAt.UTC().Format(time.RFC3339Nano),
			record.ExpiresAt.UTC().Format(time.RFC3339Nano)))
	}
	if record.Expired(now) {
		return ExpiredError(fmt.Errorf("%w: issued %s expires %s",
			ErrExpired,
			record.IssuedAt.UTC().Format(time.RFC3339Nano),
			record.ExpiresAt.UTC().Format(time.RFC3339Nano)))
	}
	if record.ConsumedAt != nil {
		return StaleError(fmt.Errorf("%w: consumed at %s",
			ErrAlreadyConsumed, record.ConsumedAt.UTC().Format(time.RFC3339Nano)))
	}
	// Revalidate the STORED binding at consumption (ADR-0053).
	// Binding.Validate enforces the closed set of registered operationIds
	// (request-only preview operationIds and unknown operations are rejected)
	// plus every other issuance rule, so a legacy or directly inserted row
	// with a forbidden/unknown operation can never pass exact-equality. The
	// inner error is rendered with %v deliberately: only ErrStale is wrapped
	// so errors.Is classification stays unambiguous for the HTTP mapper.
	if err := record.Binding.Validate(); err != nil {
		return StaleError(fmt.Errorf("%w: stored binding fails issuance revalidation (closed registered operation set): %v", ErrStale, err))
	}
	if err := validateBindingMatch(record.Binding, current); err != nil {
		if errors.Is(err, ErrHashMismatch) {
			return HashMismatchError(err)
		}
		return StaleError(err)
	}
	return nil
}

// validateBindingMatch compares every stored binding field against the
// caller-supplied current state. The first mismatch wins and is reported with
// the mismatched field name; the comparison is deterministic so both backends
// produce identical rejections. Desired-payload and change-set hash
// mismatches wrap ErrHashMismatch (409 receipt_hash_mismatch per
// docs/contract/error-codes-v1.json); all other mismatches — including
// change counts — wrap ErrStale (409 receipt_stale).
func validateBindingMatch(bound Binding, current Validation) error {
	if !operationMatches(bound.Operation, current.Operation) {
		return fmt.Errorf("%w: operation: receipt binds %q, apply attempts %q",
			ErrStale, bound.Operation, current.Operation)
	}
	if bound.ApplicationSlug != current.ApplicationSlug {
		return fmt.Errorf("%w: application: receipt binds %q, current %q",
			ErrStale, bound.ApplicationSlug, current.ApplicationSlug)
	}
	if bound.TargetEnvironment != current.TargetEnvironment {
		return fmt.Errorf("%w: target environment: receipt binds %q, current %q",
			ErrStale, bound.TargetEnvironment, current.TargetEnvironment)
	}
	if bound.SourceEnvironment != current.SourceEnvironment {
		return fmt.Errorf("%w: source environment: receipt binds %q, current %q",
			ErrStale, bound.SourceEnvironment, current.SourceEnvironment)
	}
	if !stringSlicesEqual(bound.ScopeNamespaces, current.ScopeNamespaces) {
		return fmt.Errorf("%w: scope namespaces differ", ErrStale)
	}
	if !stringSlicesEqual(bound.ScopeLocales, current.ScopeLocales) {
		return fmt.Errorf("%w: scope locales differ", ErrStale)
	}
	if bound.TargetContentRevision != current.TargetContentRevision {
		return fmt.Errorf("%w: target content revision: receipt binds %q, current %q",
			ErrStale, bound.TargetContentRevision, current.TargetContentRevision)
	}
	if bound.SourceContentRevision != current.SourceContentRevision {
		return fmt.Errorf("%w: source content revision: receipt binds %q, current %q",
			ErrStale, bound.SourceContentRevision, current.SourceContentRevision)
	}
	if !stringMapsEqual(bound.NamespaceContentRevisions, current.NamespaceContentRevisions) {
		return fmt.Errorf("%w: namespace content revisions differ", ErrStale)
	}
	if bound.StructureRevision != current.StructureRevision {
		return fmt.Errorf("%w: structure revision: receipt binds %q, current %q",
			ErrStale, bound.StructureRevision, current.StructureRevision)
	}
	if bound.DesiredPayloadHash != current.DesiredPayloadHash {
		return fmt.Errorf("%w: desired-payload hash mismatch", ErrHashMismatch)
	}
	if bound.ChangeSetHash != current.ChangeSetHash {
		return fmt.Errorf("%w: change-set hash mismatch", ErrHashMismatch)
	}
	// ADR-0016 binds "bounded change counts" into the receipt, so they are
	// enforced at consumption — a deterministic mismatch is 409 receipt_stale.
	if bound.ChangeCounts != current.ChangeCounts {
		return fmt.Errorf("%w: change counts: receipt binds %+v, current %+v",
			ErrStale, bound.ChangeCounts, current.ChangeCounts)
	}
	return nil
}

// operationMatches reports whether a receipt issued for boundOperation
// authorizes a first-time consumption attempting currentOperation.
//
// Operation binding is EXACT (ADR-0053): per ADR-0016 ("An exact-replace
// receipt binds: operation `applyExactReplace`…") and DFF-004 ("Bind the
// receipt to operation"), a
// receipt authorizes only the precise operation flow it was issued for. A
// receipt issued under one flow must NEVER authorize a different flow — a
// diff-preview receipt must not authorize a copy or exact-replace apply —
// and such cross-flow use returns 409 receipt_stale. A preview issuance
// binds the apply operation it authorizes (ADR-0016 wording), so the
// comparison is exact equality with no preview→apply or cross-flow mapping.
func operationMatches(boundOperation, currentOperation string) bool {
	return boundOperation == currentOperation
}

// stringSlicesEqual reports whether two string slices are equal in order.
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// stringMapsEqual reports whether two string maps are equal.
func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if other, ok := b[key]; !ok || other != value {
			return false
		}
	}
	return true
}

// Lookup returns the stored record for one raw token without validating it,
// for administrative and test inspection. The raw token is never returned.
func (s *Service) Lookup(ctx context.Context, token string) (*Record, error) {
	if !ValidTokenFormat(token) {
		return nil, InvalidTokenError(fmt.Errorf("%w: malformed token", ErrInvalidToken))
	}
	return s.store.GetByHash(ctx, HashToken(token))
}
