package reqscope

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// ApplicationResolver is the consumer-owned port over the P1-006 application
// store. *domain.ApplicationStore implements it.
type ApplicationResolver interface {
	BySlug(ctx context.Context, slug string) (domain.Application, error)
}

// Enforcer is the P2-005 fail-closed request-scope gate surface handlers
// call after the Authenticator has bound an identity to the request. The
// zero value is not usable; construct one with NewEnforcer.
//
// # Gate shapes (ADR-0035 section 4; normative for P2-009/P2-014 mounting)
//
//   - AuthorizeDirect — a DIRECT fetch or write covering several content
//     resources (bulk read/write). Every requested resource is authorized;
//     any excess fails the WHOLE request with 403 (scope_exceeded when some
//     resources were covered, permission_denied when none were). Never
//     narrowed, never partially applied, never 404.
//   - AuthorizeRequest — one COMPOUND single-decision gate for actions the
//     engine evaluates as one request: diff, environment copy, exact
//     replace, auto-translate, and the management actions at any scope. The
//     caller supplies the complete engine request template (Action,
//     ApplicationID, Environment, Namespace, SourceEnvironment, Namespaces);
//     the gate fills Subject from the authenticated identity. Denial is 403
//     permission_denied (these are direct operations).
//   - AuthorizeInstance — INSTANCE-scoped actions (application creation,
//     instance audit read). Denial is 403 permission_denied; API-key
//     subjects never hold instance powers.
//   - FilterAuthorized / FilterAuthorizedRefs — COLLECTION listings within
//     one application (namespace lists, environment lists, ...). Each
//     candidate item is authorized independently and only the authorized
//     items are returned. Under the anti-enumeration policy a caller with NO
//     authorization relationship to the application receives the fixed 404
//     instead of an empty listing (indistinguishable from a missing
//     application); callers holding any grant keep the filtered-listing
//     behavior, including an empty list.
//   - FilterAuthorizedApplications — CROSS-APPLICATION collection listings
//     (GET /v1/applications): one decision per candidate application; the
//     authorized subset is returned. No per-application existence oracle
//     exists in the response, so the any-access 404 does not apply here.
//   - AuthorizeSingle — one SINGLE-resource lookup. Denial answers 403
//     permission_denied by default, or 404 resource_not_found when the
//     consistent anti-enumeration policy is enabled (WithAntiEnumeration).
//   - ResolveApplication / AuthorizeApplication — application resolution and
//     application-level gates with uniform existence shaping (section 5).
//
// # Consistent anti-enumeration policy (ADR-0035 section 5)
//
// The optional 404 behavior is ONE policy applied uniformly where the
// specification permits the 404 shape: with WithAntiEnumeration, every
// authorization-denied single-resource lookup, every collection listing by a
// caller with no relationship to the target application, every
// cross-application API-key resolution, and every unknown application slug
// answer the same fixed 404 resource_not_found envelope — whether the target
// exists or not. DIRECT requests always fail with 403 on denial: AUTH-009
// mandates the 403 for direct fetches and writes, so the existing-application
// versus missing-application distinction on direct routes is a
// specification-mandated residual, recorded as an accepted risk in ADR-0035
// section 5 with its rationale. With the policy disabled, denials answer 403
// permission_denied and a missing application answers 404 — the P2-007
// service-level status quo.
//
// # Fail-closed infrastructure handling
//
// An engine or store infrastructure failure never masquerades as an allow
// and never as a credential failure: it maps to 503 database_unavailable
// (retryable) when either storage-unavailable sentinel (domain or identity)
// wraps through, and 500 internal_error otherwise. An invalid engine request
// shape (authz.ErrInvalidRequest — for example a diff naming one environment
// twice) maps to 400 validation_failed: it is a client or programmer error,
// not an infrastructure failure. A request that never passed the
// Authenticator (no identity in context) is refused 401
// authentication_required by every gate — a handler mounted without the
// middleware fails closed.
//
// # Query cost (P2-005 round-1 F4)
//
// Multi-item gates evaluate through authz.Engine.AuthorizeBatch, so one gate
// call costs O(1) input reads (one marker read per distinct user subject,
// one grant-scope read per distinct (subject, application)) even with an
// UNCACHED engine, instead of N read pairs. Composition roots MUST still
// enable authz.WithCache() and wire the engine's invalidation entry points
// into every grant/membership/marker mutation path (ADR-0035 section 6); the
// batch form bounds the uncached cost, the cache bounds the repeated-request
// cost.
type Enforcer struct {
	engine          *authz.Engine
	applications    ApplicationResolver
	antiEnumeration bool
	errors          *errorWriter
}

