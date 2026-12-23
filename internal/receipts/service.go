package receipts

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Service coordinates receipt issuance and first-time apply validation. The
// zero value is not usable; construct one with NewService.
//
// Issuance generates a fresh opaque token, persists only its SHA-256 hash
// with the complete binding, and returns the raw token exactly once. First-
// time apply validation looks up the record by token hash (constant-time
// comparison), checks the fixed 15-minute validity, and revalidates every
// binding against the caller-supplied current state. A completed API-008
// retry never reaches this service: the idempotency primitive replays the
// completed record before any receipt check (ADR-0011 section 3 step 4).
type Service struct {
	store   *Store
	db      DB
	backend contract.Backend
	now     func() time.Time
	random  func() (string, error)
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
		db:      db,
		backend: backend,
		now:     realClock,
		random:  GenerateToken,
	}
	for _, option := range options {
		option(s)
	}
	s.store = NewStore(db, backend, WithClock(s.now))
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
	if err := binding.Validate(); err != nil {
		return IssuedReceipt{}, newError(400, "invalid_argument", err)
	}
	token, err := s.random()
	if err != nil {
		return IssuedReceipt{}, fmt.Errorf("receipts: issue: %w", err)
	}
	now := s.now()
	record := Record{
		TokenHash: HashToken(token),
		Binding:   binding,
		IssuedAt:  now,
		ExpiresAt: now.Add(Validity),
	}
	if err := s.store.Insert(ctx, &record); err != nil {
		return IssuedReceipt{}, err
	}
	return IssuedReceipt{Token: token, Record: record}, nil
}

// IssueTx is Issue inside a caller-supplied transaction, so the receipt
// record commits atomically with the surrounding domain work.
func (s *Service) IssueTx(ctx context.Context, tx *sql.Tx, binding Binding) (IssuedReceipt, error) {
	if err := binding.Validate(); err != nil {
		return IssuedReceipt{}, newError(400, "invalid_argument", err)
	}
	token, err := s.random()
	if err != nil {
		return IssuedReceipt{}, fmt.Errorf("receipts: issue: %w", err)
	}
	now := s.now()
	record := Record{
		TokenHash: HashToken(token),
		Binding:   binding,
		IssuedAt:  now,
		ExpiresAt: now.Add(Validity),
	}
	if err := s.store.InsertTx(ctx, tx, &record); err != nil {
		return IssuedReceipt{}, storageError("insert receipt record", err)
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
	// (P4-003 ruling, ADR-0053): it must equal the receipt's bound operation
	// precisely — an exact-replace apply presents OperationApplyExactReplace,
	// a copy apply OperationApplyCopy, a diff detail/export consumption
	// OperationDiffPreview. Any cross-flow presentation is 409 receipt_stale.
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
}

// Validate performs first-time apply revalidation of one raw receipt token
// against the caller-supplied current state, inside one transaction (DFF-004,
// ADR-0016). The processing order is:
//
//  1. Token format check: a malformed token is 400 invalid_receipt.
//  2. Record lookup by SHA-256 token hash: an unknown token is 400
//     invalid_receipt (the registry answers without executing).
//  3. Fixed validity: now >= expiresAt is 409 receipt_expired. This derives
//     from the stored timestamps, so it applies even when the metadata row
//     outlives validity under record retention.
//  4. Prior consumption: an already-consumed receipt is 409 receipt_stale.
//  5. Binding revalidation: every operation, target, scope, revision, and
//     hash mismatch is 409 receipt_stale.
//
// On success the receipt is marked consumed inside tx and the stored record
// is returned. A completed API-008 retry never reaches this function: the
// idempotency primitive replays the completed record first.
func (s *Service) Validate(ctx context.Context, tx *sql.Tx, token string, current Validation) (*Record, error) {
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
	// Constant-time hash equality: the lookup already matched on the hash,
	// but the explicit comparison documents and enforces the ADR-0016
	// constant-time path at the validation boundary.
	if !ConstantTimeEqual(record.TokenHash, tokenHash) {
		return nil, InvalidTokenError(fmt.Errorf("%w: token hash mismatch", ErrInvalidToken))
	}
	now := s.now()
	if record.Expired(now) {
		return nil, ExpiredError(fmt.Errorf("%w: issued %s expires %s",
			ErrExpired,
			record.IssuedAt.UTC().Format(time.RFC3339Nano),
			record.ExpiresAt.UTC().Format(time.RFC3339Nano)))
	}
	if record.ConsumedAt != nil {
		return nil, StaleError(fmt.Errorf("%w: consumed at %s",
			ErrAlreadyConsumed, record.ConsumedAt.UTC().Format(time.RFC3339Nano)))
	}
	if err := validateBindingMatch(record.Binding, current); err != nil {
		return nil, StaleError(err)
	}
	if tx != nil {
		if err := s.store.MarkConsumedTx(ctx, tx, tokenHash, now); err != nil {
			return nil, storageError("mark receipt consumed", err)
		}
	}
	return record, nil
}

// validateBindingMatch compares every stored binding field against the
// caller-supplied current state. The first mismatch wins and is reported with
// the mismatched field name; the comparison is deterministic so both backends
// produce identical rejections.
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
		return fmt.Errorf("%w: desired-payload hash mismatch", ErrStale)
	}
	if bound.ChangeSetHash != current.ChangeSetHash {
		return fmt.Errorf("%w: change-set hash mismatch", ErrStale)
	}
	return nil
}

// operationMatches reports whether a receipt issued for boundOperation
// authorizes a first-time consumption attempting currentOperation.
//
// Operation binding is EXACT (P4-003 coordinator ruling, recorded in
// ADR-0053): per ADR-0016 ("An exact-replace receipt binds: operation
// `applyExactReplace`…") and DFF-004 ("Bind the receipt to operation"), a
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
