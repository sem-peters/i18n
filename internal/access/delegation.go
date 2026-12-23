package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file implements the delegated administration safeguards of
// implementation plan P2-003 (requirements AUTH-005, AUTH-006, API-008,
// OPS-004) as the DelegationService: the safeguarded public surface over the
// same nine access mutations the P2-002 Service exposes.
//
// # Scope
//
// The P2-002 Service deliberately performs no caller authorization ("the
// HTTP layer authorizes access.manage ... delegation safeguards and
// last-owner protection belong to P2-003"). The DelegationService is that
// P2-003 layer. Every one of the nine delegation mutations — role creation,
// deletion, display-name update, role-grant add/remove, role assignment and
// unassignment, direct-grant issue and revocation — runs through
// DelegationService with four safeguards the P2-002 surface does not have:
//
//  1. Caller authorization (AUTH-006, AUTH-005): the caller must hold the
//     separate access.manage grant on the TARGET application, decided by the
//     P2-001 engine before the idempotency flow on EVERY call, including
//     replays. Holding any other management power (application.manage,
//     structure.manage, audit.read) authorizes nothing here — the four
//     management powers stay distinct grants (AUTH-005). Instance
//     administrators pass through the engine's AUTH-010 marker shortcut.
//  2. Same-application binding (AUTH-006): the application is resolved
//     before authorization and every mutation, role lookup, grant, and the
//     API-008 uniqueness scope all bind to that one application, so a caller
//     holding access.manage on application A is denied on application B and
//     cannot delegate A's roles or scopes into B.
//  3. Last-owner protection (AUTH-006): removal-capable mutations
//     (unassignRole, revokeDirect, removeRoleGrant, deleteRole) run a
//     write-free guard inside the handler transaction, under a per-
//     application lock, that rejects any mutation which would leave the
//     application with zero owners. An owner is a user whose effective
//     scopes (direct grants union role-expanded grants, the same union the
//     engine evaluates) cover the complete domain.FullApplicationGrantScopes
//     set — the DOM-003 initial-Owner / Owner-template grant set.
//  4. Durable audit (AUTH-006, OPS-004): every committed successful
//     delegation appends exactly one audit event through the AuditAppender
//     port INSIDE the same DoTx transaction, so the delegation and its audit
//     event commit or roll back together. A delegation that cannot be
//     audited does not commit (fail closed). Replays and recorded failures
//     emit nothing.
//
// Instance-escalation prevention (AUTH-006) is structural rather than a
// runtime check, and the conformance suite proves it: no operation targets
// instance scope (the API-008 application scope is always
// "application:<slug>"); the ADR-0028 scope vocabulary contains no
// instance-level capability, so validateScopeShape rejects any
// instance-flavored scope as a request-validation failure before the
// idempotency flow; and no mutation path ever writes the
// users.is_instance_administrator marker, which remains the only source of
// instance powers (AUTH-010).
//
// # Processing order
//
// Each call follows the ADR-0011 order with the P2-003 safeguards inserted
// (the same order internal/translations established):
//
//  1. Request-shape validation (caller subject, slugs, user ID, scope
//     vocabulary, template) — a malformed request is a *ValidationError and
//     never reaches the idempotency flow, so it never burns a ULID key.
//  2. Application resolution OUTSIDE the flow — a missing application is a
//     non-recorded 404 *RejectionError (resource_not_found) and never burns
//     the key either.
//  3. Caller authorization OUTSIDE the flow on every call — a denied caller
//     gets a non-recorded 403 *RejectionError (permission_denied); a
//     revocation therefore denies a replay immediately and authorization
//     failures are never recorded as idempotency outcomes.
//  4. The shared API-008 primitive (ULID validation, expiry 410 before
//     lookup, single-flight, payload-mismatch 409, original-status replay).
//  5. Inside the DoTx handler: the last-owner guard (removal operations
//     only), the domain mutation, and the atomic audit append.
//  6. Post-commit decision-cache invalidation (AUTH-002), identical to the
//     P2-002 service: target-subject invalidation for assignment and
//     direct-grant mutations, whole-application invalidation for role
//     definition mutations; replays and recorded failures invalidate
//     nothing.
//
// # Relationship to the P2-002 Service
//
// Both surfaces share the pinned operation registry (same OpenAPI
// operationIds, methods, route templates, and envelope construction through
// the package-level buildRequest), the domain stores, and the idempotency
// primitive. The DelegationService is the public incarnation of that
// contract; the P2-002 Service remains the unguarded internal mutation
// surface its tests pin. Only one surface is mounted publicly (P2-014), so
// their shared operation IDs never produce cross-surface idempotency
// records.
//
// # Dependencies
//
// The package depends on the standard library, internal/authz (engine and
// subject kinds), internal/domain (stores and sentinels),
// internal/idempotency (the shared API-008 primitive), and the driver-neutral
// internal/storage/contract (backend identity for the guard's locking
// clause). It defines its own audit contract port and never imports
// internal/audit — the dependency runs one-directionally from audit to this
// package (internal/audit/access.go), exactly like audit/identity.go.

// Audit action contracts (the access.* family), following the identity
// package's P1-003 pattern (internal/identity/audit.go) and the
// translations package's translation.* family. The access package defines
// the contract points and emits them through the AuditAppender port; the
// durable hash-chained emission is the audit package's AccessBridge
// (internal/audit/access.go), wired at the composition root and in
// conformance fixtures. Audit metadata is non-secret: the actor is the
// stable subject ID, targets are identified by their IDs, slugs, and scope
// strings (identifiers, never credentials or content).
type AuditAction string