// EnforcerOption customizes an Enforcer.
type EnforcerOption func(*Enforcer)

// WithAntiEnumeration enables the consistent 404 anti-enumeration policy for
// single-resource lookups, collection listings by unrelated callers, and
// application-existence resolution (AUTH-009: "unauthorized single-resource
// lookups may return 404 to avoid enumeration"; ADR-0035 section 5 defines
// the exact per-route-shape boundary).
func WithAntiEnumeration() EnforcerOption {
	return func(e *Enforcer) { e.antiEnumeration = true }
}

// WithEnforcerClock overrides the time source used for error-envelope
// request IDs (tests). The default request-ID generator reads this field at
// call time, so the option demonstrably affects emitted request IDs.
//
// Interaction with WithEnforcerRequestIDGenerator (P2-005 round-2 ux minor
// 3): the clock is consulted ONLY by the default generator. A custom
// generator installed via WithEnforcerRequestIDGenerator is invoked verbatim
// and ignores this clock — the two options are independent, and setting both
// affects only generators that actually call the clock. The clock exists
// solely for request IDs; no other enforcer behavior reads it.
func WithEnforcerClock(now func() time.Time) EnforcerOption {
	return func(e *Enforcer) {
		if now != nil {
			e.errors.now = now
		}
	}
}

// WithEnforcerRequestIDGenerator overrides the error-envelope request ID
// generator (tests).
func WithEnforcerRequestIDGenerator(newID func() (string, error)) EnforcerOption {
	return func(e *Enforcer) {
		if newID != nil {
			e.errors.newRequestID = newID
		}
	}
}

// NewEnforcer builds the gate surface over the P2-001 engine and the
// application resolver. Both are required; a nil dependency is a programmer
// error that fails at composition time.
func NewEnforcer(engine *authz.Engine, applications ApplicationResolver, options ...EnforcerOption) (*Enforcer, error) {
	if engine == nil {
		return nil, errors.New("reqscope: enforcer requires an authorization engine")
	}
	if applications == nil {
		return nil, errors.New("reqscope: enforcer requires an application resolver")
	}
	e := &Enforcer{
		engine:       engine,
		applications: applications,
		errors:       newErrorWriter(),
	}
	for _, option := range options {
		option(e)
	}
	return e, nil
}

// ResourceRef is one requested resource scope inside a direct request or a
// collection candidate: one namespace in one environment, a whole
// environment (Namespace == ""), or the whole application (Environment == ""
// and Namespace == "").
type ResourceRef struct {
	Environment string
	Namespace   string
}

// requestIdentity loads the authenticated identity or writes the 401
// response for a request that never passed the Authenticator.
func (e *Enforcer) requestIdentity(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	principal, ok := IdentityFromContext(r.Context())
	if !ok {
		e.errors.write(w, http.StatusUnauthorized, CodeAuthenticationRequired,
			messageAuthenticationRequired, false, 0)
		return Identity{}, false
	}
	return principal, true
}

// crossApplication reports whether an API-key identity is bound to a
// different home application than the request target. API keys belong to
// exactly one application (AUTH-007); the engine already default-denies
// cross-application grants because its effective-scopes read is keyed on
// (application, key), and this check adds a second, earlier bind so a
// machine credential never even reaches the engine for a foreign
// application.
func crossApplication(principal Identity, applicationID string) bool {
	return principal.APIKeyApplicationID != "" && principal.APIKeyApplicationID != applicationID
}

