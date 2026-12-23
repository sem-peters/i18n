// Package access implements the application access-administration service
// (implementation plan P2-002; requirements AUTH-004 and API-008): custom
// named roles bundling scoped grants, user role assignments, direct user
// grants, and the Viewer/Translator/Maintainer/Owner creation templates.
//
// # Scope
//
// The package owns the idempotent public mutation surface for application
// access data. Every mutation method builds the ADR-0011 canonical payload
// envelope for its operation and executes the domain mutation through the
// shared P2-001 idempotency primitive (internal/idempotency) with ULID
// single-flight, payload-mismatch 409, original-status replay, and expiry
// 410 — the exact contract every later public REST mutation reuses. Domain
// writes and the completed idempotency record commit in ONE transaction
// (idempotency.Service.DoTx, ADR-0011 section 4), so a mutation never
// commits without its replay record.
//
// The package deliberately does NOT implement: caller authorization (the
// HTTP layer authorizes access.manage through the P2-001 engine before
// calling these methods; delegation safeguards and last-owner protection
// belong to P2-003), any HTTP route mounting (P2-014), API-key subjects
// (P2-004), membership orchestration (P2-003/P2-013), or durable audit
// emission itself (events go through the access.AuditAppender port, which the
// audit package's AccessBridge integrates with the durable appender —
// P2-003/P2-004). The service is the mutation
// surface public endpoints mount; it is not itself an HTTP handler.
//
// # Design notes
//
//   - Request-shape validation (caller subject, application slug, role slug,
//     user ID, display name, scope string shape AND the ADR-0028 vocabulary
//     level rules, template name) runs BEFORE the idempotency flow, matching
//     the ADR-0011 processing order (schema validation precedes the scoped
//     lookup): a malformed request is a 400 validation_failed and never
//     creates a record, so it never burns a ULID key. Every request-shape
//     rejection has exactly one shape: *ValidationError (F1).
//   - Domain-state outcomes (missing application/role/user, duplicate rows)
//     are recorded known-failure outcomes inside the handler, so a retry
//     replays the original status instead of repeating the failure.
//   - Scope vocabulary enforcement lives here, not in the domain stores:
//     ADR-0028 requires grant issuance to reject mis-leveled forms (for
//     example env:prod:access.manage), and ADR-0002 keeps the domain
//     package from importing internal/authz.
//   - After a committed mutation the service invalidates the engine's
//     decision-input cache (AUTH-002): target-subject invalidation for
//     assignment/direct-grant changes, whole-application invalidation for
//     role definition changes that affect every assignee. Replays and
//     recorded failures change nothing and invalidate nothing.
//   - Result summaries are precomputed before the idempotency flow (all
//     summary fields derive from validated request data), so handler
//     execution contains no fallible summary construction (quality m8).
//
// # Operations and routes (ADR-0031 §7)
//
// The nine operations are pinned in the operations registry below: exact
// OpenAPI operationIds (ADR-0010), HTTP methods, and route templates
// following the contract's conventions — every mutation is path-identified
// and no DELETE carries a request body (RFC 9110 §9.3.5 gives DELETE bodies
// no defined semantics; the six existing contract DELETEs are all
// path-identified with requestBody false). Grant scopes are path-safe
// (':' and '.' are valid pchar), so grant mutations identify the scope in
// the path. These shapes are the proposed contract for P2-014 to ratify
// into api/openapi/v1/openapi.json; the registry test pins them against
// drift. Status codes: POST collection creation returns 201; every
// path-identified PUT/PATCH/DELETE mutation returns 200 with its result
// summary (ux minor 5 decision, ADR-0031 §7).
//
// # Dependencies
//
// The package depends on the standard library, internal/authz (subject and
// scope vocabulary plus the engine invalidated after mutations),
// internal/canonical (CJSONv1 payload hashing and summaries),
// internal/domain (the P1-006/P2-002 stores, constructed over the handler's
// transaction), and internal/idempotency (the P2-001 primitive). Every
// dependency (clock) is constructor-injected; the domain stores are built
// over the ambient handler transaction so the mutation and its completed
// idempotency record commit atomically on both backends (ARC-003).
package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// Operation names are the exact OpenAPI operationIds (ADR-0010) the future
// HTTP endpoints mount; they are part of the API-008 uniqueness scope and
// the canonical payload envelope.
const (
	OperationCreateRole            = "createRole"
	OperationDeleteRole            = "deleteRole"
	OperationUpdateRoleDisplayName = "updateRoleDisplayName"
	OperationAddRoleGrant          = "addRoleGrant"
	OperationRemoveRoleGrant       = "removeRoleGrant"
	OperationAssignRole            = "assignRole"
	OperationUnassignRole          = "unassignRole"
	OperationGrantDirect           = "grantDirect"
	OperationRevokeDirect          = "revokeDirect"
)