const (
	// ActionRoleCreated records one role creation (createRole).
	ActionRoleCreated AuditAction = "access.role.created"
	// ActionRoleDeleted records one role deletion (deleteRole); the
	// cascade revokes the role's grants and assignments.
	ActionRoleDeleted AuditAction = "access.role.deleted"
	// ActionRoleDisplayNameUpdated records one role display-name update
	// (updateRoleDisplayName).
	ActionRoleDisplayNameUpdated AuditAction = "access.role.display_name_updated"
	// ActionRoleGrantAdded records one scope bundled into a role
	// (addRoleGrant).
	ActionRoleGrantAdded AuditAction = "access.role.grant_added"
	// ActionRoleGrantRemoved records one scope removed from a role
	// (removeRoleGrant).
	ActionRoleGrantRemoved AuditAction = "access.role.grant_removed"
	// ActionRoleAssigned records one role assignment (assignRole).
	ActionRoleAssigned AuditAction = "access.role.assigned"
	// ActionRoleUnassigned records one role unassignment (unassignRole).
	ActionRoleUnassigned AuditAction = "access.role.unassigned"
	// ActionGrantIssued records one direct grant issuance (grantDirect).
	ActionGrantIssued AuditAction = "access.grant.issued"
	// ActionGrantRevoked records one direct grant revocation (revokeDirect).
	ActionGrantRevoked AuditAction = "access.grant.revoked"
)

// Audit actor types recorded for the delegation caller. They match the
// audit package's ActorTypeUser/ActorTypeAPIKey constants and the authz
// subject kinds, so the bridge maps them one-to-one.
const (
	AuditActorTypeUser   = "user"
	AuditActorTypeAPIKey = "api-key"
)

// AuditEvent is one contract-level delegation audit record. Every field is
// non-secret: identifiers and slugs only. TargetUserID, TargetAPIKeyID,
// RoleSlug, and Scope are empty when the operation does not target them (for
// example createRole carries only RoleSlug). TargetAPIKeyID is set by the
// P2-004 API-key administration mutations; it is the stable key ID, never a
// key secret.
type AuditEvent struct {
	// Action is one of the AuditAction constants.
	Action AuditAction
	// ActorType is AuditActorTypeUser or AuditActorTypeAPIKey.
	ActorType string
	// ActorID is the stable caller identifier (user ID or API-key ID).
	ActorID string
	// ApplicationSlug identifies the application scope of the delegation.
	ApplicationSlug string
	// TargetUserID is the affected user, when the operation targets one.
	TargetUserID string
	// TargetAPIKeyID is the affected API key, when the operation targets one
	// (P2-004). It is the stable key ID, never a secret.
	TargetAPIKeyID string
	// RoleSlug is the affected role, when the operation targets one.
	RoleSlug string
	// Scope is the affected grant scope, when the operation targets one.
	Scope string
	// IdempotencyKey is the API-008 ULID the triggering mutation carried.
	IdempotencyKey string
}

// AuditAppender receives contract-level delegation audit events inside the
// caller's transaction. The production wiring is the audit package's
// AccessBridge over the durable P1-005 Appender (internal/audit/access.go);
// tests use a recording implementation. Because the append runs inside the
// idempotency DoTx handler, the audit event commits atomically with the
// delegation — and an append failure rolls the delegation back.
//
// The call ctx is the triggering operation's context. Implementations MUST
// bound their work by it so a stalled sink can never hold a caller
// unboundedly (the same rule the identity AuditRecorder documents).
type AuditAppender interface {
	AppendAccessAuditTx(ctx context.Context, tx *sql.Tx, event AuditEvent) error
}

// AuditAppenderFunc adapts a function to the AuditAppender port.
type AuditAppenderFunc func(ctx context.Context, tx *sql.Tx, event AuditEvent) error

// AppendAccessAuditTx implements AuditAppender.
func (f AuditAppenderFunc) AppendAccessAuditTx(ctx context.Context, tx *sql.Tx, event AuditEvent) error {
	return f(ctx, tx, event)
}

// RejectionError is one non-recorded delegation-surface rejection: an HTTP
// status mapping, a stable machine-readable code from the closed registry
// (docs/contract/error-codes-v1.json), and the wrapped cause. It covers the
// two rejections that happen OUTSIDE the idempotency flow and therefore
// never create a record or burn the ULID key:
//
//   - 404 resource_not_found: the target application does not exist
//     (resolved before authorization, so no grant decision is leaked about
//     a missing resource);
//   - 403 permission_denied: the caller does not hold access.manage on the
//     target application (AUTH-006 default deny).
//
// Request-shape failures keep the package's single *ValidationError shape;
// domain-state failures inside the flow stay recorded idempotency outcomes.
type RejectionError struct {
	Status int
	Code   string
	Err    error
}

func (e *RejectionError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err)
}

// Unwrap returns the wrapped cause.
func (e *RejectionError) Unwrap() error { return e.Err }

// removalKind identifies how one removal-capable operation's delta applies
// to the in-memory access snapshot the last-owner guard evaluates.
type removalKind int

const (
	// removalUnassignRole removes one (user, role) assignment.
	removalUnassignRole removalKind = iota
	// removalRevokeDirect removes one (user, scope) direct grant.
	removalRevokeDirect
	// removalRemoveRoleGrant removes one scope from a role, affecting every
	// assignee of that role.
	removalRemoveRoleGrant
	// removalDeleteRole removes a role entirely, affecting every assignee.
	removalDeleteRole
)