// writeInfrastructureError maps an engine/store failure onto the contract
// response (ADR-0026 D2): either storage-unavailable sentinel (domain or
// identity — the engine's marker reader reads identity data) maps to a
// retryable 503 database_unavailable; an invalid request shape
// (authz.ErrInvalidRequest) maps to 400 validation_failed; anything else is
// a truly unexpected 500 internal_error. All branches fail closed.
func (e *Enforcer) writeInfrastructureError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrStorageUnavailable),
		errors.Is(err, identity.ErrStorageUnavailable):
		e.errors.write(w, http.StatusServiceUnavailable, CodeDatabaseUnavailable,
			messageDatabaseUnavailable, true, databaseUnavailableRetryAfterSeconds)
	case errors.Is(err, authz.ErrInvalidRequest):
		e.errors.write(w, http.StatusBadRequest, CodeValidationFailed,
			messageValidationRequest, false, 0)
	default:
		e.errors.write(w, http.StatusInternalServerError, CodeInternalError,
			messageInternalError, false, 0)
	}
}

// writeDenied writes the authorization-denied response for one gate,
// applying the consistent anti-enumeration policy: gates whose shape the
// specification permits to answer 404 (single-resource lookups,
// application-level lookups, resolution-time binds) answer 404
// resource_not_found when the policy is enabled, 403 permission_denied
// otherwise. Direct-request gates never route through this helper for their
// resource denials — AUTH-009 mandates their 403.
func (e *Enforcer) writeDenied(w http.ResponseWriter, policyShapes404 bool) {
	if policyShapes404 && e.antiEnumeration {
		e.writeNotFound(w)
		return
	}
	e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
		messagePermissionDenied, false, 0)
}

// writeNotFound writes the fixed 404 resource_not_found envelope. The
// message is a package constant that never echoes the requested slug or key,
// so this response is indistinguishable from an authorization-denied
// single-resource response under the anti-enumeration policy.
func (e *Enforcer) writeNotFound(w http.ResponseWriter) {
	e.errors.write(w, http.StatusNotFound, CodeResourceNotFound,
		messageResourceNotFound, false, 0)
}

// WriteResourceNotFound writes the same fixed 404 resource_not_found
// envelope the gates use, for handler-side existence misses AFTER a gate has
// passed. Handlers mount it so that "absent" and "present but not granted"
// stay indistinguishable under the anti-enumeration policy: an existence
// check must never run before AuthorizeSingle/ResolveApplication, and a miss
// after the gate must produce byte-comparable status, code, and message.
func (e *Enforcer) WriteResourceNotFound(w http.ResponseWriter) {
	e.writeNotFound(w)
}

// authorizeBatch evaluates many engine requests for the request's identity
// with hoisted input reads (one marker read per distinct user subject, one
// grant-scope read per distinct (subject, application) — O(1) reads per gate
// call even with an uncached engine; P2-005 round-1 F4). The Subject field of
// each template is overwritten with the authenticated identity; callers must
// leave it zero.
func (e *Enforcer) authorizeBatch(r *http.Request, principal Identity, templates []authz.Request) ([]authz.Decision, error) {
	requests := make([]authz.Request, len(templates))
	for i, template := range templates {
		template.Subject = principal.Subject
		requests[i] = template
	}
	return e.engine.AuthorizeBatch(r.Context(), requests)
}