// operation pins one access mutation's OpenAPI operationId, HTTP method,
// route template, and canonical body fields (ADR-0010 conventions; proposed
// contract shapes ratified in ADR-0031 §7 for P2-014). bodyFields lists the
// allowed canonical body field names; empty means the operation carries no
// request body — which every DELETE must satisfy (RFC 9110 §9.3.5 gives
// DELETE bodies no defined semantics, and the six existing contract DELETEs
// are all path-identified with requestBody false). buildRequest enforces the
// body shape at runtime and TestOperationRegistry pins the registry against
// drift.
type operation struct {
	id         string
	method     string
	route      string
	bodyFields []string
}

// operations is the pinned registry of the nine access mutations. Route
// templates use the matched OpenAPI route template form (never
// client-supplied strings) hashed into the ADR-0011 envelope target; every
// mutation is path-identified — grant scopes are path-safe (':' and '.' are
// valid pchar), so grant mutations identify the scope in the path rather
// than in a body.
var operations = map[string]operation{
	OperationCreateRole:            {OperationCreateRole, "POST", "/v1/applications/{applicationSlug}/roles", []string{"slug", "displayName", "template"}},
	OperationDeleteRole:            {OperationDeleteRole, "DELETE", "/v1/applications/{applicationSlug}/roles/{roleSlug}", nil},
	OperationUpdateRoleDisplayName: {OperationUpdateRoleDisplayName, "PATCH", "/v1/applications/{applicationSlug}/roles/{roleSlug}", []string{"displayName"}},
	OperationAddRoleGrant:          {OperationAddRoleGrant, "PUT", "/v1/applications/{applicationSlug}/roles/{roleSlug}/grants/{scope}", nil},
	OperationRemoveRoleGrant:       {OperationRemoveRoleGrant, "DELETE", "/v1/applications/{applicationSlug}/roles/{roleSlug}/grants/{scope}", nil},
	OperationAssignRole:            {OperationAssignRole, "PUT", "/v1/applications/{applicationSlug}/users/{userId}/roles/{roleSlug}", nil},
	OperationUnassignRole:          {OperationUnassignRole, "DELETE", "/v1/applications/{applicationSlug}/users/{userId}/roles/{roleSlug}", nil},
	OperationGrantDirect:           {OperationGrantDirect, "PUT", "/v1/applications/{applicationSlug}/users/{userId}/grants/{scope}", nil},
	OperationRevokeDirect:          {OperationRevokeDirect, "DELETE", "/v1/applications/{applicationSlug}/users/{userId}/grants/{scope}", nil},
}

// Operation is the exported, read-only description of one access mutation's
// contract shape: its OpenAPI operationId, HTTP method, route template, and
// canonical body field names. It mirrors the unexported operation registry
// entry for consumers outside this package.
type Operation struct {
	ID         string
	Method     string
	Route      string
	BodyFields []string
}

// Operations returns a snapshot of the pinned operation registry for
// composition roots (P2-014) to mount routes and to ratify into the OpenAPI
// contract (P2-002 R2, ux minor 2: the registry was previously unexported,
// so no other package could consume it). The returned slice is sorted by
// operation ID for deterministic output, and both the slice and each
// BodyFields slice are copies — mutating the result never affects the
// registry the service hashes into ADR-0011 envelopes.
func Operations() []Operation {
	ids := make([]string, 0, len(operations))
	for id := range operations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	snapshot := make([]Operation, 0, len(ids))
	for _, id := range ids {
		op := operations[id]
		snapshot = append(snapshot, Operation{
			ID:         op.id,
			Method:     op.method,
			Route:      op.route,
			BodyFields: append([]string(nil), op.bodyFields...),
		})
	}
	return snapshot
}

// routePlaceholderPattern matches one {name} path placeholder in a route
// template. Placeholder names follow the ADR-0011 envelope path-parameter
// grammar ([a-z][A-Za-z0-9]*), the same grammar the idempotency package
// enforces on envelope path keys.
var routePlaceholderPattern = regexp.MustCompile(`\{([a-z][A-Za-z0-9]*)\}`)