// removal is the last-owner guard's description of one removal operation's
// effect on the application's access structure.
type removal struct {
	kind     removalKind
	userID   string
	roleSlug string
	scope    domain.Scope
}

// ownerScopeSet is the complete application-level grant set that defines
// ownership: domain.FullApplicationGrantScopes, the DOM-003 initial-Owner
// and Owner-template set. A user is an application owner exactly when their
// effective scopes cover every one of these scopes.
var ownerScopeSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(domain.FullApplicationGrantScopes()))
	for _, scope := range domain.FullApplicationGrantScopes() {
		set[string(scope)] = struct{}{}
	}
	return set
}()

// accessSnapshot is the application's access structure as the last-owner
// guard reads it inside the handler transaction: direct grants per user and
// role-expanded grants per (user, role). It mirrors exactly the two grant
// sources the engine's allow union evaluates (application_grants and
// application_role_assignments ⋈ application_role_grants), so the guard's
// ownership computation cannot disagree with authorization.
type accessSnapshot struct {
	direct map[string]map[string]struct{}            // userID → scope set
	roles  map[string]map[string]map[string]struct{} // userID → roleSlug → scope set
}

// effectiveScopes returns the user's effective scope set: direct grants
// union every assigned role's scopes (AUTH-002 allow union).
func (s *accessSnapshot) effectiveScopes(userID string) map[string]struct{} {
	effective := make(map[string]struct{})
	for scope := range s.direct[userID] {
		effective[scope] = struct{}{}
	}
	for _, scopes := range s.roles[userID] {
		for scope := range scopes {
			effective[scope] = struct{}{}
		}
	}
	return effective
}

// owners returns the set of users whose effective scopes cover the complete
// ownerScopeSet.
func (s *accessSnapshot) owners() map[string]struct{} {
	users := make(map[string]struct{})
	for userID := range s.direct {
		users[userID] = struct{}{}
	}
	for userID := range s.roles {
		users[userID] = struct{}{}
	}
	owners := make(map[string]struct{})
	for userID := range users {
		effective := s.effectiveScopes(userID)
		covered := true
		for scope := range ownerScopeSet {
			if _, ok := effective[scope]; !ok {
				covered = false
				break
			}
		}
		if covered {
			owners[userID] = struct{}{}
		}
	}
	return owners
}

// apply returns a copy of the snapshot with one removal operation's delta
// applied, so the guard can compute the post-mutation owner set without
// writing anything. The copy is deep along every map the delta can touch.
func (s *accessSnapshot) apply(rem removal) *accessSnapshot {
	post := &accessSnapshot{
		direct: make(map[string]map[string]struct{}, len(s.direct)),
		roles:  make(map[string]map[string]map[string]struct{}, len(s.roles)),
	}
	for userID, scopes := range s.direct {
		copied := make(map[string]struct{}, len(scopes))
		for scope := range scopes {
			copied[scope] = struct{}{}
		}
		post.direct[userID] = copied
	}
	for userID, roles := range s.roles {
		copiedRoles := make(map[string]map[string]struct{}, len(roles))
		for roleSlug, scopes := range roles {
			copied := make(map[string]struct{}, len(scopes))
			for scope := range scopes {
				copied[scope] = struct{}{}
			}
			copiedRoles[roleSlug] = copied
		}
		post.roles[userID] = copiedRoles
	}
	switch rem.kind {
	case removalUnassignRole:
		// delete on a nil map is a no-op, so a user with no assignments is
		// handled without a presence check.
		delete(post.roles[rem.userID], rem.roleSlug)
	case removalRevokeDirect:
		delete(post.direct[rem.userID], string(rem.scope))
	case removalRemoveRoleGrant:
		for _, roles := range post.roles {
			if scopes, ok := roles[rem.roleSlug]; ok {
				delete(scopes, string(rem.scope))
			}
		}
	case removalDeleteRole:
		for _, roles := range post.roles {
			delete(roles, rem.roleSlug)
		}
	}
	return post
}

// auditTarget carries the non-secret target identifiers one delegation
// audit event records.
type auditTarget struct {
	userID   string
	roleSlug string
	scope    string
}

// delegationSpec is the static per-operation wiring for one safeguarded
// delegation mutation: the shared operation-registry entry, the envelope
// path and body, the recorded-outcome summary identity, the audit action and
// target, the optional last-owner removal delta, the domain mutation, and
// the post-commit cache invalidation.
type delegationSpec struct {
	op           operation
	path         map[string]string
	body         map[string]any
	okStatus     int
	action       AuditAction
	target       auditTarget
	removal      *removal
	resourceType string
	resourceID   string
	okState      string
	run          func(txCtx context.Context, st stores, applicationID string) error
	invalidate   func(applicationID string)
}

// delegationOutcomes bundles the precomputed canonical summaries for one
// delegation mutation: the P2-002 three (success, recorded 404, recorded
// 409) plus the last-owner rejection summary.
type delegationOutcomes struct {
	outcomes
	lastOwner []byte
}