// AuthorizeDirect enforces the AUTH-009 fail-closed direct-request rule for
// one direct content fetch or write covering resources: EVERY requested
// resource must be covered by the caller's grants, and when any requested
// resource exceeds them the whole request fails with 403 — scope_exceeded
// when at least one resource was covered, permission_denied when none was.
// The handler is invoked only when every resource is authorized, so a direct
// request is never silently narrowed and an atomic write is never partially
// applied.
//
// Direct requests always fail with 403 on denial, never 404: AUTH-009
// mandates the 403 for direct fetches and writes, and the anti-enumeration
// 404 option exists only for shapes the specification permits (single-resource
// lookups and collection listings by unrelated callers).
func (e *Enforcer) AuthorizeDirect(w http.ResponseWriter, r *http.Request, action authz.Action, applicationID string, resources []ResourceRef) bool {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return false
	}
	if len(resources) == 0 {
		e.errors.write(w, http.StatusBadRequest, CodeValidationFailed,
			messageValidationDirect, false, 0)
		return false
	}
	if crossApplication(principal, applicationID) {
		e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
			messagePermissionDenied, false, 0)
		return false
	}
	templates := make([]authz.Request, len(resources))
	for i, resource := range resources {
		templates[i] = authz.Request{
			Action:        action,
			ApplicationID: applicationID,
			Environment:   resource.Environment,
			Namespace:     resource.Namespace,
		}
	}
	decisions, err := e.authorizeBatch(r, principal, templates)
	if err != nil {
		e.writeInfrastructureError(w, err)
		return false
	}
	covered := 0
	for _, decision := range decisions {
		if decision.Allowed {
			covered++
		}
	}
	if covered == len(decisions) {
		return true
	}
	if covered == 0 {
		e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
			messagePermissionDenied, false, 0)
		return false
	}
	// Mixed scope: some requested resources exceed the caller's grants. The
	// whole request fails; nothing is narrowed or partially applied.
	e.errors.write(w, http.StatusForbidden, CodeScopeExceeded,
		messageScopeExceeded, false, 0)
	return false
}

// AuthorizeRequest enforces one COMPOUND single-decision gate for actions
// the engine evaluates as one request — diff, environment copy, exact
// replace, auto-translate, and the management actions at any scope (P2-005
// round-1 F2: the gate surface must express every engine request shape, or
// P6-004's per-namespace source-read/target-write/auto-translate checks
// cannot work through it). The caller supplies the complete engine request
// template: Action, ApplicationID (empty for instance-scoped actions),
// Environment, Namespace, SourceEnvironment, and Namespaces per the AUTH-003
// matrix row; the gate fills Subject from the authenticated identity and
// overwrites any template Subject.
//
// Denial is 403 permission_denied: these are direct operations, and AUTH-009
// mandates the 403 shape for them. An invalid template (authz.ErrInvalidRequest
// — for example a diff naming one environment as both source and target) is
// 400 validation_failed, not a 500. Template shape validation runs BEFORE the
// cross-application bind (P2-005 round-2 spec M4): a malformed template is a
// client or programmer error and answers 400 for EVERY subject kind — an
// earlier order let the bind fire on an empty ApplicationID first and answer
// 403 to API-key subjects while user subjects saw 400. Validation is pure
// (authz.ValidateRequest performs no engine reads), so the bind invariant — a
// machine credential never reaches the engine for a foreign application — is
// untouched; a well-formed template from a foreign key still denies 403 here.
func (e *Enforcer) AuthorizeRequest(w http.ResponseWriter, r *http.Request, template authz.Request) bool {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return false
	}
	template.Subject = principal.Subject
	if err := authz.ValidateRequest(template); err != nil {
		e.writeInfrastructureError(w, err)
		return false
	}
	if !template.Instance && crossApplication(principal, template.ApplicationID) {
		e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
			messagePermissionDenied, false, 0)
		return false
	}
	decisions, err := e.authorizeBatch(r, principal, []authz.Request{template})
	if err != nil {
		e.writeInfrastructureError(w, err)
		return false
	}
	if !decisions[0].Allowed {
		e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
			messagePermissionDenied, false, 0)
		return false
	}
	return true
}

// AuthorizeInstance enforces one INSTANCE-scoped action (application
// creation, instance audit read). Only the instance-administrator marker
// satisfies instance actions; application grants never confer instance
// powers, and API-key subjects never hold them (AUTH-010). Denial is 403
// permission_denied in every policy mode: instance routes are not
// single-resource lookups, so the anti-enumeration 404 shape does not apply.
// An action that is not instance-scoped is a template error and maps to 400
// validation_failed through the engine's ErrInvalidRequest.
func (e *Enforcer) AuthorizeInstance(w http.ResponseWriter, r *http.Request, action authz.Action) bool {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return false
	}
	decisions, err := e.authorizeBatch(r, principal, []authz.Request{{Action: action, Instance: true}})
	if err != nil {
		e.writeInfrastructureError(w, err)
		return false
	}
	if !decisions[0].Allowed {
		e.errors.write(w, http.StatusForbidden, CodePermissionDenied,
			messagePermissionDenied, false, 0)
		return false
	}
	return true
}