// operationShape is the derived O(1) lookup data for one operation, computed
// once at package init from the pinned registry so the derived data can never
// drift from the registry it derives from.
type operationShape struct {
	bodyFields map[string]struct{} // allowed canonical body field names
	pathParams map[string]struct{} // {placeholder} names parsed from the route
}

// operationShapes derives each operation's body-field set and route
// path-parameter set from the registry. buildRequest uses these for O(1)
// body-field lookup (P2-002 R2, quality minor 3: the former nested loop was
// O(body x bodyFields)) and to cross-check that a call site's envelope path
// map keys exactly match the route's {placeholders} (P2-002 R2, coherence
// M1: a mismatched path map would otherwise hash a wrong envelope target
// without any error).
var operationShapes = deriveOperationShapes(operations)

// deriveOperationShapes computes each operation's body-field set and route
// path-parameter set from one registry. It is a function (not a one-off
// closure) so a second registry — the P2-004 API-key operations in
// apikeys.go — derives its shapes through the identical code path and the two
// registries can never drift on envelope construction.
func deriveOperationShapes(ops map[string]operation) map[string]operationShape {
	shapes := make(map[string]operationShape, len(ops))
	for id, op := range ops {
		bodyFields := make(map[string]struct{}, len(op.bodyFields))
		for _, field := range op.bodyFields {
			bodyFields[field] = struct{}{}
		}
		pathParams := make(map[string]struct{})
		for _, match := range routePlaceholderPattern.FindAllStringSubmatch(op.route, -1) {
			pathParams[match[1]] = struct{}{}
		}
		shapes[id] = operationShape{bodyFields: bodyFields, pathParams: pathParams}
	}
	return shapes
}

// Resource types used in the closed non-secret result summaries.
const (
	resourceTypeRole           = "role"
	resourceTypeRoleGrant      = "role-grant"
	resourceTypeRoleAssignment = "role-assignment"
	resourceTypeGrant          = "grant"
)

// Error codes come from the closed registry docs/contract/error-codes-v1.json;
// this package adds no new codes. All three codes the access package emits —
// the two recorded domain outcomes and the non-recorded 403 delegation
// rejection — are consolidated here (P2-003 round-1 review, quality minor 5).
const (
	codeResourceNotFound = "resource_not_found"
	codeResourceConflict = "resource_conflict"
	// codePermissionDenied is the closed-registry 403 code for a caller who
	// lacks access.manage on the target application (AUTH-006).
	codePermissionDenied = "permission_denied"
)

// ErrInvalidUserID marks a malformed target user ID in a mutation request.
// It is a request-shape sentinel, deliberately distinct from
// domain.ErrUserNotFound (a well-formed ID that matches no existing user):
// conflating them would misreport a malformed request as a missing resource
// (P2-002 review, spec minor 2).
var ErrInvalidUserID = errors.New("access: invalid user id")

// ErrInvalidAPIKeyID marks a malformed target API-key ID in a mutation
// request. It is a request-shape sentinel, deliberately distinct from
// domain.ErrAPIKeyNotFound (a well-formed ID that matches no existing key):
// conflating them would misreport a malformed request as a missing resource
// (P2-004 round-1, spec minor 2). It mirrors ErrInvalidUserID for the
// API-key subject kind.
var ErrInvalidAPIKeyID = errors.New("access: invalid api key id")

// ValidationError is the single request-shape rejection shape (400
// validation_failed in the registry). Every pre-idempotency rejection —
// caller subject, slug, user ID, display name, scope, template, and
// envelope construction — is wrapped in this one type so callers classify
// it uniformly with errors.As (P2-002 review, F1). Unwrap exposes the
// causing sentinel (domain.ErrInvalidSlug, authz.ErrInvalidScope,
// ErrInvalidUserID, ...) for errors.Is classification.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string {
	return "access: request validation failed: " + e.Err.Error()
}
func (e *ValidationError) Unwrap() error { return e.Err }

// validationf builds a ValidationError around the causing sentinel.
func validationf(err error) error { return &ValidationError{Err: err} }

