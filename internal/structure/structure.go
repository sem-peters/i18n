// Package structure implements the application-structure application service
// of implementation plan P2-014 (requirements API-001, API-008, AUTH-003,
// DOM-001, DOM-004, DOM-005, DOM-006): the authorized REST surface for the
// application structure hierarchy — the non-DELETE application, environment,
// namespace, and language endpoints within and across applications.
//
// # Scope
//
// The service composes, by constructor injection:
//
//   - the P1-006 domain.ApplicationStore (application row + approved revision
//     metadata), the P1-007 domain.LanguageStore (ordered locale list +
//     default source), the P1-008 domain.NamespaceStore (namespace set), and
//     the P1-009 domain.EnvironmentStore (linear environment order);
//   - the P2-001 authz.Engine (the AUTH-003 scope matrix), which decides every
//     call — structure.manage for namespace/language management,
//     application.manage for application/environment management (AUTH-005
//     separation);
//   - the P2-001 idempotency.Service (the shared API-008 primitive), which
//     wraps every structure mutation with ULID single-flight, original-status
//     replay, payload-mismatch 409, and expiry 410 — scoped by
//     subject+operation+APPLICATION (the application exists for every
//     structure mutation, unlike P2-013 application creation);
//   - an AuditRecorder contract port (the structure.* action contracts),
//     following the identity, translations, and applications package pattern.
//     Durable emission through the P1-005 AuditAppender is wired by the audit
//     package's StructureBridge, not here.
//
// The service owns:
//
//   - Structure mutations (DOM-004, DOM-005, DOM-006): environment creation,
//     display-name update, and linear reorder; namespace creation and
//     display-name update; language add, reorder, and default-source
//     reassignment; and application display-name update. Every mutation runs
//     inside the shared API-008 idempotency primitive so the domain write and
//     the completed idempotency record commit in ONE transaction.
//   - Structure reads with revision metadata (DOM-011): application list/get,
//     and environment/namespace/language list/get, each carrying the
//     application structure revision. Reads require ANY authorization
//     relationship with the application (engine.HasAnyApplicationAccess) —
//     the navigation shell the SPA/CLI needs — while content access remains
//     separately enforced on the translation endpoints.
//   - The AUTH-003 scope matrix and AUTH-005 separation of powers:
//     structure.manage authorizes namespace/language management;
//     application.manage authorizes application/environment management;
//     holding one never confers the other.
//
// # What this service deliberately does NOT do
//
//   - No structure DELETE or cascade route (P7-006 owns approved resource
//     DELETE activation after the phase gates; the addendum pins P2-014 to
//     non-DELETE endpoints only).
//   - No language display-name update: the production schema carries no
//     per-application language display-name column (ADR-0008), so the OpenAPI
//     updateLanguage operation is held rather than honored with a no-op.
//   - No authorization decision inside the domain stores (they stay internal
//     primitives); enforcement lives here and at the reqscope gates.
//
// # Layering (ADR-0002)
//
// The package depends on internal/domain, internal/authz,
// internal/idempotency, internal/canonical, and the driver-neutral
// internal/storage/contract. It imports no concrete database adapter, no
// driver, and no HTTP package; the canonical REST endpoint that mounts this
// service is the internal/api/structureapi package (P2-014). It defines its
// own audit contract port and never imports internal/audit (the dependency
// runs one-directionally from audit to this package, exactly like
// audit/applications.go and the translations package's port).
//
// # Error model
//
// Every failure is an *Error carrying an HTTP status mapping and a stable
// machine-readable code (ADR-0026), so the HTTP layer and the conformance
// suite assert on the same surface. Authorization is evaluated BEFORE the
// idempotency primitive on every mutation (ADR-0011 section 3 processing
// order), so a grant revocation denies a replay immediately and authorization
// failures are never recorded as idempotency outcomes.
package structure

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
	CodePermissionDenied        = "permission_denied"
	CodeApplicationNotFound     = "application_not_found"
	CodeEnvironmentNotFound     = "environment_not_found"
	CodeNamespaceNotFound       = "namespace_not_found"
	CodeLanguageNotFound        = "language_not_found"
	CodeResourceConflict        = "resource_conflict"
	CodeInvalidArgument         = "invalid_argument"
	CodeLanguageNotInCatalog    = "language_not_in_catalog"
	CodeLocaleUseCatalogEntry   = "locale_use_catalog_entry"
	CodeSourceLanguageProtected = "source_language_protected"
	CodeInternalError           = "internal_error"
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

// errNotFound builds the fixed 404 answer used for both an unknown resource
// and a caller with no authorization relationship to the application
// (AUTH-009 anti-enumeration: the two are indistinguishable on the wire).
func errNotFound(code string, err error) *Error {
	return newError(404, code, err)
}