// buildDelegationOutcomes precomputes the four summaries one delegation
// mutation can record, before the idempotency flow (the same quality-m8 rule
// as the P2-002 service: no fallible summary construction inside handlers).
func buildDelegationOutcomes(resourceType, resourceID, okState string) (delegationOutcomes, error) {
	base, err := buildOutcomes(resourceType, resourceID, okState)
	if err != nil {
		return delegationOutcomes{}, err
	}
	lastOwner, err := summary(resourceType, resourceID, "last_owner_protected")
	if err != nil {
		return delegationOutcomes{}, err
	}
	return delegationOutcomes{outcomes: base, lastOwner: lastOwner}, nil
}

// DelegationConfig carries the DelegationService's injected dependencies as
// a named struct (the same round-1 ux-m8 rule internal/translations
// established: positional parameter lists invite misordered wiring at the
// composition root).
type DelegationConfig struct {
	// DB is the pool handle (a *sql.DB or *contract.Handle) used to resolve
	// the target application OUTSIDE the idempotency flow, before
	// authorization.
	DB domain.DBTX
	// Backend is the storage backend identity. It doubles as the placeholder
	// rebinder (contract.Backend satisfies domain.Rebinder) and selects the
	// last-owner guard's locking clause (FOR UPDATE on PostgreSQL, a no-op
	// write lock on SQLite).
	Backend contract.Backend
	// Users is the identity-agnostic existing-user lookup port forwarded to
	// the domain stores constructed inside handler transactions.
	Users domain.ExistingUserLookup
	// Engine is the P2-001 authorization engine that decides caller
	// authorization (access.manage on the target application) and whose
	// decision-input cache committed mutations invalidate.
	Engine *authz.Engine
	// Idempotency is the P2-001 shared API-008 primitive.
	Idempotency *idempotency.Service
	// Audit is the delegation audit port. It is REQUIRED: a delegation that
	// cannot be audited must not commit (AUTH-006, OPS-004), so a nil
	// appender is a programmer error rejected at construction rather than a
	// silent no-audit mode.
	Audit AuditAppender
	// StoreOptions are the domain store options (clock, ID generator)
	// reused when a mutation builds transaction-bound stores inside the
	// idempotency DoTx handler.
	StoreOptions []domain.StoreOption
}

// DelegationService is the safeguarded public delegation-mutation surface
// (P2-003). The zero value is not usable; construct one with
// NewDelegationService.
type DelegationService struct {
	backend      contract.Backend
	users        domain.ExistingUserLookup
	engine       *authz.Engine
	idem         *idempotency.Service
	audit        AuditAppender
	storeOptions []domain.StoreOption
	applications *domain.ApplicationStore
}

// NewDelegationService builds the safeguarded delegation surface over the
// injected DelegationConfig. It returns an error on nil required
// dependencies, which are programmer errors surfaced at the composition
// root.
func NewDelegationService(cfg DelegationConfig) (*DelegationService, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("access: NewDelegationService requires a database handle")
	}
	if cfg.Backend == "" {
		return nil, fmt.Errorf("access: NewDelegationService requires a backend")
	}
	if cfg.Users == nil {
		return nil, fmt.Errorf("access: NewDelegationService requires an existing-user lookup port")
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("access: NewDelegationService requires an authorization engine")
	}
	if cfg.Idempotency == nil {
		return nil, fmt.Errorf("access: NewDelegationService requires an idempotency service")
	}
	if cfg.Audit == nil {
		return nil, fmt.Errorf("access: NewDelegationService requires an audit appender (a delegation that cannot be audited must not commit)")
	}
	return &DelegationService{
		backend:      cfg.Backend,
		users:        cfg.Users,
		engine:       cfg.Engine,
		idem:         cfg.Idempotency,
		audit:        cfg.Audit,
		storeOptions: cfg.StoreOptions,
		applications: domain.NewApplicationStore(cfg.DB, cfg.Backend, cfg.StoreOptions...),
	}, nil
}

// storesOver builds the domain stores over the ambient handler transaction,
// so the mutation, the guard's reads, the audit append, and the completed
// idempotency record commit atomically (ADR-0011 section 4).
func (s *DelegationService) storesOver(tx *sql.Tx) stores {
	return stores{
		applications: domain.NewApplicationStore(tx, s.backend, s.storeOptions...),
		roles:        domain.NewRoleStore(tx, s.backend, s.users, s.storeOptions...),
		grants:       domain.NewGrantStore(tx, s.backend, s.users, s.storeOptions...),
	}
}

// resolveApplication reads the target application OUTSIDE the idempotency
// flow. A malformed slug is a request-shape *ValidationError; a missing
// application is a non-recorded 404 *RejectionError, so the key is never
// burned and no grant decision is leaked about a missing resource.
func (s *DelegationService) resolveApplication(ctx context.Context, applicationSlug string) (domain.Application, error) {
	return resolveApplicationShared(ctx, s.applications, applicationSlug)
}

// resolveApplicationShared is the shared target-application resolution for
// the safeguarded surfaces (DelegationService and the P2-004 APIKeyService),
// so both bind to one application and leak no grant decision about a missing
// resource through exactly one code path.
func resolveApplicationShared(ctx context.Context, applications *domain.ApplicationStore, applicationSlug string) (domain.Application, error) {
	if err := domain.ValidateSlug(applicationSlug); err != nil {
		return domain.Application{}, validationf(err)
	}
	application, err := applications.BySlug(ctx, applicationSlug)
	if err != nil {
		if errors.Is(err, domain.ErrApplicationNotFound) {
			return domain.Application{}, &RejectionError{
				Status: 404,
				Code:   codeResourceNotFound,
				Err:    fmt.Errorf("application %q: %w", applicationSlug, domain.ErrApplicationNotFound),
			}
		}
		return domain.Application{}, fmt.Errorf("access: resolve application %q: %w", applicationSlug, err)
	}
	return application, nil
}