// sortedStringKeys returns the sorted keys of a string map, for deterministic
// error messages (map iteration order is deliberately unspecified).
func sortedStringKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateUserID validates one target user ID's request shape: the same
// grammar as an authz subject ID ([A-Za-z0-9_-]{1,128}), so a validated ID
// is always usable both as an engine subject and as an ADR-0011 envelope
// path parameter (1-255 bytes of UTF-8).
func validateUserID(userID string) error {
	if userID == "" {
		return validationf(fmt.Errorf("%w: must not be empty", ErrInvalidUserID))
	}
	if len(userID) > 128 {
		return validationf(fmt.Errorf("%w: length %d exceeds 128 bytes", ErrInvalidUserID, len(userID)))
	}
	for _, ch := range userID {
		if !('a' <= ch && ch <= 'z') && !('A' <= ch && ch <= 'Z') && !('0' <= ch && ch <= '9') && ch != '_' && ch != '-' {
			return validationf(fmt.Errorf("%w: character %q", ErrInvalidUserID, ch))
		}
	}
	return nil
}

// validateScopeShape validates one scope string at issuance: the storage
// shape (domain.ValidateScope) and the ADR-0028 vocabulary level rules
// (authz.ParseGrantScope), which reject mis-leveled forms such as
// env:prod:access.manage or ns-scoped management capabilities.
func validateScopeShape(scope domain.Scope) error {
	if err := domain.ValidateScope(scope); err != nil {
		return validationf(err)
	}
	if _, err := authz.ParseGrantScope(string(scope)); err != nil {
		return validationf(err)
	}
	return nil
}

// Service is the idempotent application access-mutation service. The zero
// value is not usable; construct one with NewService.
//
// SINGLE-MOUNT CONSTRAINT (P2-003 round-1 review, quality minor 7): this is
// the UNGUARDED internal mutation surface — it performs no caller
// authorization, no same-application binding, no last-owner protection, and
// no audit append. Those safeguards live on DelegationService
// (internal/access/delegation.go), the safeguarded public surface over the
// same nine mutations. Only DelegationService may be mounted on a public
// route (P2-014); mounting this Service publicly would bypass every P2-003
// safeguard. This type remains exported for the P2-002 unit tests and for
// trusted internal composition, and the two surfaces share operation IDs, so
// exactly one of them may be mounted per installation.
type Service struct {
	idem   *idempotency.Service
	engine *authz.Engine
	rebind domain.Rebinder
	users  domain.ExistingUserLookup
	now    func() time.Time
}

// Option customizes a Service.
type Option func(*Service)

// WithClock overrides the time source passed to the domain stores
// constructed inside mutation handlers (tests).
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// NewService builds the service over the shared idempotency primitive and
// the authorization engine whose decision-input cache mutations
// invalidate. rebind adapts placeholders to the backend and users is the
// identity-agnostic existing-user lookup port, both forwarded to the domain
// stores constructed over each handler transaction. It panics on nil
// required dependencies, which are programmer errors.
func NewService(idem *idempotency.Service, engine *authz.Engine, rebind domain.Rebinder, users domain.ExistingUserLookup, options ...Option) *Service {
	if idem == nil {
		panic("access: NewService requires an idempotency service")
	}
	if engine == nil {
		panic("access: NewService requires an authorization engine")
	}
	if rebind == nil {
		panic("access: NewService requires a rebinder")
	}
	if users == nil {
		panic("access: NewService requires an existing-user lookup port")
	}
	s := &Service{
		idem:   idem,
		engine: engine,
		rebind: rebind,
		users:  users,
		now:    func() time.Time { return time.Now().UTC() },
	}
	for _, option := range options {
		if option != nil {
			option(s)
		}
	}
	return s
}

// stores bundles the domain stores constructed over one handler
// transaction, so the mutation and its completed idempotency record commit
// atomically (ADR-0011 section 4).
type stores struct {
	applications *domain.ApplicationStore
	roles        *domain.RoleStore
	grants       *domain.GrantStore
}

// storesOver builds the domain stores over the ambient handler transaction.
func (s *Service) storesOver(tx *sql.Tx) stores {
	options := []domain.StoreOption{domain.WithClock(s.now)}
	return stores{
		applications: domain.NewApplicationStore(tx, s.rebind, options...),
		roles:        domain.NewRoleStore(tx, s.rebind, s.users, options...),
		grants:       domain.NewGrantStore(tx, s.rebind, s.users, options...),
	}
}

