package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file implements the application-owned API-key administration surface
// of implementation plan P2-004 (requirements AUTH-004, AUTH-007, AUTH-008,
// API-008) as the APIKeyService: the safeguarded public surface for API-key
// lifecycle mutations (create, rotate, disable, enable, revoke) and API-key
// grant mutations (role assignment and direct grants).
//
// # Scope
//
// The APIKeyService mirrors the P2-003 DelegationService safeguards over the
// API-key operations:
//
//  1. Caller authorization (AUTH-007): the caller must hold the dedicated
//     access.manage grant on the TARGET application, decided by the P2-001
//     engine before the idempotency flow on EVERY call, including replays —
//     the same access-administration permission that guards role/grant
//     delegation (authorizeAccessManage). API keys are managed through
//     access-administration, never through application.manage or any other
//     management power (AUTH-005).
//  2. Same-application binding (AUTH-007): the application is resolved before
//     authorization and every mutation and the API-008 uniqueness scope bind
//     to that one application.
//  3. Durable audit (AUTH-007): every committed successful mutation appends
//     exactly one audit event through the AuditAppender port INSIDE the same
//     DoTx transaction, so the mutation and its audit event commit or roll
//     back together. Creation, rotation, scope change, disable/enable, and
//     revocation are all audited. Replays and recorded failures emit nothing.
//  4. Immediate enforcement (AUTH-008): the engine re-derives an API-key
//     subject's scopes through the domain read
//     (APIKeyStore.ListEffectiveScopesForAPIKey), which filters on the key's
//     lifecycle state — a revoked, disabled, or expired key resolves to zero
//     scopes regardless of its surviving grant rows (P2-004 round-1 F1). After
//     a committed grant, role, or state mutation the service invalidates the
//     engine's decision-input cache for the target subject, forcing that
//     state-aware re-derivation so scope and revocation changes take effect
//     immediately even with a warm cache. Expiry is enforced on the next
//     re-derivation (cache TTL or any invalidation), not by a background job.
//
// # Secret handling (AUTH-008, API-008)
//
// createAPIKey and rotateAPIKey are the only secret-producing operations.
// The raw secret is generated inside the DoTx handler (first execution only),
// returned to the executing leader through Outcome.FirstResponse — which the
// idempotency primitive NEVER stores — and the stored result summary carries
// secretRedacted:true with no secret material. A replay therefore returns
// only the non-secret status and metadata and never a reusable secret
// (API-008). Only the keyed HMAC-SHA-256 hash is persisted (AUTH-008); the
// domain.APIKeyStore owns generation, hashing, and authentication.
//
// # Relationship to the other access surfaces
//
// The service reuses the package's operation-registry machinery
// (deriveOperationShapes, buildRequestWithShape), ValidationError,
// RejectionError, the summary/outcomes helpers, the AuditAppender port, and
// the shared resolveApplicationShared/authorizeAccessManage safeguards, but
// keeps its OWN operation registry (apiKeyOperations) so the nine P2-002
// role/grant operations pinned by TestOperationRegistry are untouched. The
// last-owner guard does NOT apply here: it protects the last human USER
// owner, and API keys are a separate subject kind that the guard never
// counts, so revoking an API key or its grants cannot eliminate a user owner.
//
// # Dependencies
//
// The package depends on the standard library, internal/authz (engine and
// subject kinds), internal/canonical (CJSONv1 summaries and first responses),
// internal/domain (the APIKeyStore constructed over each handler transaction),
// internal/idempotency (the shared API-008 primitive), and the driver-neutral
// internal/storage/contract (backend identity). It defines no new audit
// implementation — emission runs through the same AuditAppender port the
// delegation surface uses.

// API-key operation names are the exact OpenAPI operationIds (ADR-0010) the
// future HTTP endpoints mount; they are part of the API-008 uniqueness scope
// and the canonical payload envelope.
const (
	OperationCreateAPIKey       = "createAPIKey"
	OperationRotateAPIKey       = "rotateAPIKey"
	OperationDisableAPIKey      = "disableAPIKey"
	OperationEnableAPIKey       = "enableAPIKey"
	OperationRevokeAPIKey       = "revokeAPIKey"
	OperationAssignAPIKeyRole   = "assignAPIKeyRole"
	OperationUnassignAPIKeyRole = "unassignAPIKeyRole"
	OperationGrantAPIKeyDirect  = "grantAPIKeyDirect"
	OperationRevokeAPIKeyDirect = "revokeAPIKeyDirect"
)