// authorizeDelegation runs the AUTH-006 caller check: the caller must hold
// the separate access.manage grant on the TARGET application. The engine
// decides default-deny allow-union, so holding any other management power
// (application.manage, structure.manage, audit.read) authorizes nothing
// here (AUTH-005), a caller holding access.manage only on another
// application is denied (same-application binding), and instance
// administrators pass through the engine's AUTH-010 marker shortcut. The
// check runs on EVERY call, including replays, so a revocation denies a
// replay immediately and authorization failures are never recorded.
func (s *DelegationService) authorizeDelegation(ctx context.Context, caller authz.Subject, applicationID string) error {
	return authorizeAccessManage(ctx, s.engine, caller, applicationID)
}

// authorizeAccessManage is the shared AUTH-006/AUTH-007 caller check for the
// safeguarded surfaces: the caller must hold the separate access.manage grant
// on the TARGET application, decided by the engine on EVERY call including
// replays. API-key administration (AUTH-007) uses the same dedicated
// access-administration permission as role/grant delegation.
func authorizeAccessManage(ctx context.Context, engine *authz.Engine, caller authz.Subject, applicationID string) error {
	decision, err := engine.Authorize(ctx, authz.Request{
		Subject:       caller,
		Action:        authz.ActionAccessManage,
		ApplicationID: applicationID,
	})
	if err != nil {
		return fmt.Errorf("access: authorize %q: %w", authz.ActionAccessManage, err)
	}
	if !decision.Allowed {
		return &RejectionError{
			Status: 403,
			Code:   codePermissionDenied,
			Err:    fmt.Errorf("action %q denied (%s)", authz.ActionAccessManage, decision.Reason),
		}
	}
	return nil
}

// executeDelegation runs one safeguarded delegation mutation end to end:
// request-shape validation already done by the calling method, application
// resolution, caller authorization, request construction, single-flight
// execution through the shared API-008 primitive with the last-owner guard
// and the atomic audit append inside the handler, and post-commit cache
// invalidation.
func (s *DelegationService) executeDelegation(ctx context.Context, caller authz.Subject, applicationSlug, keyText string, spec delegationSpec) (idempotency.Result, error) {
	if err := caller.Validate(); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	// Resolve the audit actor type BEFORE the idempotency flow so an
	// unrecognized subject kind fails closed as a request-shape rejection
	// rather than reaching the audit append (P2-003 round-1 review,
	// quality minor 8).
	actorType, err := auditActorType(caller.Kind)
	if err != nil {
		return idempotency.Result{}, validationf(err)
	}
	application, err := s.resolveApplication(ctx, applicationSlug)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.authorizeDelegation(ctx, caller, application.ID); err != nil {
		return idempotency.Result{}, err
	}
	request, err := buildRequest(caller, spec.op, applicationSlug, keyText, spec.path, spec.body)
	if err != nil {
		return idempotency.Result{}, err
	}
	oc, err := buildDelegationOutcomes(spec.resourceType, spec.resourceID, spec.okState)
	if err != nil {
		return idempotency.Result{}, fmt.Errorf("access: %s: %w", spec.op.id, err)
	}
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		st := s.storesOver(tx)
		if spec.removal != nil {
			rejected, err := s.guardLastOwner(txCtx, tx, application.ID, *spec.removal)
			if err != nil {
				if errors.Is(err, domain.ErrApplicationNotFound) {
					// The application was deleted between the outside
					// resolution and the handler: record the same 404 the
					// domain stores would raise.
					return oc.notFoundOutcome(), nil
				}
				return idempotency.Outcome{}, err
			}
			if rejected {
				// Write-free recorded rejection: the guard ran before any
				// domain write, so committing the 409 record commits
				// nothing but the record itself (ADR-0011 section 4).
				// Precision caveat (P2-008 R1): "write-free" means no
				// logical domain mutation. On SQLite the serialization
				// lock's no-op UPDATE physically rewrites the application
				// row (a physical write, not a logical change); the guard
				// itself performs no INSERT/UPDATE/DELETE against the
				// access tables.
				return idempotency.Outcome{
					Status:  409,
					Summary: oc.lastOwner,
					Failure: &idempotency.Failure{Code: codeResourceConflict, Retryable: false},
				}, nil
			}
		}
		if err := spec.run(txCtx, st, application.ID); err != nil {
			if outcome := mapMutationError(err, oc.outcomes); outcome != nil {
				return *outcome, nil
			}
			return idempotency.Outcome{}, err
		}
		// The audit append runs INSIDE the handler transaction: the
		// delegation and its audit event commit or roll back together, and
		// an append failure rolls the delegation back (fail closed — a
		// delegation that cannot be audited must not commit).
		if err := s.audit.AppendAccessAuditTx(txCtx, tx, AuditEvent{
			Action:          spec.action,
			ActorType:       actorType,
			ActorID:         caller.ID,
			ApplicationSlug: applicationSlug,
			TargetUserID:    spec.target.userID,
			RoleSlug:        spec.target.roleSlug,
			Scope:           spec.target.scope,
			IdempotencyKey:  keyText,
		}); err != nil {
			return idempotency.Outcome{}, fmt.Errorf("access: %s: audit delegation: %w", spec.op.id, err)
		}
		return idempotency.Outcome{Status: spec.okStatus, Summary: oc.ok}, nil
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	if !result.Replayed && result.Status < 400 && spec.invalidate != nil {
		spec.invalidate(application.ID)
	}
	return result, nil
}