// buildRequest constructs the API-008 request for one mutation: the
// (subject, operation, application) uniqueness scope, the strict ULID key,
// and the canonical payload hash over the ADR-0011 envelope.
//
// The caller subject and the application slug are validated here (F1b: the
// slug is a path parameter of every operation and is validated exactly like
// every other). All other envelope inputs are pre-validated by the calling
// method before buildRequest runs (F1c), so HashEnvelope cannot fail on
// caller data; any residual construction failure is still wrapped in the
// single *ValidationError shape rather than returned raw (F1a) — it would
// otherwise surface as a 500 instead of a 400. body == nil selects the
// no-body representation; otherwise body must be a canonical-marshalable
// map of already-validated strings. Errors from idempotency.NewRequest
// (invalid ULID key, invalid scope) are proper *idempotency.Error contract
// errors with their own 400 mapping and propagate unchanged.
//
// buildRequest is a package-level function (P2-003): it holds no Service
// state, so the P2-002 mutation surface and the P2-003 safeguarded
// delegation surface share one envelope construction and can never drift
// apart on the API-008 uniqueness scope or payload hash.
func buildRequest(caller authz.Subject, op operation, applicationSlug, keyText string, path map[string]string, body map[string]any) (idempotency.Request, error) {
	shape, ok := operationShapes[op.id]
	if !ok {
		return idempotency.Request{}, validationf(fmt.Errorf("operation %s is not registered", op.id))
	}
	return buildRequestWithShape(caller, op, shape, applicationSlug, keyText, path, body)
}

// buildRequestWithShape is the shared envelope-construction core behind
// buildRequest and the P2-004 API-key request builder (apikeys.go). It takes
// the operation's derived shape explicitly so each registry's operations are
// validated against their own route templates while the API-008 uniqueness
// scope, the ADR-0011 envelope, and the canonical payload hash are constructed
// by exactly one code path (P2-003: the surfaces "share one envelope
// construction and can never drift apart").
func buildRequestWithShape(caller authz.Subject, op operation, shape operationShape, applicationSlug, keyText string, path map[string]string, body map[string]any) (idempotency.Request, error) {
	if err := caller.Validate(); err != nil {
		return idempotency.Request{}, validationf(err)
	}
	if err := domain.ValidateSlug(applicationSlug); err != nil {
		return idempotency.Request{}, validationf(err)
	}
	applicationScope := "application:" + applicationSlug
	// Cross-check the envelope path map against the route's {placeholders}
	// (P2-002 R2, coherence M1): the keys must match exactly, so a call site
	// that builds a wrong path map is rejected here instead of silently
	// hashing a wrong envelope target. This is a programming-error guard, not
	// caller-data validation.
	if len(path) != len(shape.pathParams) {
		return idempotency.Request{}, validationf(fmt.Errorf("operation %s envelope path keys %v do not match route %q", op.id, sortedStringKeys(path), op.route))
	}
	for name := range path {
		if _, ok := shape.pathParams[name]; !ok {
			return idempotency.Request{}, validationf(fmt.Errorf("operation %s envelope path key %q is not a placeholder in route %q", op.id, name, op.route))
		}
	}
	var bodyRepr idempotency.Body
	if len(shape.bodyFields) == 0 && body != nil {
		// A no-body operation (every DELETE) received a body: a programming
		// error at the call site, rejected before the idempotency flow.
		return idempotency.Request{}, validationf(fmt.Errorf("operation %s carries no request body", op.id))
	}
	// O(1) set lookup per body field (P2-002 R2, quality minor 3: the former
	// nested loop over op.bodyFields was O(body x bodyFields)).
	for field := range body {
		if _, ok := shape.bodyFields[field]; !ok {
			return idempotency.Request{}, validationf(fmt.Errorf("operation %s has no body field %q", op.id, field))
		}
	}
	if body == nil {
		bodyRepr = idempotency.NoBody()
	} else {
		raw, err := canonical.Marshal(body)
		if err != nil {
			return idempotency.Request{}, validationf(fmt.Errorf("canonical body: %w", err))
		}
		bodyRepr = idempotency.Body{
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: canonical.SHA256(raw),
		}
	}
	hash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        op.id,
		ApplicationScope: applicationScope,
		Target:           idempotency.Target{Method: op.method, Route: op.route, Path: path},
		Body:             bodyRepr,
	})
	if err != nil {
		return idempotency.Request{}, validationf(err)
	}
	return idempotency.NewRequest(idempotency.Scope{
		Subject:          caller.String(),
		Operation:        op.id,
		ApplicationScope: applicationScope,
	}, keyText, hash)
}

