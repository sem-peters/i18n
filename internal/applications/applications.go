// Package applications implements the application-creation application
// service of implementation plan P2-013 (requirements DOM-003, AUTH-004,
// AUTH-010, OPS-004, API-001, API-008): the instance-administrator-only
// creation of the top-level resource in the hierarchy (application →
// environment → namespace → key → translation) with full aggregate
// orchestration in ONE transaction.
//
// # Scope
//
// The service composes, by constructor injection:
//
//   - the P1-006 domain.ApplicationStore (application row + approved
//     revision metadata), domain.MembershipStore (direct membership +
//     initial-Owner designation with the full grant set), and
//     domain.GrantStore (direct grants);
//   - the P1-007 domain.LanguageStore (ordered locale list + default
//     source), the P1-008 domain.NamespaceStore (namespace set), and the
//     P1-009 domain.EnvironmentStore (linear environment order);
//   - the P2-001 authz.Engine (the AUTH-010 instance-administrator
//     boundary), which decides every call (application.create, instance
//     scope);
//   - the P2-001 idempotency.Service (the shared API-008 primitive), which
//     wraps the creation with ULID single-flight, original-status replay,
//     payload-mismatch 409, and expiry 410 — scoped by
//     subject+operation+INSTANCE (the application does not exist yet, so
//     the ADR-0011 scope segment is "instance", the same scope the
//     identity logout flow uses);
//   - an AuditRecorder contract port (the application.* action contracts),
//     following the identity and translations package pattern. Durable
//     emission through the P1-005 AuditAppender is wired by the audit
//     package's bridge, not here.
//
// The service owns:
//
//   - Full aggregate orchestration (DOM-003): one transaction creates the
//     application row and its revision metadata, every explicitly
//     requested language (with the default source), every explicitly
//     requested namespace, every explicitly requested environment, and the
//     initial Owner's membership plus full application-level grant set.
//     No implicit resources are created: zero namespaces and environments
//     unless explicitly supplied, no sample content, no hidden default
//     stages, no memberships beyond the initial Owner.
//   - The AUTH-010 instance-administrator boundary: only the instance
//     administrator marker satisfies application.create; application
//     access administrators (access.manage holders) cannot create
//     applications or gain installation-wide powers. API-key subjects
//     never hold instance powers.
//   - Initial-Owner designation (DOM-003): the creator designates an
//     EXISTING instance-wide user (default: the creator), who receives the
//     complete domain.FullApplicationGrantScopes set — full application
//     grants but no instance grants.
//   - API-008 on the creation mutation: the ADR-0011 canonical payload
//     hash over the target and body executes through
//     idempotency.Service.DoTx, so the full aggregate and the completed
//     idempotency record commit in one transaction.
//
// # Layering (ADR-0002)
//
// The package depends on internal/domain, internal/authz,
// internal/idempotency, internal/canonical, and the driver-neutral
// internal/storage/contract. It imports no concrete database adapter and
// no HTTP package; the canonical REST endpoint that mounts this service is
// the internal/api/applicationapi package (P2-013). It defines its own
// audit contract port and never imports internal/audit (the dependency
// runs one-directionally from audit to this package, exactly like
// audit/identity.go and the translations package's port).
//
// # Error model
//
// Every failure is an *Error carrying an HTTP status mapping and a stable
// machine-readable code (ADR-0026), so the HTTP layer and the conformance
// suite assert on the same surface. Authorization is evaluated BEFORE the
// idempotency primitive on every call (ADR-0011 section 3 processing
// order), so a marker revocation denies a replay immediately and
// authorization failures are never recorded as idempotency outcomes.
package applications

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// Stable machine-readable error codes (ADR-0026). The HTTP layer maps these
// onto the contract error schema; the conformance suite asserts them
// directly.
const (
	CodePermissionDenied      = "permission_denied"
	CodeApplicationConflict   = "application_conflict"
	CodeUserNotFound          = "user_not_found"
	CodeInvalidArgument       = "invalid_argument"
	CodeLanguageNotInCatalog  = "language_not_in_catalog"
	CodeLocaleUseCatalogEntry = "locale_use_catalog_entry"
	CodeInternalError         = "internal_error"
)

// Error is one service-level failure: an HTTP status mapping, a stable
// machine-readable code, and the wrapped cause.
type Error struct {
	Status int
	Code   string
	Err    error
}

func (e *Error) Error() string {
	return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err)
}

// Unwrap returns the wrapped cause.
func (e *Error) Unwrap() error { return e.Err }

func newError(status int, code string, err error) *Error {
	return &Error{Status: status, Code: code, Err: err}
}