// auditActorType maps the caller's subject kind onto the audit actor type
// constants. It fails closed: an unknown kind is an error rather than a raw
// string pass-through, so a wiring bug can never silently record a
// delegation under an unrecognized actor type (P2-003 round-1 review,
// quality minor 8). The caller subject is validated before the flow and
// executeDelegation resolves the actor type before the idempotency flow, so
// only the two known kinds ever reach the audit append.
func auditActorType(kind authz.SubjectKind) (string, error) {
	switch kind {
	case authz.SubjectUser:
		return AuditActorTypeUser, nil
	case authz.SubjectAPIKey:
		return AuditActorTypeAPIKey, nil
	default:
		return "", fmt.Errorf("access: unknown subject kind %q for audit actor", kind)
	}
}

// invalidateSubject drops the cached decision inputs of one user subject
// after a committed assignment or direct-grant mutation (AUTH-002).
func (s *DelegationService) invalidateSubject(userID string) {
	s.engine.InvalidateSubject(authz.Subject{Kind: authz.SubjectUser, ID: userID})
}

// invalidateApplication drops every cached grant set for the application
// after a committed role-definition mutation (AUTH-002).
func (s *DelegationService) invalidateApplication(applicationID string) {
	s.engine.InvalidateApplication(applicationID)
}

// guardLastOwner evaluates the AUTH-006 last-owner protection for one
// removal-capable mutation, entirely inside the handler transaction and
// before any domain write. It serializes concurrent delegation handlers per
// application (lockApplicationRow), reads the access structure, and rejects
// exactly when the application currently has at least one owner and the
// mutation's delta would leave it with zero. The guard is write-free apart
// from the serialization lock itself, so a rejection records an honest 409
// outcome. It returns domain.ErrApplicationNotFound when the application row
// is gone (deleted concurrently with the outside resolution).
func (s *DelegationService) guardLastOwner(ctx context.Context, tx *sql.Tx, applicationID string, rem removal) (bool, error) {
	if err := s.lockApplicationRow(ctx, tx, applicationID); err != nil {
		return false, err
	}
	snapshot, err := s.readAccessSnapshot(ctx, tx, applicationID)
	if err != nil {
		return false, err
	}
	if len(snapshot.owners()) == 0 {
		// No owner exists, so no removal can eliminate the last one; the
		// guard protects ownership, it does not mandate it.
		return false, nil
	}
	post := snapshot.apply(rem)
	return len(post.owners()) == 0, nil
}