// summary builds one bounded non-secret canonical result summary over the
// closed idempotent-replay-v1 field set. It returns an error instead of
// panicking (P2-002 review, quality m8); because every field derives from
// already-validated request data, construction cannot fail on caller input,
// and methods precompute all summaries before the idempotency flow.
func summary(resourceType, resourceID, state string) ([]byte, error) {
	return canonical.Marshal(map[string]any{
		"resourceType": resourceType,
		"resourceId":   resourceID,
		"state":        state,
	})
}

// outcomes bundles the precomputed canonical summaries for one mutation's
// possible recorded results, built before the idempotency flow so handler
// execution contains no fallible summary construction (quality m8).
type outcomes struct {
	ok       []byte // the success summary (state is operation-specific)
	notFound []byte // the recorded 404 summary
	conflict []byte // the recorded 409 summary
}

// buildOutcomes precomputes the three summaries one mutation can record.
func buildOutcomes(resourceType, resourceID, okState string) (outcomes, error) {
	ok, err := summary(resourceType, resourceID, okState)
	if err != nil {
		return outcomes{}, fmt.Errorf("access: summary: %w", err)
	}
	notFound, err := summary(resourceType, resourceID, "not_found")
	if err != nil {
		return outcomes{}, fmt.Errorf("access: summary: %w", err)
	}
	conflict, err := summary(resourceType, resourceID, "conflict")
	if err != nil {
		return outcomes{}, fmt.Errorf("access: summary: %w", err)
	}
	return outcomes{ok: ok, notFound: notFound, conflict: conflict}, nil
}

// notFoundOutcome builds the recorded 404 known-failure outcome.
func (o outcomes) notFoundOutcome() idempotency.Outcome {
	return idempotency.Outcome{
		Status:  404,
		Summary: o.notFound,
		Failure: &idempotency.Failure{Code: codeResourceNotFound, Retryable: false},
	}
}

// resolveApplication reads the application row inside the handler
// transaction, mapping a missing application to the precomputed recorded
// 404 outcome.
func resolveApplication(ctx context.Context, st stores, applicationSlug string, oc outcomes) (domain.Application, *idempotency.Outcome, error) {
	application, err := st.applications.BySlug(ctx, applicationSlug)
	if err == nil {
		return application, nil, nil
	}
	if errors.Is(err, domain.ErrApplicationNotFound) {
		outcome := oc.notFoundOutcome()
		return domain.Application{}, &outcome, nil
	}
	return domain.Application{}, nil, err
}

// mapMutationError classifies a domain sentinel from a mutation into a
// recorded known-failure outcome over the precomputed summaries. It returns
// nil when err is not a known domain sentinel, in which case the caller
// propagates err (rolling the transaction back and following recovery) —
// infrastructure failures are never recorded as domain outcomes. The
// handler must only return a recorded failure when the transaction carries
// no domain writes (ADR-0011 section 4); every mutation path validates and
// resolves before its first write, so domain sentinels always satisfy that
// rule.
func mapMutationError(err error, oc outcomes) *idempotency.Outcome {
	var outcome idempotency.Outcome
	switch {
	case errors.Is(err, domain.ErrApplicationNotFound),
		errors.Is(err, domain.ErrUserNotFound),
		errors.Is(err, domain.ErrRoleNotFound),
		errors.Is(err, domain.ErrRoleGrantNotFound),
		errors.Is(err, domain.ErrRoleAssignmentNotFound),
		errors.Is(err, domain.ErrGrantNotFound):
		outcome = oc.notFoundOutcome()
	case errors.Is(err, domain.ErrDuplicateRoleSlug),
		errors.Is(err, domain.ErrDuplicateRoleGrant),
		errors.Is(err, domain.ErrDuplicateRoleAssignment),
		errors.Is(err, domain.ErrDuplicateGrant):
		outcome = idempotency.Outcome{
			Status:  409,
			Summary: oc.conflict,
			Failure: &idempotency.Failure{Code: codeResourceConflict, Retryable: false},
		}
	default:
		return nil
	}
	return &outcome
}