// hasAnyAccess runs the engine's any-application-access read used by the
// anti-enumeration policy for collection gates.
func (e *Enforcer) hasAnyAccess(r *http.Request, principal Identity, applicationID string) (bool, error) {
	return e.engine.HasAnyApplicationAccess(r.Context(), applicationID, principal.Subject)
}

// filterTemplates evaluates one candidate set with hoisted reads and returns
// the indices of the authorized candidates.
func (e *Enforcer) filterTemplates(r *http.Request, principal Identity, templates []authz.Request) ([]int, error) {
	decisions, err := e.authorizeBatch(r, principal, templates)
	if err != nil {
		return nil, err
	}
	// Conservative pre-allocation (P2-005 round-1 perf minor 2): most
	// callers hold a subset of the candidate set, so do not pre-allocate for
	// every candidate. The cap lives in one helper (conservativeCapacity) so
	// every filter gate shares one policy (round-2 quality minor 1).
	authorized := make([]int, 0, conservativeCapacity(len(decisions)))
	for i, decision := range decisions {
		if decision.Allowed {
			authorized = append(authorized, i)
		}
	}
	return authorized, nil
}

// FilterAuthorized enforces the AUTH-009 collection-listing rule for one
// namespace collection within one environment: it authorizes every candidate
// independently and returns only the authorized items, so the listing
// contains only resources the caller may access. Unauthorized items are
// absent from the result, never enumerated, and their absence is not an
// error.
//
// Under the anti-enumeration policy, a caller with NO authorization
// relationship to the application (no marker, no parseable grant scope —
// engine.HasAnyApplicationAccess) receives the fixed 404 resource_not_found
// instead of an empty listing, indistinguishable from a missing application
// (P2-005 round-1 F1: the empty-listing versus missing-application
// distinction was a pre-authorization existence oracle). Callers holding any
// grant — including namespace-scoped grants — keep the filtered-listing
// behavior, including an empty list when nothing in this environment is
// covered; that residual is documented in ADR-0035 section 5. Without the
// policy the historical behavior is unchanged (empty list, 200).
//
// Gate ordering (P2-005 round-2 tests minor 2): the cross-application API-key
// bind runs FIRST — a foreign key is denied (policy-shaped 404 under the
// policy, empty listing without it) without any engine read — and the
// any-access read runs only for callers bound to this application, so the
// gate is self-contained regardless of what the handler mounted before it.
//
// On an infrastructure failure the error response is written and ok is
// false; the handler must not fall back to an unfiltered listing.
func (e *Enforcer) FilterAuthorized(w http.ResponseWriter, r *http.Request, action authz.Action, applicationID, environment string, namespaces []string) (authorized []string, ok bool) {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return nil, false
	}
	authorized = make([]string, 0, conservativeCapacity(len(namespaces)))
	if crossApplication(principal, applicationID) {
		// The cross-application bind is hoisted above the any-access read
		// (P2-005 round-2 tests minor 2) so the gate is self-contained: a
		// machine credential never triggers an engine read for a foreign
		// application, even when a misconfigured grant row exists there.
		// Under the policy the denial takes the policy-shaped 404 (the same
		// shaping ResolveApplication applies at resolution time); without
		// the policy the historical empty-listing behavior is preserved —
		// the engine would default-deny every item, so filter to empty
		// without the calls.
		if e.antiEnumeration {
			e.writeNotFound(w)
			return nil, false
		}
		return authorized, true
	}
	if e.antiEnumeration {
		access, err := e.hasAnyAccess(r, principal, applicationID)
		if err != nil {
			e.writeInfrastructureError(w, err)
			return nil, false
		}
		if !access {
			e.writeNotFound(w)
			return nil, false
		}
	}
	templates := make([]authz.Request, len(namespaces))
	for i, namespace := range namespaces {
		templates[i] = authz.Request{
			Action:        action,
			ApplicationID: applicationID,
			Environment:   environment,
			Namespace:     namespace,
		}
	}
	indices, err := e.filterTemplates(r, principal, templates)
	if err != nil {
		e.writeInfrastructureError(w, err)
		return nil, false
	}
	for _, i := range indices {
		authorized = append(authorized, namespaces[i])
	}
	return authorized, true
}