// apiKeyOperations is the pinned registry of the nine API-key administration
// mutations. It is deliberately separate from the P2-002 operations registry:
// the two surfaces share the envelope-construction code path
// (buildRequestWithShape) but pin their own contract shapes. Route templates
// follow the contract conventions — every mutation is path-identified and no
// DELETE carries a request body; the lifecycle actions (rotate, disable,
// enable, revoke) are action-style POSTs on the key resource because they
// change state rather than remove a row.
var apiKeyOperations = map[string]operation{
	OperationCreateAPIKey:       {OperationCreateAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys", []string{"name", "expiresAt"}},
	OperationRotateAPIKey:       {OperationRotateAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/rotate", nil},
	OperationDisableAPIKey:      {OperationDisableAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/disable", nil},
	OperationEnableAPIKey:       {OperationEnableAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/enable", nil},
	OperationRevokeAPIKey:       {OperationRevokeAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/revoke", nil},
	OperationAssignAPIKeyRole:   {OperationAssignAPIKeyRole, "PUT", "/v1/applications/{applicationSlug}/api-keys/{keyId}/roles/{roleSlug}", nil},
	OperationUnassignAPIKeyRole: {OperationUnassignAPIKeyRole, "DELETE", "/v1/applications/{applicationSlug}/api-keys/{keyId}/roles/{roleSlug}", nil},
	OperationGrantAPIKeyDirect:  {OperationGrantAPIKeyDirect, "PUT", "/v1/applications/{applicationSlug}/api-keys/{keyId}/grants/{scope}", nil},
	OperationRevokeAPIKeyDirect: {OperationRevokeAPIKeyDirect, "DELETE", "/v1/applications/{applicationSlug}/api-keys/{keyId}/grants/{scope}", nil},
}

// apiKeyOperationShapes derives the API-key operations' lookup data through
// the same deriveOperationShapes code path the P2-002 registry uses.
var apiKeyOperationShapes = deriveOperationShapes(apiKeyOperations)

// buildAPIKeyRequest constructs the API-008 request for one API-key mutation
// through the shared envelope-construction core, so the API-key surface and
// the role/grant surfaces can never drift on the uniqueness scope or payload
// hash.
func buildAPIKeyRequest(caller authz.Subject, op operation, applicationSlug, keyText string, path map[string]string, body map[string]any) (idempotency.Request, error) {
	shape, ok := apiKeyOperationShapes[op.id]
	if !ok {
		return idempotency.Request{}, validationf(fmt.Errorf("operation %s is not registered", op.id))
	}
	return buildRequestWithShape(caller, op, shape, applicationSlug, keyText, path, body)
}

// API-key audit actions (the access.api_key.* family), following the
// access.* family pattern. They are emitted through the same AuditAppender
// port as the delegation events; the durable bridge is internal/audit's
// AccessBridge. Audit metadata is non-secret: the target is the stable key ID,
// never a key secret.
const (
	// ActionAPIKeyCreated records one API-key creation (createAPIKey).
	ActionAPIKeyCreated AuditAction = "access.api_key.created"
	// ActionAPIKeyRotated records one API-key rotation (rotateAPIKey).
	ActionAPIKeyRotated AuditAction = "access.api_key.rotated"
	// ActionAPIKeyDisabled records one API-key disable (disableAPIKey).
	ActionAPIKeyDisabled AuditAction = "access.api_key.disabled"
	// ActionAPIKeyEnabled records one API-key re-enable (enableAPIKey).
	ActionAPIKeyEnabled AuditAction = "access.api_key.enabled"
	// ActionAPIKeyRevoked records one API-key revocation (revokeAPIKey).
	ActionAPIKeyRevoked AuditAction = "access.api_key.revoked"
	// ActionAPIKeyRoleAssigned records one API-key role assignment
	// (assignAPIKeyRole).
	ActionAPIKeyRoleAssigned AuditAction = "access.api_key.role_assigned"
	// ActionAPIKeyRoleUnassigned records one API-key role unassignment
	// (unassignAPIKeyRole).
	ActionAPIKeyRoleUnassigned AuditAction = "access.api_key.role_unassigned"
	// ActionAPIKeyGrantIssued records one API-key direct grant
	// (grantAPIKeyDirect).
	ActionAPIKeyGrantIssued AuditAction = "access.api_key.grant_issued"
	// ActionAPIKeyGrantRevoked records one API-key direct-grant revocation
	// (revokeAPIKeyDirect).
	ActionAPIKeyGrantRevoked AuditAction = "access.api_key.grant_revoked"
)

// Resource types used in the closed non-secret result summaries.
const (
	resourceTypeAPIKey               = "api-key"
	resourceTypeAPIKeyGrant          = "api-key-grant"
	resourceTypeAPIKeyRoleAssignment = "api-key-role-assignment"
)

// DefaultRotationOverlap is the default rotation-overlap window (AUTH-008: a
// short configurable overlap). A rotated key's previous secret authenticates
// until this window elapses, so clients can switch over without downtime. It
// is a service-level configuration; tests inject a known value.
const DefaultRotationOverlap = 5 * time.Minute

// APIKeyConfig carries the APIKeyService's injected dependencies as a named
// struct (the same ux-m8 rule the delegation surface established: positional
// parameter lists invite misordered wiring at the composition root).
type APIKeyConfig struct {
	// DB is the pool handle used to resolve the target application OUTSIDE
	// the idempotency flow, before authorization.
	DB domain.DBTX
	// Backend is the storage backend identity. It doubles as the placeholder
	// rebinder (contract.Backend satisfies domain.Rebinder).
	Backend contract.Backend
	// Engine is the P2-001 authorization engine that decides caller
	// authorization (access.manage on the target application) and whose
	// decision-input cache committed mutations invalidate.
	Engine *authz.Engine
	// Idempotency is the P2-001 shared API-008 primitive.
	Idempotency *idempotency.Service
	// Audit is the access audit port. It is REQUIRED: a mutation that cannot
	// be audited must not commit (AUTH-007).
	Audit AuditAppender
	// APIKeyHMACKey is the durable API-key HMAC key from the internal/secrets
	// store (NameAPIKeyHash). Only a keyed hash of a secret is ever persisted
	// (AUTH-008), so the key is required.
	APIKeyHMACKey []byte
	// RotationOverlap is the configurable rotation-overlap window (AUTH-008).
	// A negative value is rejected; zero selects DefaultRotationOverlap.
	RotationOverlap time.Duration
	// Now is the clock used for request-shape validation of expiresAt (the
	// domain stores carry their own clock through StoreOptions).
	Now func() time.Time
	// NewID generates the API-key ID pre-committed before the idempotency
	// flow so the result summary and audit event can name the key (quality
	// m8: no fallible summary construction inside the handler).
	NewID func() (string, error)
	// StoreOptions are the domain store options (clock, ID generator)
	// reused when a mutation builds the transaction-bound APIKeyStore inside
	// the idempotency DoTx handler.
	StoreOptions []domain.StoreOption
}

// APIKeyService is the safeguarded public API-key administration surface
// (P2-004). The zero value is not usable; construct one with NewAPIKeyService.
type APIKeyService struct {
	backend      contract.Backend
	engine       *authz.Engine
	idem         *idempotency.Service
	audit        AuditAppender
	hmacKey      []byte
	overlap      time.Duration
	now          func() time.Time
	newID        func() (string, error)
	storeOptions []domain.StoreOption
	applications *domain.ApplicationStore
}

// NewAPIKeyService builds the safeguarded API-key surface over the injected
// APIKeyConfig. It returns an error on nil required dependencies, which are
// programmer errors surfaced at the composition root.
func NewAPIKeyService(cfg APIKeyConfig) (*APIKeyService, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("access: NewAPIKeyService requires a database handle")
	}
	if cfg.Backend == "" {
		return nil, fmt.Errorf("access: NewAPIKeyService requires a backend")
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("access: NewAPIKeyService requires an authorization engine")
	}
	if cfg.Idempotency == nil {
		return nil, fmt.Errorf("access: NewAPIKeyService requires an idempotency service")
	}
	if cfg.Audit == nil {
		return nil, fmt.Errorf("access: NewAPIKeyService requires an audit appender (a mutation that cannot be audited must not commit)")
	}
	if len(cfg.APIKeyHMACKey) < domain.MinAPIKeyHMACKeyBytes {
		return nil, fmt.Errorf("access: NewAPIKeyService requires an API-key HMAC key of at least %d bytes (domain.MinAPIKeyHMACKeyBytes), so the keyed hash is strongly keyed", domain.MinAPIKeyHMACKeyBytes)
	}
	if cfg.RotationOverlap < 0 {
		return nil, fmt.Errorf("access: NewAPIKeyService requires a non-negative rotation overlap")
	}
	if cfg.NewID == nil {
		return nil, fmt.Errorf("access: NewAPIKeyService requires an ID generator")
	}
	overlap := cfg.RotationOverlap
	if overlap == 0 {
		overlap = DefaultRotationOverlap
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &APIKeyService{
		backend:      cfg.Backend,
		engine:       cfg.Engine,
		idem:         cfg.Idempotency,
		audit:        cfg.Audit,
		hmacKey:      append([]byte(nil), cfg.APIKeyHMACKey...),
		overlap:      overlap,
		now:          now,
		newID:        cfg.NewID,
		storeOptions: cfg.StoreOptions,
		applications: domain.NewApplicationStore(cfg.DB, cfg.Backend, cfg.StoreOptions...),
	}, nil
}

// RotationOverlap returns the configured rotation-overlap window.
func (s *APIKeyService) RotationOverlap() time.Duration { return s.overlap }

// validateAPIKeyID validates one target API-key ID's request shape: the same
// grammar as an authz subject ID ([A-Za-z0-9_-]{1,128}), so a validated ID is
// always usable both as an engine subject and as an ADR-0011 envelope path
// parameter. API-key IDs are ULIDs, which satisfy this grammar.
func validateAPIKeyID(keyID string) error {
	if keyID == "" {
		return validationf(fmt.Errorf("%w: api key id must not be empty", ErrInvalidAPIKeyID))
	}
	if len(keyID) > 128 {
		return validationf(fmt.Errorf("%w: api key id length %d exceeds 128 bytes", ErrInvalidAPIKeyID, len(keyID)))
	}
	for _, ch := range keyID {
		if !('a' <= ch && ch <= 'z') && !('A' <= ch && ch <= 'Z') && !('0' <= ch && ch <= '9') && ch != '_' && ch != '-' {
			return validationf(fmt.Errorf("%w: api key id character %q", ErrInvalidAPIKeyID, ch))
		}
	}
	return nil
}

// parseExpiresAt validates the optional expiresAt body field's request shape:
// empty means no expiration; otherwise it must be a valid RFC3339 timestamp in
// the future (checked against the service clock). It returns the parsed
// instant and its normalized RFC3339Nano UTC form for canonical hashing, so
// equivalent instants hash identically.
func (s *APIKeyService) parseExpiresAt(raw string) (*time.Time, string, error) {
	if raw == "" {
		return nil, "", nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, "", validationf(fmt.Errorf("%w: expiresAt is not a valid RFC3339 timestamp", domain.ErrInvalidDescriptor))
	}
	normalized := parsed.UTC()
	if !normalized.After(s.now()) {
		return nil, "", validationf(fmt.Errorf("%w: expiresAt must be in the future", domain.ErrInvalidDescriptor))
	}
	return &normalized, normalized.Format(time.RFC3339Nano), nil
}

// apiKeySpec is the static per-operation wiring for one safeguarded API-key
// mutation: the shared operation-registry entry, the envelope path and body,
// the recorded-outcome summary identity, the audit action and target, the
// domain mutation, and the post-commit cache invalidation.
type apiKeySpec struct {
	op             operation
	path           map[string]string
	body           map[string]any
	okStatus       int
	action         AuditAction
	targetAPIKeyID string
	targetRoleSlug string
	targetScope    string
	resourceType   string
	resourceID     string
	okState        string
	secret         bool // whether the operation produces a one-time secret
	// generateKeyID marks createAPIKey, the one operation that mints a fresh
	// key ULID. The ID is generated inside executeAPIKey AFTER caller
	// authorization (so a denied call never burns an ID) and resolved into
	// targetAPIKeyID/resourceID before the outcomes are built. Every other
	// operation names its target key in the request path (targetAPIKeyID).
	generateKeyID bool
	// run receives the resolved target key ID: the path-named ID for most
	// operations, the freshly generated ID for createAPIKey.
	run        func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) (firstResponse []byte, err error)
	invalidate func(keyID string)
}

// buildAPIKeyOutcomes precomputes the three summaries one API-key mutation
// can record, before the idempotency flow (quality m8). For secret-producing
// operations the success summary carries secretRedacted:true and no secret
// material, so a replay never returns a reusable secret (API-008).
func buildAPIKeyOutcomes(resourceType, resourceID, okState string, secret bool) (outcomes, error) {
	okFields := map[string]any{"resourceType": resourceType, "resourceId": resourceID, "state": okState}
	if secret {
		okFields["secretRedacted"] = true
	}
	ok, err := canonical.Marshal(okFields)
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

// mapAPIKeyMutationError classifies a domain sentinel from an API-key
// mutation into a recorded known-failure outcome over the precomputed
// summaries. It returns nil when err is not a known domain sentinel, in which
// case the caller propagates err (rolling the transaction back and following
// recovery) — infrastructure failures are never recorded as domain outcomes.
func mapAPIKeyMutationError(err error, oc outcomes) *idempotency.Outcome {
	var outcome idempotency.Outcome
	switch {
	case errors.Is(err, domain.ErrApplicationNotFound),
		errors.Is(err, domain.ErrAPIKeyNotFound),
		errors.Is(err, domain.ErrRoleNotFound),
		errors.Is(err, domain.ErrAPIKeyGrantNotFound),
		errors.Is(err, domain.ErrAPIKeyRoleAssignmentNotFound):
		outcome = oc.notFoundOutcome()
	case errors.Is(err, domain.ErrDuplicateAPIKeyGrant),
		errors.Is(err, domain.ErrDuplicateAPIKeyRoleAssignment),
		errors.Is(err, domain.ErrAPIKeyRevoked),
		errors.Is(err, domain.ErrAPIKeyDisabled),
		errors.Is(err, domain.ErrAPIKeyExpired):
		// Non-retryable conflict: the blocking state is deliberate (disabled,
		// revoked) or permanent (expired, duplicate), so re-sending the same
		// request cannot succeed without an intervening state change.
		outcome = idempotency.Outcome{
			Status:  409,
			Summary: oc.conflict,
			Failure: &idempotency.Failure{Code: codeResourceConflict, Retryable: false},
		}
	case errors.Is(err, domain.ErrAPIKeyRotationOverlap):
		// Transient cooldown conflict (ux-m1): the generated secret is
		// discarded, never returned (R2 quality-m1), and a retry after the
		// overlap window closes succeeds. Hint Retry-After with the accurate
		// remaining cooldown carried by the domain's RotationOverlapError
		// (R2 ux-m3), rounded up to whole seconds.
		retryAfter := 1
		var overlapErr *domain.RotationOverlapError
		if errors.As(err, &overlapErr) && overlapErr.RetryAfter > 0 {
			retryAfter = int(overlapErr.RetryAfter / time.Second)
			if overlapErr.RetryAfter%time.Second != 0 {
				retryAfter++
			}
			if retryAfter < 1 {
				retryAfter = 1
			}
		}
		outcome = idempotency.Outcome{
			Status:  409,
			Summary: oc.conflict,
			Failure: &idempotency.Failure{Code: codeResourceConflict, Retryable: true, RetryAfterSeconds: retryAfter},
		}
	case errors.Is(err, domain.ErrAPIKeyConcurrentRotation):
		// Transient race conflict (F2): the generated secret is discarded,
		// never returned, and a retry once the concurrent rotation settles
		// succeeds. Hint a near-term retry.
		outcome = idempotency.Outcome{
			Status:  409,
			Summary: oc.conflict,
			Failure: &idempotency.Failure{Code: codeResourceConflict, Retryable: true, RetryAfterSeconds: 1},
		}
	default:
		return nil
	}
	return &outcome
}

// executeAPIKey runs one safeguarded API-key mutation end to end:
// request-shape validation already done by the calling method, application
// resolution, caller authorization (access.manage on every call including
// replays), request construction, single-flight execution through the shared
// API-008 primitive with the atomic audit append inside the handler, and
// post-commit cache invalidation.
func (s *APIKeyService) executeAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText string, spec apiKeySpec) (idempotency.Result, error) {
	if err := caller.Validate(); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	// Resolve the audit actor type BEFORE the idempotency flow so an
	// unrecognized subject kind fails closed as a request-shape rejection
	// rather than reaching the audit append.
	actorType, err := auditActorType(caller.Kind)
	if err != nil {
		return idempotency.Result{}, validationf(err)
	}
	application, err := resolveApplicationShared(ctx, s.applications, applicationSlug)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := authorizeAccessManage(ctx, s.engine, caller, application.ID); err != nil {
		return idempotency.Result{}, err
	}
	// Resolve the target key ID AFTER caller authorization. Most operations
	// name the key in the request path (spec.targetAPIKeyID is pre-set);
	// createAPIKey mints a fresh ULID here so a denied call never burns an ID
	// (P2-004 round-1 coherence minor 5). On a replay the handler never runs
	// and a generated ID is simply discarded — the stored summary names the
	// original key.
	keyID := spec.targetAPIKeyID
	if spec.generateKeyID {
		generated, err := s.newID()
		if err != nil {
			return idempotency.Result{}, fmt.Errorf("access: %s: generate key id: %w", spec.op.id, err)
		}
		keyID = generated
		spec.targetAPIKeyID = generated
		spec.resourceID = applicationSlug + "/" + generated
	}
	request, err := buildAPIKeyRequest(caller, spec.op, applicationSlug, keyText, spec.path, spec.body)
	if err != nil {
		return idempotency.Result{}, err
	}
	oc, err := buildAPIKeyOutcomes(spec.resourceType, spec.resourceID, spec.okState, spec.secret)
	if err != nil {
		return idempotency.Result{}, fmt.Errorf("access: %s: %w", spec.op.id, err)
	}
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		keys := domain.NewAPIKeyStore(tx, s.backend, s.hmacKey, s.storeOptions...)
		firstResponse, err := spec.run(txCtx, keys, application.ID, keyID)
		if err != nil {
			if outcome := mapAPIKeyMutationError(err, oc); outcome != nil {
				return *outcome, nil
			}
			return idempotency.Outcome{}, err
		}
		// The audit append runs INSIDE the handler transaction: the mutation
		// and its audit event commit or roll back together, and an append
		// failure rolls the mutation back (fail closed).
		if err := s.audit.AppendAccessAuditTx(txCtx, tx, AuditEvent{
			Action:          spec.action,
			ActorType:       actorType,
			ActorID:         caller.ID,
			ApplicationSlug: applicationSlug,
			TargetAPIKeyID:  spec.targetAPIKeyID,
			RoleSlug:        spec.targetRoleSlug,
			Scope:           spec.targetScope,
			IdempotencyKey:  keyText,
		}); err != nil {
			return idempotency.Outcome{}, fmt.Errorf("access: %s: audit: %w", spec.op.id, err)
		}
		return idempotency.Outcome{
			Status:         spec.okStatus,
			Summary:        oc.ok,
			SecretRedacted: spec.secret,
			FirstResponse:  firstResponse,
		}, nil
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	if !result.Replayed && result.Status < 400 && spec.invalidate != nil {
		spec.invalidate(keyID)
	}
	return result, nil
}

// invalidateAPIKeySubject drops the cached decision inputs of one API-key
// subject after a committed grant, role, or state mutation (AUTH-002,
// AUTH-008 immediate enforcement).
func (s *APIKeyService) invalidateAPIKeySubject(keyID string) {
	s.engine.InvalidateSubject(authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID})
}

// apiKeyFirstResponse builds the one-time first-response payload for a
// secret-producing operation (createAPIKey, rotateAPIKey). It carries the raw
// secret exactly once alongside non-secret metadata; it is returned only to
// the executing leader through Outcome.FirstResponse and is NEVER stored or
// replayed (API-008). All fields derive from the just-persisted key and the
// freshly generated secret, so construction cannot fail on caller input.
func apiKeyFirstResponse(key domain.APIKey, secret string) ([]byte, error) {
	fields := map[string]any{
		"id":        key.ID,
		"name":      key.Name,
		"keyPrefix": key.KeyPrefix,
		"secret":    secret,
		"state":     string(key.State),
		"createdAt": key.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if key.ExpiresAt != nil {
		fields["expiresAt"] = key.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if key.RotatedAt != nil {
		fields["rotatedAt"] = key.RotatedAt.UTC().Format(time.RFC3339Nano)
	}
	raw, err := canonical.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("access: api key first response: %w", err)
	}
	return raw, nil
}

// APIKeyFirstResponse is the exported schema of the one-time first-response
// payload returned by the secret-producing operations (createAPIKey,
// rotateAPIKey). It carries the raw secret exactly once alongside non-secret
// metadata. The payload is returned only to the executing leader through
// Outcome.FirstResponse and is NEVER stored or replayed (API-008); a replay
// returns only the non-secret summary (secretRedacted:true). Timestamps are
// RFC3339Nano UTC strings; ExpiresAt and RotatedAt are empty when absent.
type APIKeyFirstResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	KeyPrefix string `json:"keyPrefix"`
	Secret    string `json:"secret"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	RotatedAt string `json:"rotatedAt,omitempty"`
}

// ParseAPIKeyFirstResponse decodes a one-time first-response payload produced
// by createAPIKey or rotateAPIKey into its exported schema (P2-004 round-1
// ux-m4), so HTTP adapters and tests need not hand-roll a parser. It returns
// an error when the payload is not valid JSON or is missing a required field,
// so a caller never mistakes a malformed payload for a usable secret.
func ParseAPIKeyFirstResponse(raw []byte) (APIKeyFirstResponse, error) {
	var response APIKeyFirstResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return APIKeyFirstResponse{}, fmt.Errorf("access: parse api key first response: %w", err)
	}
	if response.ID == "" || response.Secret == "" {
		return APIKeyFirstResponse{}, fmt.Errorf("access: parse api key first response: missing required field (id, secret)")
	}
	return response, nil
}

// CreateAPIKey creates one application-owned API key through the safeguarded
// surface (AUTH-007). The caller must hold access.manage on the application.
// The raw secret is generated inside the handler, returned exactly once in
// the first response, and never persisted — only its keyed hash is stored
// (AUTH-008). The optional expiresAt sets the key's expiration. Success
// returns 201 and appends one access.api_key.created audit event atomically.
// A replay returns only the non-secret summary (secretRedacted:true), never
// the secret (API-008).
func (s *APIKeyService) CreateAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText, name, expiresAtRaw string) (idempotency.Result, error) {
	if err := domain.ValidateDisplayName(name); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	expiresAt, expiresAtNormalized, err := s.parseExpiresAt(expiresAtRaw)
	if err != nil {
		return idempotency.Result{}, err
	}
	// The key ID is generated inside executeAPIKey after caller authorization
	// (generateKeyID), so a denied call never burns a ULID. On a replay the
	// handler never runs and the generated ID is discarded; the stored summary
	// names the original key.
	body := map[string]any{"name": name}
	if expiresAtNormalized != "" {
		body["expiresAt"] = expiresAtNormalized
	}
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:      201,
		action:        ActionAPIKeyCreated,
		resourceType:  resourceTypeAPIKey,
		okState:       "created",
		secret:        true,
		generateKeyID: true,
		path:          map[string]string{"applicationSlug": applicationSlug},
		body:          body,
		op:            apiKeyOperations[OperationCreateAPIKey],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			key, rawSecret, err := keys.CreateWithID(txCtx, keyID, applicationID, name, caller.ID, expiresAt)
			if err != nil {
				return nil, err
			}
			return apiKeyFirstResponse(key, rawSecret)
		},
		// A new key holds no cached grants, so no invalidation is needed.
	})
}

// RotateAPIKey rotates one API key's secret through the safeguarded surface
// (AUTH-008). The current hash moves to the rotation-overlap previous slot,
// valid for the configured overlap window, so both the old and new secrets
// authenticate during the overlap; afterwards only the new secret does. The
// new raw secret is returned exactly once in the first response. Success
// returns 200 and appends one access.api_key.rotated audit event atomically.
// A missing key records 404. A revoked, disabled, or expired key records 409
// — rotation never mints a secret that cannot authenticate (P2-004 round-1
// ux-m1). A rotation attempted while a previous secret is still inside its
// overlap window records a retryable 409 (the window doubles as a rotation
// cooldown so no valid secret is cut early), and a rotation that loses a
// concurrent-rotation race records a retryable 409 rather than orphaning the
// just-issued secret (round-1 F2). Rotation changes no grants, so no cache
// invalidation is needed.
func (s *APIKeyService) RotateAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + keyID
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyRotated,
		targetAPIKeyID: keyID,
		resourceType:   resourceTypeAPIKey,
		resourceID:     resourceID,
		okState:        "rotated",
		secret:         true,
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID},
		op:             apiKeyOperations[OperationRotateAPIKey],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			key, rawSecret, err := keys.Rotate(txCtx, applicationID, keyID, s.overlap)
			if err != nil {
				return nil, err
			}
			return apiKeyFirstResponse(key, rawSecret)
		},
	})
}

// DisableAPIKey moves one API key to the disabled state through the
// safeguarded surface (AUTH-008). A disabled key no longer authenticates; it
// can be re-enabled. Success returns 200 and appends one
// access.api_key.disabled audit event atomically. A missing key records 404;
// a revoked key records 409. The target subject's cached decision inputs are
// invalidated, forcing a re-derivation in which the domain read filters the
// disabled key to zero scopes — so the disable takes effect immediately at
// the authorization layer even with a warm cache (round-1 F1).
func (s *APIKeyService) DisableAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + keyID
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyDisabled,
		targetAPIKeyID: keyID,
		resourceType:   resourceTypeAPIKey,
		resourceID:     resourceID,
		okState:        "disabled",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID},
		op:             apiKeyOperations[OperationDisableAPIKey],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			return nil, keys.Disable(txCtx, applicationID, keyID)
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// EnableAPIKey moves one disabled API key back to the active state through
// the safeguarded surface (AUTH-008). Success returns 200 and appends one
// access.api_key.enabled audit event atomically. A missing key records 404; a
// revoked key records 409 (revocation is permanent); an expired key records
// 409 because re-enabling it would report success for a credential that still
// cannot authenticate (round-1 spec-minor-4).
func (s *APIKeyService) EnableAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + keyID
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyEnabled,
		targetAPIKeyID: keyID,
		resourceType:   resourceTypeAPIKey,
		resourceID:     resourceID,
		okState:        "enabled",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID},
		op:             apiKeyOperations[OperationEnableAPIKey],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			return nil, keys.Enable(txCtx, applicationID, keyID)
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// RevokeAPIKey permanently revokes one API key through the safeguarded
// surface (AUTH-008). After revocation neither the current nor a
// rotation-overlap previous secret authenticates: the domain retains the
// previous hash for the audit trail but the revoked state is checked first and
// dominates every other check, so both formerly valid secrets are rejected as
// revoked (round-1 spec-minor-1 — the hash is retained, not purged, but is
// inert). Success returns 200 and appends one access.api_key.revoked audit
// event atomically. A missing key records 404. The target subject's cached
// decision inputs are invalidated, forcing a re-derivation in which the domain
// read filters the revoked key to zero scopes — so revocation takes effect
// immediately at the authorization layer even with a warm cache (round-1 F1).
func (s *APIKeyService) RevokeAPIKey(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + keyID
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyRevoked,
		targetAPIKeyID: keyID,
		resourceType:   resourceTypeAPIKey,
		resourceID:     resourceID,
		okState:        "revoked",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID},
		op:             apiKeyOperations[OperationRevokeAPIKey],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			return nil, keys.Revoke(txCtx, applicationID, keyID)
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// AssignAPIKeyRole assigns one existing role to one API key through the
// safeguarded surface (AUTH-004); the key gains the role's scopes immediately
// through the engine's allow union. A duplicate assignment records a 409
// outcome; a missing key or role records 404. Success returns 200 and appends
// one access.api_key.role_assigned audit event atomically.
func (s *APIKeyService) AssignAPIKeyRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID, roleSlug string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	resourceID := applicationSlug + "/" + keyID + "/" + roleSlug
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyRoleAssigned,
		targetAPIKeyID: keyID,
		targetRoleSlug: roleSlug,
		resourceType:   resourceTypeAPIKeyRoleAssignment,
		resourceID:     resourceID,
		okState:        "assigned",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID, "roleSlug": roleSlug},
		op:             apiKeyOperations[OperationAssignAPIKeyRole],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			_, err := keys.AssignRole(txCtx, applicationID, keyID, roleSlug)
			return nil, err
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// UnassignAPIKeyRole removes one API-key role assignment through the
// safeguarded surface; the key loses the role's scopes immediately unless
// another grant or role covers them. A missing assignment records a 404
// outcome. Success returns 200 and appends one
// access.api_key.role_unassigned audit event atomically.
func (s *APIKeyService) UnassignAPIKeyRole(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID, roleSlug string) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	if err := domain.ValidateSlug(roleSlug); err != nil {
		return idempotency.Result{}, validationf(err)
	}
	resourceID := applicationSlug + "/" + keyID + "/" + roleSlug
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyRoleUnassigned,
		targetAPIKeyID: keyID,
		targetRoleSlug: roleSlug,
		resourceType:   resourceTypeAPIKeyRoleAssignment,
		resourceID:     resourceID,
		okState:        "unassigned",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID, "roleSlug": roleSlug},
		op:             apiKeyOperations[OperationUnassignAPIKeyRole],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			return nil, keys.UnassignRole(txCtx, applicationID, keyID, roleSlug)
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// GrantAPIKeyDirect issues one direct scoped grant to an API key through the
// safeguarded surface, independent of any role (AUTH-004). The scope must
// satisfy the ADR-0028 vocabulary level rules and is identified in the
// request path. A duplicate grant records a 409 outcome; a missing key
// records 404. Success returns 200 and appends one
// access.api_key.grant_issued audit event atomically.
func (s *APIKeyService) GrantAPIKeyDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	// The summary resourceID names the scope as well as the key so a
	// direct-grant outcome identifies which scope changed (P2-004 round-1
	// quality minor 5); the role-assignment ops already include the role slug.
	resourceID := applicationSlug + "/" + keyID + "/" + string(scope)
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyGrantIssued,
		targetAPIKeyID: keyID,
		targetScope:    string(scope),
		resourceType:   resourceTypeAPIKeyGrant,
		resourceID:     resourceID,
		okState:        "granted",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID, "scope": string(scope)},
		op:             apiKeyOperations[OperationGrantAPIKeyDirect],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			_, err := keys.Grant(txCtx, applicationID, keyID, scope)
			return nil, err
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}

// RevokeAPIKeyDirect revokes one direct scoped grant from an API key through
// the safeguarded surface; the loss takes effect immediately unless a role
// still covers the scope. The scope is identified in the request path; the
// DELETE carries no body. A missing grant records a 404 outcome. Success
// returns 200 and appends one access.api_key.grant_revoked audit event
// atomically.
func (s *APIKeyService) RevokeAPIKeyDirect(ctx context.Context, caller authz.Subject, applicationSlug, keyText, keyID string, scope domain.Scope) (idempotency.Result, error) {
	if err := validateAPIKeyID(keyID); err != nil {
		return idempotency.Result{}, err
	}
	if err := validateScopeShape(scope); err != nil {
		return idempotency.Result{}, err
	}
	resourceID := applicationSlug + "/" + keyID + "/" + string(scope)
	return s.executeAPIKey(ctx, caller, applicationSlug, keyText, apiKeySpec{
		okStatus:       200,
		action:         ActionAPIKeyGrantRevoked,
		targetAPIKeyID: keyID,
		targetScope:    string(scope),
		resourceType:   resourceTypeAPIKeyGrant,
		resourceID:     resourceID,
		okState:        "revoked",
		path:           map[string]string{"applicationSlug": applicationSlug, "keyId": keyID, "scope": string(scope)},
		op:             apiKeyOperations[OperationRevokeAPIKeyDirect],
		run: func(txCtx context.Context, keys *domain.APIKeyStore, applicationID, keyID string) ([]byte, error) {
			return nil, keys.RevokeGrant(txCtx, applicationID, keyID, scope)
		},
		invalidate: func(keyID string) { s.invalidateAPIKeySubject(keyID) },
	})
}