// execute runs one idempotent access mutation end to end: request
// construction, result-summary construction, single-flight execution through
// the shared API-008 primitive, and post-commit cache invalidation. run
// performs the domain mutation inside the handler transaction and returns its
// error; the executor maps domain sentinels to recorded outcomes via the
// summaries built from resourceType/resourceID/okState. invalidate, when
// non-nil, runs after a committed, non-replayed success with the resolved
// application ID (subject-targeted invalidations ignore it and capture their
// target user ID instead). Request-shape validation happens in the calling
// method BEFORE execute, so a malformed request never reaches the idempotency
// flow.
//
// Summary construction is centralized here (P2-002 R2, ux minor 3) so its
// error is wrapped once, with the operation context, instead of escaping
// unwrapped from nine separate call sites. A summary-construction failure is
// a server-side programming error (every field derives from
// already-validated request data), never a caller rejection, so it is wrapped
// as a plain contextual error and is never mistaken for a ValidationError.
func (s *Service) execute(ctx context.Context, caller authz.Subject, op operation, applicationSlug, keyText string, path map[string]string, body map[string]any, resourceType, resourceID, okState string, okStatus int, run func(txCtx context.Context, st stores, applicationID string) error, invalidate func(applicationID string)) (idempotency.Result, error) {
	request, err := buildRequest(caller, op, applicationSlug, keyText, path, body)
	if err != nil {
		return idempotency.Result{}, err
	}
	oc, err := buildOutcomes(resourceType, resourceID, okState)
	if err != nil {
		return idempotency.Result{}, fmt.Errorf("access: %s: %w", op.id, err)
	}
	var applicationID string
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		st := s.storesOver(tx)
		application, failure, err := resolveApplication(txCtx, st, applicationSlug, oc)
		if err != nil || failure != nil {
			if failure != nil {
				return *failure, nil
			}
			return idempotency.Outcome{}, err
		}
		applicationID = application.ID
		if err := run(txCtx, st, application.ID); err != nil {
			if outcome := mapMutationError(err, oc); outcome != nil {
				return *outcome, nil
			}
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{Status: okStatus, Summary: oc.ok}, nil
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	if !result.Replayed && result.Status < 400 && invalidate != nil && applicationID != "" {
		invalidate(applicationID)
	}
	return result, nil
}

// invalidateSubject drops the cached decision inputs of one user subject
// after a committed assignment or direct-grant mutation (AUTH-002).
func (s *Service) invalidateSubject(userID string) {
	s.engine.InvalidateSubject(authz.Subject{Kind: authz.SubjectUser, ID: userID})
}

// invalidateApplication drops every cached grant set for the application
// after a committed role-definition mutation (AUTH-002).
func (s *Service) invalidateApplication(applicationID string) {
	s.engine.InvalidateApplication(applicationID)
}

// CreateRole creates one application role, optionally stamped from a
// Viewer/Translator/Maintainer/Owner creation template (AUTH-004). An empty
// template creates a role with no bundled grants. Templates are
// creation-time defaults, not restrictions: the role is ordinary mutable
// data afterwards. Success returns 201 (POST collection creation; ADR-0031
// §7). A duplicate slug records a 409 resource_conflict outcome; a missing
// application records 404 resource_not_found. Creation changes no existing
// subject's effective grants, so no cache invalidation is needed.
func (s *Service) CreateRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, slug, displayName, template string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(slug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := domain.ValidateDisplayName(displayName); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	var parsedTemplate domain.RoleTemplate
	if template != "" {
		parsed, err := domain.ParseRoleTemplate(template)
		if err != nil {
			return idempotency.Result{}, validationf(err)
		}
		parsedTemplate = parsed
	}
	resourceID := applicationSlug + "/" + slug
	body := map[string]any{"slug": slug, "displayName": displayName}
	if template != "" {
		body["template"] = template
	}
	return s.execute(ctx, caller, operations[OperationCreateRole], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug}, body,
		resourceTypeRole, resourceID, "created", 201,
		func(txCtx context.Context, st stores, applicationID string) error {
			if template != "" {
				_, err := st.roles.CreateFromTemplate(txCtx, applicationID, slug, displayName, parsedTemplate)
				return err
			}
			_, err := st.roles.Create(txCtx, applicationID, slug, displayName)
			return err
		}, nil)
}

// DeleteRole deletes one role; the composite foreign keys cascade the
// deletion to its grants and assignments, revoking it from every assignee
// immediately. A missing role or application records a 404 outcome.
func (s *Service) DeleteRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	resourceID := applicationSlug + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationDeleteRole], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug}, nil,
		resourceTypeRole, resourceID, "deleted", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.Delete(txCtx, applicationID, roleSlug)
		}, s.invalidateApplication)
}