// conservativeCapacity bounds filter pre-allocation (P2-005 round-1 perf
// minor 2).
func conservativeCapacity(candidates int) int {
	if candidates > 64 {
		return 64
	}
	return candidates
}

// FilterAuthorizedRefs is the generic collection gate over arbitrary
// resource refs within one application — environment listings, namespace
// listings, and any other per-resource collection (P2-005 round-1 F2c). It
// applies the same rules as FilterAuthorized, including the anti-enumeration
// any-access 404 for callers with no relationship to the application, and
// returns the authorized subset of refs in input order.
func (e *Enforcer) FilterAuthorizedRefs(w http.ResponseWriter, r *http.Request, action authz.Action, applicationID string, refs []ResourceRef) (authorized []ResourceRef, ok bool) {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return nil, false
	}
	authorized = make([]ResourceRef, 0, conservativeCapacity(len(refs)))
	if crossApplication(principal, applicationID) {
		// Same self-contained bind as FilterAuthorized (round-2 tests
		// minor 2): no engine read for a foreign application; policy-shaped
		// 404 under the policy, historical empty listing without it.
		if e.antiEnumeration {
			e.writeNotFound(w)
			return nil, false
		}
		return authorized, true
	}
	if e.antiEnumeration {
		access, err := e.hasAnyAccess(r, principal, applicationID)
		if err != nil {
			e.writeInfrastructureError(w, err)
			return nil, false
		}
		if !access {
			e.writeNotFound(w)
			return nil, false
		}
	}
	templates := make([]authz.Request, len(refs))
	for i, ref := range refs {
		templates[i] = authz.Request{
			Action:        action,
			ApplicationID: applicationID,
			Environment:   ref.Environment,
			Namespace:     ref.Namespace,
		}
	}
	indices, err := e.filterTemplates(r, principal, templates)
	if err != nil {
		e.writeInfrastructureError(w, err)
		return nil, false
	}
	for _, i := range indices {
		authorized = append(authorized, refs[i])
	}
	return authorized, true
}

// FilterAuthorizedApplications enforces the collection rule for
// CROSS-APPLICATION listings (GET /v1/applications): it answers, per candidate
// application, whether the caller holds ANY authorization relationship with
// it (engine.HasAnyApplicationAccessBatch — the marker or at least one
// parseable grant scope, including environment- and namespace-scoped grants),
// returning the authorized subset of application IDs in input order. An
// application-scope action decision would be wrong here: a caller holding
// only an environment-scoped grant must still see that application in their
// listing. Instance administrators satisfy every candidate through the marker
// shortcut (AUTH-010 full access). An API-key identity filters to its home
// application only — the cross-application bind is applied per candidate as
// defense in depth behind the engine's per-application grant read.
//
// The anti-enumeration any-access 404 deliberately does NOT apply here: the
// collection spans applications, no single application's existence is probed,
// and an empty result reveals nothing about which applications exist
// (ADR-0035 section 5). Cost: one marker read plus one scope read per
// candidate application (inherent — the engine keys grants per application);
// the decision-input cache bounds repeated listings (ADR-0035 section 6).
func (e *Enforcer) FilterAuthorizedApplications(w http.ResponseWriter, r *http.Request, applicationIDs []string) (authorized []string, ok bool) {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return nil, false
	}
	authorized = make([]string, 0, conservativeCapacity(len(applicationIDs)))
	candidates := make([]string, 0, len(applicationIDs))
	for _, applicationID := range applicationIDs {
		if crossApplication(principal, applicationID) {
			// A machine credential never lists a foreign application, even if
			// a misconfigured grant row would otherwise allow it.
			continue
		}
		candidates = append(candidates, applicationID)
	}
	access, err := e.engine.HasAnyApplicationAccessBatch(r.Context(), candidates, principal.Subject)
	if err != nil {
		e.writeInfrastructureError(w, err)
		return nil, false
	}
	for i, allowed := range access {
		if allowed {
			authorized = append(authorized, candidates[i])
		}
	}
	return authorized, true
}