// lockApplicationRow serializes the guard's read-modify-write against
// concurrent delegation handlers for the same application. On PostgreSQL a
// SELECT ... FOR UPDATE takes the per-application row lock (concurrent
// across applications) and READ COMMITTED re-reads fresh state after the
// wait. On SQLite, which has no FOR UPDATE, serialization comes from the
// adapter DSN's `_txlock=immediate`: BEGIN IMMEDIATE acquires the
// database-wide write lock at transaction begin, before any statement, so a
// concurrent waiter blocks on the busy_timeout and then re-reads fresh
// state instead of failing with a snapshot conflict. The no-op UPDATE below
// is therefore NOT the serialization mechanism — it is load-bearing only as
// an existence check (RowsAffected == 0 maps to ErrApplicationNotFound) and
// physically rewrites the row without logically changing it (P2-003 round-1
// review, perf M3/M4a). The branch follows the same backend-branching
// pattern internal/audit's appender uses for its chain head lock.
func (s *DelegationService) lockApplicationRow(ctx context.Context, tx *sql.Tx, applicationID string) error {
	if s.backend == contract.BackendPostgreSQL {
		var id string
		err := tx.QueryRowContext(ctx, s.backend.Rebind(
			"SELECT id FROM applications WHERE id = ? FOR UPDATE"), applicationID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrApplicationNotFound
		}
		if err != nil {
			return fmt.Errorf("access: lock application row: %w", err)
		}
		return nil
	}
	result, err := tx.ExecContext(ctx, s.backend.Rebind(
		"UPDATE applications SET id = id WHERE id = ?"), applicationID)
	if err != nil {
		return fmt.Errorf("access: lock application row: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("access: lock application row rows affected: %w", err)
	}
	if affected == 0 {
		return domain.ErrApplicationNotFound
	}
	return nil
}

// readAccessSnapshot reads the application's complete access structure
// inside the handler transaction: every direct grant and every role-expanded
// grant, the same two sources the engine's allow union evaluates.
func (s *DelegationService) readAccessSnapshot(ctx context.Context, tx *sql.Tx, applicationID string) (*accessSnapshot, error) {
	snapshot := &accessSnapshot{
		direct: make(map[string]map[string]struct{}),
		roles:  make(map[string]map[string]map[string]struct{}),
	}
	directRows, err := tx.QueryContext(ctx, s.backend.Rebind(
		"SELECT user_id, scope FROM application_grants WHERE application_id = ?"), applicationID)
	if err != nil {
		return nil, fmt.Errorf("access: read direct grants for last-owner guard: %w", err)
	}
	for directRows.Next() {
		var userID, scope string
		if err := directRows.Scan(&userID, &scope); err != nil {
			_ = directRows.Close()
			return nil, fmt.Errorf("access: scan direct grant for last-owner guard: %w", err)
		}
		set := snapshot.direct[userID]
		if set == nil {
			set = make(map[string]struct{})
			snapshot.direct[userID] = set
		}
		set[scope] = struct{}{}
	}
	if err := directRows.Err(); err != nil {
		_ = directRows.Close()
		return nil, fmt.Errorf("access: read direct grants for last-owner guard: %w", err)
	}
	if err := directRows.Close(); err != nil {
		return nil, fmt.Errorf("access: close direct grants for last-owner guard: %w", err)
	}
	roleRows, err := tx.QueryContext(ctx, s.backend.Rebind(
		`SELECT a.user_id, a.role_slug, g.scope
		 FROM application_role_assignments a
		 JOIN application_role_grants g
		   ON g.application_id = a.application_id AND g.role_slug = a.role_slug
		 WHERE a.application_id = ?`), applicationID)
	if err != nil {
		return nil, fmt.Errorf("access: read role grants for last-owner guard: %w", err)
	}
	for roleRows.Next() {
		var userID, roleSlug, scope string
		if err := roleRows.Scan(&userID, &roleSlug, &scope); err != nil {
			_ = roleRows.Close()
			return nil, fmt.Errorf("access: scan role grant for last-owner guard: %w", err)
		}
		roles := snapshot.roles[userID]
		if roles == nil {
			roles = make(map[string]map[string]struct{})
			snapshot.roles[userID] = roles
		}
		set := roles[roleSlug]
		if set == nil {
			set = make(map[string]struct{})
			roles[roleSlug] = set
		}
		set[scope] = struct{}{}
	}
	if err := roleRows.Err(); err != nil {
		_ = roleRows.Close()
		return nil, fmt.Errorf("access: read role grants for last-owner guard: %w", err)
	}
	if err := roleRows.Close(); err != nil {
		return nil, fmt.Errorf("access: close role grants for last-owner guard: %w", err)
	}
	return snapshot, nil
}

// CreateRole creates one application role through the safeguarded surface,
// optionally stamped from a Viewer/Translator/Maintainer/Owner template.
// The caller must hold access.manage on the application (AUTH-006); the
// caller need not hold any of the scopes the role bundles — delegation may
// grant powers the delegator does not personally hold. Success returns 201
// and appends one access.role.created audit event atomically.
func (s *DelegationService) CreateRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, slug, displayName, template string) (idempotency.Result, error) {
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
	body := map[string]any{"slug": slug, "displayName": displayName}
	if template != "" {
		body["template"] = template
	}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     201,
		action:       ActionRoleCreated,
		target:       auditTarget{roleSlug: slug},
		resourceType: resourceTypeRole,
		resourceID:   applicationSlug + "/" + slug,
		okState:      "created",
		path:         map[string]string{"applicationSlug": applicationSlug},
		body:         body,
		op:           operations[OperationCreateRole],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			if template != "" {
				_, err := st.roles.CreateFromTemplate(txCtx, applicationID, slug, displayName, parsedTemplate)
				return err
			}
			_, err := st.roles.Create(txCtx, applicationID, slug, displayName)
			return err
		},
	})
}

// DeleteRole deletes one role through the safeguarded surface. Because the
// deletion cascades to the role's grants and assignments, it is
// removal-capable: the last-owner guard rejects it when it would eliminate
// the application's last owner. Success returns 200 and appends one
// access.role.deleted audit event atomically.
func (s *DelegationService) DeleteRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	rem := removal{kind: removalDeleteRole, roleSlug: roleSlug}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleDeleted,
		target:       auditTarget{roleSlug: roleSlug},
		removal:      &rem,
		resourceType: resourceTypeRole,
		resourceID:   applicationSlug + "/" + roleSlug,
		okState:      "deleted",
		path:         map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug},
		op:           operations[OperationDeleteRole],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.Delete(txCtx, applicationID, roleSlug)
		},
		invalidate: s.invalidateApplication,
	})
}

// UpdateRoleDisplayName updates one role's mutable display name through the
// safeguarded surface. A display-name change alters no effective grants, so
// it is not removal-capable and needs no cache invalidation. Success returns
// 200 and appends one access.role.display_name_updated audit event
// atomically.
func (s *DelegationService) UpdateRoleDisplayName(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug, displayName string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := domain.ValidateDisplayName(displayName); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleDisplayNameUpdated,
		target:       auditTarget{roleSlug: roleSlug},
		resourceType: resourceTypeRole,
		resourceID:   applicationSlug + "/" + roleSlug,
		okState:      "updated",
		path:         map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug},
		body:         map[string]any{"displayName": displayName},
		op:           operations[OperationUpdateRoleDisplayName],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.UpdateDisplayName(txCtx, applicationID, roleSlug, displayName)
			return err
		},
	})
}

// AddRoleGrant bundles one scoped grant into an existing role through the
// safeguarded surface; every assignee gains the scope immediately. Adding
// power is not removal-capable, so no last-owner guard runs. The scope must
// satisfy the ADR-0028 vocabulary level rules. Success returns 200 and
// appends one access.role.grant_added audit event atomically.
func (s *DelegationService) AddRoleGrant(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string, scope domain.Scope) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleGrantAdded,
		target:       auditTarget{roleSlug: roleSlug, scope: string(scope)},
		resourceType: resourceTypeRoleGrant,
		resourceID:   applicationSlug + "/" + roleSlug,
		okState:      "granted",
		path:         map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug, "scope": string(scope)},
		op:           operations[OperationAddRoleGrant],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.AddGrant(txCtx, applicationID, roleSlug, scope)
			return err
		},
		invalidate: s.invalidateApplication,
	})
}