// UpdateRoleDisplayName updates the mutable display name of one role.
// Slugs are immutable in v1 (DOM-002); there is deliberately no slug-update
// operation. A display-name change alters no effective grants, so no cache
// invalidation is needed.
func (s *Service) UpdateRoleDisplayName(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug, displayName string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := domain.ValidateDisplayName(displayName); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	resourceID := applicationSlug + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationUpdateRoleDisplayName], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug},
		map[string]any{"displayName": displayName},
		resourceTypeRole, resourceID, "updated", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.UpdateDisplayName(txCtx, applicationID, roleSlug, displayName)
			return err
		}, nil)
}

// AddRoleGrant bundles one scoped grant into an existing role; every
// assignee gains the scope immediately through the engine's allow union.
// The scope must satisfy the ADR-0028 vocabulary level rules and is
// identified in the request path (ADR-0031 §7). A duplicate grant records a
// 409 outcome; a missing role or application records 404.
func (s *Service) AddRoleGrant(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string, scope domain.Scope) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationAddRoleGrant], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug, "scope": string(scope)}, nil,
		resourceTypeRoleGrant, resourceID, "granted", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.AddGrant(txCtx, applicationID, roleSlug, scope)
			return err
		}, s.invalidateApplication)
}

// RemoveRoleGrant removes one scoped grant from a role; every assignee
// loses the scope immediately unless another grant or role covers it
// (AUTH-002 allow union). The scope is identified in the request path; the
// DELETE carries no body (ADR-0031 §7). A missing grant, role, or
// application records a 404 outcome.
func (s *Service) RemoveRoleGrant(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string, scope domain.Scope) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationRemoveRoleGrant], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug, "scope": string(scope)}, nil,
		resourceTypeRoleGrant, resourceID, "revoked", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.RemoveGrant(txCtx, applicationID, roleSlug, scope)
		}, s.invalidateApplication)
}

// AssignRole assigns one existing role to one existing user; the user gains
// the role's scopes immediately through the engine's allow union. A
// duplicate assignment records a 409 outcome; a missing role, user, or
// application records 404.
func (s *Service) AssignRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + userID + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationAssignRole], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "userId": userID, "roleSlug": roleSlug}, nil,
		resourceTypeRoleAssignment, resourceID, "assigned", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.Assign(txCtx, applicationID, userID, roleSlug)
			return err
		}, func(string) { s.invalidateSubject(userID) })
}

// UnassignRole removes one role assignment; the user loses the role's
// scopes immediately unless another grant or role covers them. A missing
// assignment records a 404 outcome.
func (s *Service) UnassignRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + userID + "/" + roleSlug
	return s.execute(ctx, caller, operations[OperationUnassignRole], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "userId": userID, "roleSlug": roleSlug}, nil,
		resourceTypeRoleAssignment, resourceID, "unassigned", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.Unassign(txCtx, applicationID, userID, roleSlug)
		}, func(string) { s.invalidateSubject(userID) })
}

// GrantDirect issues one direct scoped grant to an existing user,
// independent of any role (AUTH-004). The scope must satisfy the ADR-0028
// vocabulary level rules and is identified in the request path (ADR-0031
// §7). A duplicate grant records a 409 outcome; a missing user or
// application records 404.
func (s *Service) GrantDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + userID
	return s.execute(ctx, caller, operations[OperationGrantDirect], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "userId": userID, "scope": string(scope)}, nil,
		resourceTypeGrant, resourceID, "granted", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.grants.Grant(txCtx, applicationID, userID, scope)
			return err
		}, func(string) { s.invalidateSubject(userID) })
}

// RevokeDirect revokes one direct scoped grant from a user; the loss takes
// effect immediately unless a role still covers the scope. The scope is
// identified in the request path; the DELETE carries no body (ADR-0031 §7).
// A missing grant or application records a 404 outcome.
func (s *Service) RevokeDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + userID
	return s.execute(ctx, caller, operations[OperationRevokeDirect], applicationSlug, keyText,
		map[string]string{"applicationSlug": applicationSlug, "userId": userID, "scope": string(scope)}, nil,
		resourceTypeGrant, resourceID, "revoked", 200,
		func(txCtx context.Context, st stores, applicationID string) error {
			return st.grants.Revoke(txCtx, applicationID, userID, scope)
		}, func(string) { s.invalidateSubject(userID) })
}
