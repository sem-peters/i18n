package applications

import "context"

// Audit action contracts (the application.* family), following the identity
// and translations package pattern (internal/identity/audit.go,
// internal/translations/audit.go). P2-013 defines the action contracts and
// emits them through the AuditRecorder port so the contract points are
// executable and the conformance suite can prove audit evidence with a
// recording implementation. Durable emission through the P1-005
// AuditAppender is wired by the audit package's bridge, exactly as
// audit/identity.go bridges the identity port. This package never imports
// internal/audit.
//
// Audit metadata is non-secret: the actor is the stable subject ID, the
// resource is identified by its slug (identifiers, never secret content),
// and ChangeCounts carries bounded counts only.
type AuditAction string

const (
	// ActionApplicationCreated records one application creation (DOM-003):
	// the application row, its revision metadata, and every explicitly
	// requested language, namespace, and environment committed in one
	// transaction. Metadata: changeCounts with the created structure counts
	// ("languages", "namespaces", "environments") and the resulting
	// structure revision.
	ActionApplicationCreated AuditAction = "application.created"
	// ActionInitialOwnerDesignated records the initial-Owner designation
	// (DOM-003, AUTH-010): the membership plus the complete
	// domain.FullApplicationGrantScopes set committed in the same
	// transaction as the creation. Metadata: changeCounts {"grants": "9"}
	// (the full application grant set size) and the designated owner's
	// stable user ID in the OwnerUserID field.
	ActionInitialOwnerDesignated AuditAction = "application.initial-owner.designated"
)

// AuditEvent is one contract-level application audit record. Every field is
// non-secret: identifiers and bounded counts only.
type AuditEvent struct {
	// Action is one of the AuditAction constants.
	Action AuditAction
	// ActorType is "user" or "api-key" (the authz subject kind).
	ActorType string
	// ActorID is the stable actor identifier (user ID or API-key ID).
	ActorID string
	// ApplicationSlug identifies the created application.
	ApplicationSlug string
	// OwnerUserID is the designated initial Owner's stable user ID
	// (populated for ActionInitialOwnerDesignated; empty otherwise).
	OwnerUserID string
	// StructureRevision is the application structure revision after the
	// creation advanced it (DOM-011); it binds the event to the revision
	// vector.
	StructureRevision int64
	// ChangeCounts carries bounded, non-secret change counts (for example
	// {"languages":"2","namespaces":"1","environments":"2"}).
	ChangeCounts map[string]string
	// IdempotencyKey is the API-008 ULID the triggering mutation carried.
	IdempotencyKey string
}

// AuditRecorder receives contract-level application audit events. The
// production wiring is the audit package's durable bridge; tests and the
// conformance suite use a recording implementation to prove the contract
// points fire. Replays never re-emit: the service calls RecordAudit only
// after a committed first execution.
//
// The call ctx is the triggering operation's context. Implementations MUST
// bound their work by it so a stalled sink can never hold a caller
// unboundedly (the same rule the identity AuditRecorder documents).
type AuditRecorder interface {
	RecordAudit(ctx context.Context, event AuditEvent)
}

// AuditRecorderFunc adapts a function to AuditRecorder.
type AuditRecorderFunc func(context.Context, AuditEvent)

// RecordAudit implements AuditRecorder.
func (f AuditRecorderFunc) RecordAudit(ctx context.Context, event AuditEvent) { f(ctx, event) }

// NoopAuditRecorder drops every event. It is NOT a silent default —
// NewService returns an error on nil Audit (P2-013 R2 quality M4, fail-fast
// for OPS-004). Tests that genuinely need no audit pass NoopAuditRecorder
// explicitly; the production composition root wires the durable
// ApplicationBridge from internal/audit.
var NoopAuditRecorder AuditRecorder = AuditRecorderFunc(func(context.Context, AuditEvent) {})