// AuthorizeSingle enforces one single-resource lookup. On denial it applies
// the consistent anti-enumeration policy: 404 resource_not_found when
// WithAntiEnumeration is enabled (whether the resource exists or not — the
// handler must not perform an existence check before this gate), otherwise
// 403 permission_denied.
func (e *Enforcer) AuthorizeSingle(w http.ResponseWriter, r *http.Request, action authz.Action, applicationID, environment, namespace string) bool {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return false
	}
	if crossApplication(principal, applicationID) {
		e.writeDenied(w, true)
		return false
	}
	decisions, err := e.authorizeBatch(r, principal, []authz.Request{{
		Action:        action,
		ApplicationID: applicationID,
		Environment:   environment,
		Namespace:     namespace,
	}})
	if err != nil {
		e.writeInfrastructureError(w, err)
		return false
	}
	if !decisions[0].Allowed {
		e.writeDenied(w, true)
		return false
	}
	return true
}

// ResolveApplication resolves one public application slug to the stored
// application. It writes the fixed 404 resource_not_found envelope when the
// slug is unknown (the message never echoes the slug) and enforces the
// API-key single-application bind AT RESOLUTION TIME (P2-005 round-1 F1: an
// earlier version returned the foreign application record to a cross-application
// key with ok=true, leaving the bind to the later gates): a machine credential
// presenting a foreign application's slug is denied with the policy-shaped
// response (404 under the anti-enumeration policy, 403 without it) before any
// application data reaches the handler.
//
// ResolveApplication deliberately performs NO any-access authorization check:
// direct-request routes mount it too, and AUTH-009 mandates that a direct
// request whose resources exceed the caller's grants fails with the direct
// gate's 403 — not a resolution-time 404. The collection gates
// (FilterAuthorized/FilterAuthorizedRefs) carry the policy's any-access 404
// for callers with no relationship to the application; see ADR-0035 section 5
// for the normative per-route-shape boundary.
func (e *Enforcer) ResolveApplication(w http.ResponseWriter, r *http.Request, slug string) (domain.Application, bool) {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return domain.Application{}, false
	}
	application, err := e.applications.BySlug(r.Context(), slug)
	if err != nil {
		if errors.Is(err, domain.ErrApplicationNotFound) {
			e.writeNotFound(w)
			return domain.Application{}, false
		}
		e.writeInfrastructureError(w, err)
		return domain.Application{}, false
	}
	if crossApplication(principal, application.ID) {
		e.writeDenied(w, true)
		return domain.Application{}, false
	}
	return application, true
}

// AuthorizeApplication resolves one public application slug and authorizes
// an application-scoped action against it, for application-level routes. It
// combines application resolution with one engine decision at application
// scope: an unknown slug answers the fixed 404; an existing but unauthorized
// application answers 404 resource_not_found under the anti-enumeration
// policy (indistinguishable from the unknown-slug response) or 403
// permission_denied without it. An API-key identity bound to a different
// application is denied the same way, at resolution time.
func (e *Enforcer) AuthorizeApplication(w http.ResponseWriter, r *http.Request, action authz.Action, slug string) (domain.Application, bool) {
	principal, ok := e.requestIdentity(w, r)
	if !ok {
		return domain.Application{}, false
	}
	application, err := e.applications.BySlug(r.Context(), slug)
	if err != nil {
		if errors.Is(err, domain.ErrApplicationNotFound) {
			e.writeNotFound(w)
			return domain.Application{}, false
		}
		e.writeInfrastructureError(w, err)
		return domain.Application{}, false
	}
	if crossApplication(principal, application.ID) {
		e.writeDenied(w, true)
		return domain.Application{}, false
	}
	decisions, err := e.authorizeBatch(r, principal, []authz.Request{{
		Action:        action,
		ApplicationID: application.ID,
	}})
	if err != nil {
		e.writeInfrastructureError(w, err)
		return domain.Application{}, false
	}
	if !decisions[0].Allowed {
		e.writeDenied(w, true)
		return domain.Application{}, false
	}
	return application, true
}