// errPermissionDenied builds the 403 default-deny answer. The reason is the
// engine's machine-readable, non-secret decision reason.
func errPermissionDenied(action authz.Action, reason string) *Error {
	return newError(403, CodePermissionDenied,
		fmt.Errorf("action %q denied (%s)", action, reason))
}

// Actor is the authenticated principal driving one call. Subject is the
// authz engine subject; its String() form ("user:<id>" / "api-key:<id>")
// is exactly the API-008 idempotency subject and the audit actor identity,
// so the three consumers can never disagree about who acted.
type Actor struct {
	Subject authz.Subject
}

// Validate checks the actor subject shape.
func (a Actor) Validate() error {
	if err := a.Subject.Validate(); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("actor: %w", err))
	}
	return nil
}

// LanguageInput is one explicitly requested application language (DOM-003,
// DOM-004): the locale tag and whether it is a custom language (true) or a
// predefined catalog entry (false). The Google Translate mapping is
// catalog-owned and never client-supplied (ADR-0008).
type LanguageInput struct {
	Locale string
	Custom bool
}

// NamespaceInput is one explicitly requested initial namespace (DOM-003,
// DOM-005).
type NamespaceInput struct {
	Slug        string
	DisplayName string
}

// EnvironmentInput is one explicitly requested initial environment
// (DOM-003, DOM-006). Creation never copies values; a new environment
// starts with zero keys and zero value rows.
type EnvironmentInput struct {
	Slug        string
	DisplayName string
}

// CreateApplicationCommand is the full aggregate creation command
// (DOM-003). Every field is explicit: no implicit namespaces,
// environments, sample content, or hidden default stages are created.
type CreateApplicationCommand struct {
	Slug         string
	DisplayName  string
	SourceLocale string
	Languages    []LanguageInput
	// InitialOwnerUserID is the existing instance-wide user who receives
	// the initial Owner membership and full application grants. Empty
	// defaults to the creator (the actor's subject ID, which must be a
	// user subject — API-key subjects never hold instance powers and
	// therefore never reach this command).
	InitialOwnerUserID string
	Namespaces         []NamespaceInput
	Environments       []EnvironmentInput
	IdempotencyKey     string // API-008 ULID
}