// Actor is the authenticated principal driving one call. Subject is the
// authz engine subject; its String() form ("user:<id>" / "api-key:<id>") is
// exactly the API-008 idempotency subject and the audit actor identity, so
// the three consumers can never disagree about who acted.
//
// APIKeyApplicationID carries the home application of an API-key subject
// (empty for user subjects). It binds machine credentials to their home
// application for cross-application listings (AUTH-007) and is populated by
// the HTTP layer from the reqscope identity; the service applies the bind
// before any engine read so a foreign machine credential never reaches the
// engine for a foreign application.
type Actor struct {
	Subject             authz.Subject
	APIKeyApplicationID string
}

// Validate checks the actor subject shape.
func (a Actor) Validate() error {
	if err := a.Subject.Validate(); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("actor: %w", err))
	}
	return nil
}

// crossApplication reports whether an API-key actor is bound to a different
// home application than the target (AUTH-007). User subjects are never
// cross-application bound.
func (a Actor) crossApplication(applicationID string) bool {
	return a.APIKeyApplicationID != "" && a.APIKeyApplicationID != applicationID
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

// MutationResult is the service's answer to a structure mutation that
// reached the API-008 primitive and produced a recorded outcome.
//
// # Result versus error
//
// The service mirrors the idempotency primitive's own contract (the same
// convention internal/translations, internal/applications, and
// internal/identity follow): a RECORDED outcome — a success OR a known domain
// failure such as a duplicate slug — is returned here with the original
// Status, the bounded non-secret Summary, and the Replayed flag, and a nil
// error. A recorded known-failure is a completed, replayable outcome, so a
// retry replays it rather than re-executing. By contrast, a call REJECTED
// BEFORE execution — input validation, authorization (403), or an idempotency
// primitive rejection (409 payload mismatch, 410 expiry, 400 invalid key, 503
// recovery) — returns a zero result and a non-nil *Error, and is never
// recorded as a domain outcome.
//
// Status, Summary, Code, and Replayed are authoritative on both first
// execution and replay. Code is the stable machine-readable failure code for
// a recorded failure (empty on success).
type MutationResult struct {
	Status   int
	Summary  []byte
	Code     string
	Replayed bool
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require. It is populated on BOTH first execution and
	// replay from the idempotency primitive's result.
	Record MutationRecordMeta
}

// Service is the application-structure application service. The zero value
// is not usable; construct one with NewService.
type Service struct {
	db        domain.DB // pool handle; reads
	rebind    domain.Rebinder
	storeOpts []domain.StoreOption
	catalog   *domain.LanguageCatalog
	engine    *authz.Engine
	idem      *idempotency.Service
	audit     AuditRecorder
}

// Config carries the service's injected dependencies as a named struct (the
// same constructor-injection pattern internal/translations and
// internal/applications established).
type Config struct {
	// DB is the pool handle (a *sql.DB or *contract.Handle) used for reads.
	DB domain.DB
	// Rebind is the backend placeholder rebinder.
	Rebind domain.Rebinder
	// StoreOptions are the domain store options (clock, ID generator) reused
	// when a mutation builds transaction-bound stores inside the idempotency
	// DoTx handler.
	StoreOptions []domain.StoreOption
	// Catalog is the parsed ADR-0008 predefined language catalog, injected
	// into the LanguageStore constructed over the handler transaction.
	Catalog *domain.LanguageCatalog
	// Engine is the P2-001 authorization engine.
	Engine *authz.Engine
	// Idempotency is the P2-001 shared API-008 primitive.
	Idempotency *idempotency.Service
	// Audit is the audit contract recorder. Required: a silent Noop default
	// would mask a missing durable bridge wiring at the composition root —
	// OPS-004 requires durable audit evidence for every mutation. Callers that
	// genuinely need no audit (tests) must pass NoopAuditRecorder explicitly.
	// Replays never re-emit; only a committed first execution emits.
	Audit AuditRecorder
}

// NewService builds the application-structure service over the injected
// Config. It returns an error on nil required dependencies, which are
// programmer errors surfaced at the composition root.
func NewService(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("structure: NewService requires a database handle")
	}
	if cfg.Rebind == nil {
		return nil, fmt.Errorf("structure: NewService requires a rebinder")
	}
	if cfg.Catalog == nil {
		return nil, fmt.Errorf("structure: NewService requires a language catalog")
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("structure: NewService requires an authorization engine")
	}
	if cfg.Idempotency == nil {
		return nil, fmt.Errorf("structure: NewService requires an idempotency service")
	}
	if cfg.Audit == nil {
		return nil, fmt.Errorf("structure: NewService requires an audit recorder (pass NoopAuditRecorder explicitly if audit is genuinely unwanted)")
	}
	return &Service{
		db:        cfg.DB,
		rebind:    cfg.Rebind,
		storeOpts: cfg.StoreOptions,
		catalog:   cfg.Catalog,
		engine:    cfg.Engine,
		idem:      cfg.Idempotency,
		audit:     cfg.Audit,
	}, nil
}