// RemoveRoleGrant removes one scoped grant from a role through the
// safeguarded surface; every assignee loses the scope unless another grant
// or role covers it. It is removal-capable: the last-owner guard rejects it
// when it would eliminate the application's last owner. Success returns 200
// and appends one access.role.grant_removed audit event atomically.
func (s *DelegationService) RemoveRoleGrant(ctx context.Context, caller authz.Subject, applicationSlug, keyText, roleSlug string, scope domain.Scope) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	rem := removal{kind: removalRemoveRoleGrant, roleSlug: roleSlug, scope: scope}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleGrantRemoved,
		target:       auditTarget{roleSlug: roleSlug, scope: string(scope)},
		removal:      &rem,
		resourceType: resourceTypeRoleGrant,
		resourceID:   applicationSlug + "/" + roleSlug,
		okState:      "revoked",
		path:         map[string]string{"applicationSlug": applicationSlug, "roleSlug": roleSlug, "scope": string(scope)},
		op:           operations[OperationRemoveRoleGrant],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.RemoveGrant(txCtx, applicationID, roleSlug, scope)
		},
		invalidate: s.invalidateApplication,
	})
}

// AssignRole assigns one existing role to one existing user through the
// safeguarded surface. Assigning power is not removal-capable. The caller
// may assign any role in the application, including roles bundling scopes
// they do not personally hold (AUTH-006). Success returns 200 and appends
// one access.role.assigned audit event atomically.
func (s *DelegationService) AssignRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleAssigned,
		target:       auditTarget{userID: userID, roleSlug: roleSlug},
		resourceType: resourceTypeRoleAssignment,
		resourceID:   applicationSlug + "/" + userID + "/" + roleSlug,
		okState:      "assigned",
		path:         map[string]string{"applicationSlug": applicationSlug, "userId": userID, "roleSlug": roleSlug},
		op:           operations[OperationAssignRole],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.roles.Assign(txCtx, applicationID, userID, roleSlug)
			return err
		},
		invalidate: func(string) { s.invalidateSubject(userID) },
	})
}

// UnassignRole removes one role assignment through the safeguarded surface.
// It is removal-capable: the last-owner guard rejects it when it would
// eliminate the application's last owner. Success returns 200 and appends
// one access.role.unassigned audit event atomically.
func (s *DelegationService) UnassignRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID, roleSlug string) (idempotency.Result, error) {
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	rem := removal{kind: removalUnassignRole, userID: userID, roleSlug: roleSlug}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionRoleUnassigned,
		target:       auditTarget{userID: userID, roleSlug: roleSlug},
		removal:      &rem,
		resourceType: resourceTypeRoleAssignment,
		resourceID:   applicationSlug + "/" + userID + "/" + roleSlug,
		okState:      "unassigned",
		path:         map[string]string{"applicationSlug": applicationSlug, "userId": userID, "roleSlug": roleSlug},
		op:           operations[OperationUnassignRole],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			return st.roles.Unassign(txCtx, applicationID, userID, roleSlug)
		},
		invalidate: func(string) { s.invalidateSubject(userID) },
	})
}

// GrantDirect issues one direct scoped grant to an existing user through the
// safeguarded surface, independent of any role. Issuing power is not
// removal-capable. The scope must satisfy the ADR-0028 vocabulary level
// rules; instance-flavored scopes are rejected here as request-validation
// failures before the idempotency flow (AUTH-006 instance-escalation
// prevention). Success returns 200 and appends one access.grant.issued audit
// event atomically.
func (s *DelegationService) GrantDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionGrantIssued,
		target:       auditTarget{userID: userID, scope: string(scope)},
		resourceType: resourceTypeGrant,
		resourceID:   applicationSlug + "/" + userID,
		okState:      "granted",
		path:         map[string]string{"applicationSlug": applicationSlug, "userId": userID, "scope": string(scope)},
		op:           operations[OperationGrantDirect],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			_, err := st.grants.Grant(txCtx, applicationID, userID, scope)
			return err
		},
		invalidate: func(string) { s.invalidateSubject(userID) },
	})
}

// RevokeDirect revokes one direct scoped grant from a user through the
// safeguarded surface. It is removal-capable: the last-owner guard rejects
// it when it would eliminate the application's last owner. Success returns
// 200 and appends one access.grant.revoked audit event atomically.
func (s *DelegationService) RevokeDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, userID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateUserID(userID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	rem := removal{kind: removalRevokeDirect, userID: userID, scope: scope}
	return s.executeDelegation(ctx, caller, applicationSlug, keyText, delegationSpec{
		okStatus:     200,
		action:       ActionGrantRevoked,
		target:       auditTarget{userID: userID, scope: string(scope)},
		removal:      &rem,
		resourceType: resourceTypeGrant,
		resourceID:   applicationSlug + "/" + userID,
		okState:      "revoked",
		path:         map[string]string{"applicationSlug": applicationSlug, "userId": userID, "scope": string(scope)},
		op:           operations[OperationRevokeDirect],
		run: func(txCtx context.Context, st stores, applicationID string) error {
			return st.grants.Revoke(txCtx, applicationID, userID, scope)
		},
		invalidate: func(string) { s.invalidateSubject(userID) },
	})
}