// CreateApplicationResult is the service's answer to a creation that
// reached the API-008 primitive and produced a recorded outcome.
//
// # Result versus error
//
// The service mirrors the idempotency primitive's own contract (the same
// convention internal/translations and internal/identity follow): a
// RECORDED outcome — a success OR a known domain failure such as a
// duplicate slug — is returned here with the original Status, the bounded
// non-secret Summary, and the Replayed flag, and a nil error. A recorded
// known-failure is a completed, replayable outcome, so a retry replays it
// rather than re-executing. By contrast, a call REJECTED BEFORE execution
// — input validation, authorization (403), or an idempotency primitive
// rejection (409 payload mismatch, 410 expiry, 400 invalid key, 503
// recovery) — returns a nil result and a non-nil *Error, and is never
// recorded as a domain outcome.
//
// Status, Summary, Code, and Replayed are authoritative on both first
// execution and replay. Code is the stable machine-readable failure code
// for a recorded failure (empty on success). The domain fields
// (Application, InitialOwnerUserID) are populated only on a committed
// first execution; a replay returns the original status and bounded
// summary without re-reading domain state, so those fields are zero on
// replay by design (API-008 replays the original result, never a
// re-execution).
type CreateApplicationResult struct {
	Status   int
	Summary  []byte
	Code     string
	Replayed bool
	// Application is the created application row (committed first
	// execution only; zero on replay).
	Application domain.Application
	// InitialOwnerUserID is the designated initial Owner's user ID
	// (committed first execution only; empty on replay).
	InitialOwnerUserID string
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require (the mutation-result-v1 idempotency block
	// and the idempotent-replay-v1 record/failure blocks need the payload
	// hash, the completion and expiry instants, and the failure retry
	// metadata). It is populated on BOTH first execution and replay from
	// the idempotency primitive's result.
	Record MutationRecordMeta
}

// MutationRecordMeta is the subset of the durable idempotency record that
// the public mutation-result and idempotent-replay envelopes expose. It is
// non-secret: the key text, payload hash, timestamps, and failure retry
// metadata only — never a request/response payload.
type MutationRecordMeta struct {
	IdempotencyKey    string
	PayloadHash       string
	CompletedAt       *time.Time
	ExpiresAt         time.Time
	FailureRetryable  bool
	FailureRetryAfter int
}

// Service is the application-creation application service. The zero value
// is not usable; construct one with NewService.
type Service struct {
	db         domain.DB // pool handle; reads
	rebind     domain.Rebinder
	storeOpts  []domain.StoreOption
	catalog    *domain.LanguageCatalog
	userByIDTx func(ctx context.Context, db domain.DBTX, id string) (domain.ExistingUser, error)
	engine     *authz.Engine
	idem       *idempotency.Service
	audit      AuditRecorder
}

// Config carries the service's injected dependencies as a named struct
// (the same constructor-injection pattern internal/translations
// established).
type Config struct {
	// DB is the pool handle (a *sql.DB or *contract.Handle).
	DB domain.DB
	// Rebind is the backend placeholder rebinder.
	Rebind domain.Rebinder
	// StoreOptions are the domain store options (clock, ID generator)
	// reused when the mutation builds transaction-bound stores inside the
	// idempotency DoTx handler.
	StoreOptions []domain.StoreOption
	// Catalog is the parsed ADR-0008 predefined language catalog, injected
	// into the LanguageStore constructed over the handler transaction.
	Catalog *domain.LanguageCatalog
	// UserByIDTx resolves an existing instance-wide user through the given
	// handle, which may be an ambient *sql.Tx. The composition root
	// implements this over identity.UserStore.ByIDTx. Reading through the
	// ambient transaction (rather than the pool) is load-bearing: a
	// pool-backed read inside the DoTx handler acquires a second pool
	// connection and deadlocks when the pool is exhausted (P2-013 round-1
	// PERF MAJOR-1 — with MaxOpenConns(1) the create blocks until the
	// context deadline and the idempotency key is poisoned).
	UserByIDTx func(ctx context.Context, db domain.DBTX, id string) (domain.ExistingUser, error)
	// Engine is the P2-001 authorization engine.
	Engine *authz.Engine
	// Idempotency is the P2-001 shared API-008 primitive.
	Idempotency *idempotency.Service
	// Audit is the audit contract recorder. Required (P2-013 round-2
	// quality M4): a silent NoopAuditRecorder default would mask a missing
	// durable bridge wiring at the composition root — OPS-004 requires
	// durable audit evidence for every mutation. Callers that genuinely
	// need no audit (tests) must pass NoopAuditRecorder explicitly.
	// Replays never re-emit; only a committed first execution emits.
	Audit AuditRecorder
}

// NewService builds the application-creation service over the injected
// Config. It returns an error on nil required dependencies, which are
// programmer errors surfaced at the composition root.
func NewService(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("applications: NewService requires a database handle")
	}
	if cfg.Rebind == nil {
		return nil, fmt.Errorf("applications: NewService requires a rebinder")
	}
	if cfg.Catalog == nil {
		return nil, fmt.Errorf("applications: NewService requires a language catalog")
	}
	if cfg.UserByIDTx == nil {
		return nil, fmt.Errorf("applications: NewService requires a tx-aware user lookup (UserByIDTx)")
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("applications: NewService requires an authorization engine")
	}
	if cfg.Idempotency == nil {
		return nil, fmt.Errorf("applications: NewService requires an idempotency service")
	}
	if cfg.Audit == nil {
		return nil, fmt.Errorf("applications: NewService requires an audit recorder (pass NoopAuditRecorder explicitly if audit is genuinely unwanted)")
	}
	return &Service{
		db:         cfg.DB,
		rebind:     cfg.Rebind,
		storeOpts:  cfg.StoreOptions,
		catalog:    cfg.Catalog,
		userByIDTx: cfg.UserByIDTx,
		engine:     cfg.Engine,
		idem:       cfg.Idempotency,
		audit:      cfg.Audit,
	}, nil
}

// authorizeInstance runs one instance-scoped engine decision and maps a
// default-deny to the 403 service error. Infrastructure failures surface
// as 500.
func (s *Service) authorizeInstance(ctx context.Context, actor Actor, action authz.Action) error {
	decision, err := s.engine.Authorize(ctx, authz.Request{
		Subject:  actor.Subject,
		Action:   action,
		Instance: true,
	})
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize %q: %w", action, err))
	}
	if !decision.Allowed {
		return errPermissionDenied(action, decision.Reason)
	}
	return nil
}

// mapIdempotencyError converts an idempotency primitive failure onto the
// service error surface, preserving its HTTP status and machine-readable
// code (409 idempotency_payload_mismatch, 410 idempotency_key_expired, 400
// invalid_idempotency_key, 503 idempotency_recovery_required/wait_timeout).
func mapIdempotencyError(err error) error {
	var idemErr *idempotency.Error
	if errors.As(err, &idemErr) {
		return newError(idemErr.Status, idemErr.Code, err)
	}
	return newError(500, CodeInternalError, err)
}