// authorize runs one application-scoped engine decision for a management
// action and maps a default-deny to the 403 service error. Infrastructure
// failures surface as 500. This is the service's defense-in-depth
// re-authorization: the HTTP layer already gated the request through the
// reqscope enforcer, and this re-check protects non-HTTP callers and catches
// a grant revocation that landed between the gate and the mutation.
func (s *Service) authorize(ctx context.Context, actor Actor, action authz.Action, applicationID string) error {
	decision, err := s.engine.Authorize(ctx, authz.Request{
		Subject:       actor.Subject,
		Action:        action,
		ApplicationID: applicationID,
	})
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize %q: %w", action, err))
	}
	if !decision.Allowed {
		return errPermissionDenied(action, decision.Reason)
	}
	return nil
}

// requireAccess enforces the read-side any-access rule: the caller must hold
// ANY authorization relationship with the application (engine.HasAnyApplicationAccess
// — the instance-administrator marker or at least one parseable grant scope).
// A caller with no relationship receives the fixed 404 resource_not_found,
// indistinguishable from a missing application (AUTH-009 anti-enumeration).
// The cross-application API-key bind is applied BEFORE the engine read so a
// foreign machine credential never reaches the engine for a foreign
// application.
func (s *Service) requireAccess(ctx context.Context, actor Actor, application domain.Application) error {
	if actor.crossApplication(application.ID) {
		return errNotFound(CodeApplicationNotFound,
			fmt.Errorf("application %q", application.Slug))
	}
	access, err := s.engine.HasAnyApplicationAccess(ctx, application.ID, actor.Subject)
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("read application access: %w", err))
	}
	if !access {
		return errNotFound(CodeApplicationNotFound,
			fmt.Errorf("application %q", application.Slug))
	}
	return nil
}

// mapIdempotencyError converts an idempotency primitive failure onto the
// service error surface, preserving its HTTP status and machine-readable code
// (409 idempotency_payload_mismatch, 410 idempotency_key_expired, 400
// invalid_idempotency_key, 503 idempotency_recovery_required/wait_timeout).
func mapIdempotencyError(err error) error {
	var idemErr *idempotency.Error
	if errors.As(err, &idemErr) {
		return newError(idemErr.Status, idemErr.Code, err)
	}
	return newError(500, CodeInternalError, err)
}

// classifyDomainError maps a domain sentinel raised inside a mutation onto a
// recorded known-failure outcome (status, code, known=true) or an
// infrastructure failure (known=false). The no-content-write invariant from
// internal/translations applies unchanged: a known-failure outcome is
// returned with a NIL handler error, so DoTx COMMITs the ambient transaction
// (the completed idempotency record included), which is only honest when the
// failing store call made no content or revision write. Every sentinel mapped
// here is raised by the domain stores BEFORE any content write (the
// revision-row lock / require-* guards / input validation / duplicate
// pre-checks).
func classifyDomainError(err error) (status int, code string, known bool) {
	switch {
	case errors.Is(err, domain.ErrApplicationNotFound):
		return 404, CodeApplicationNotFound, true
	case errors.Is(err, domain.ErrEnvironmentNotFound):
		return 404, CodeEnvironmentNotFound, true
	case errors.Is(err, domain.ErrNamespaceNotFound):
		return 404, CodeNamespaceNotFound, true
	case errors.Is(err, domain.ErrLanguageNotFound):
		return 404, CodeLanguageNotFound, true
	case errors.Is(err, domain.ErrDuplicateEnvironmentSlug),
		errors.Is(err, domain.ErrDuplicateNamespaceSlug),
		errors.Is(err, domain.ErrDuplicateLanguage),
		errors.Is(err, domain.ErrDuplicateApplicationSlug):
		return 409, CodeResourceConflict, true
	case errors.Is(err, domain.ErrSourceLanguageProtected):
		return 409, CodeSourceLanguageProtected, true
	case errors.Is(err, domain.ErrLanguageNotInCatalog):
		return 400, CodeLanguageNotInCatalog, true
	case errors.Is(err, domain.ErrLocaleUseCatalogEntry):
		return 400, CodeLocaleUseCatalogEntry, true
	case errors.Is(err, domain.ErrInvalidSlug),
		errors.Is(err, domain.ErrInvalidDisplayName),
		errors.Is(err, domain.ErrInvalidLocale),
		errors.Is(err, domain.ErrInvalidDescriptor),
		errors.Is(err, domain.ErrNoLanguages):
		return 400, CodeInvalidArgument, true
	case errors.Is(err, domain.ErrStorageUnavailable):
		// Infrastructure failure with a truthful 503 status at the service
		// level (ADR-0026 D2). known=false either way — the transaction rolls
		// back and follows idempotency recovery — and the HTTP layer maps the
		// wrapped sentinel chain to 503 database_unavailable with Retry-After.
		return 503, CodeInternalError, false
	default:
		// Every other infrastructure failure: not a recorded outcome, so the
		// transaction rolls back and follows idempotency recovery.
		return 500, CodeInternalError, false
	}
}
