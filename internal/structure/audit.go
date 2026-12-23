package structure

import "context"

// Audit action contracts (the structure.* family), following the identity,
// translations, and applications package pattern (internal/identity/audit.go,
// internal/translations/audit.go, internal/applications/audit.go). P2-014
// defines the action contracts and emits them through the AuditRecorder port
// so the contract points are executable and the conformance suite can prove
// audit evidence with a recording implementation. Durable emission through
// the P1-005 AuditAppender is wired by the audit package's StructureBridge,
// exactly as audit/applications.go bridges the applications port. This package
// never imports internal/audit.
//
// Audit metadata is non-secret: the actor is the stable subject ID, the
// resource is identified by its slug/locale (identifiers, never secret
// content), and ChangeCounts carries bounded counts only.
type AuditAction string

const (
	// ActionEnvironmentCreated records one environment creation (DOM-006): the
	// environment row appended to the linear order with zero keys and values,
	// advancing the application structure revision. Metadata: the environment
	// slug and the resulting structure revision.
	ActionEnvironmentCreated AuditAction = "structure.environment.created"
	// ActionEnvironmentUpdated records one environment display-name update
	// (DOM-002). Display metadata changes do NOT advance the structure revision
	// (DOM-011, ADR-0017). Metadata: the environment slug.
	ActionEnvironmentUpdated AuditAction = "structure.environment.updated"
	// ActionEnvironmentsReordered records one linear environment reorder
	// (DOM-006, DOM-011): it changes future immediate-predecessor resolution
	// and increments the structure revision, leaving exportStructureHash
	// unchanged. Metadata: the resulting structure revision.
	ActionEnvironmentsReordered AuditAction = "structure.environment.reordered"
	// ActionNamespaceCreated records one namespace creation (DOM-005): the
	// namespace row that automatically exists in every current and future
	// environment. Metadata: the namespace slug and the resulting structure
	// revision.
	ActionNamespaceCreated AuditAction = "structure.namespace.created"
	// ActionNamespaceUpdated records one namespace display-name update
	// (DOM-002). Metadata: the namespace slug.
	ActionNamespaceUpdated AuditAction = "structure.namespace.updated"
	// ActionLanguageAdded records one language add (DOM-004): the locale
	// appended to the ordered language list, available in every environment
	// with missing values. Metadata: the locale and the resulting structure
	// revision.
	ActionLanguageAdded AuditAction = "structure.language.added"
	// ActionLanguagesReordered records one ordered locale-list reorder
	// (DOM-004, DOM-011): it changes display/export order and increments the
	// structure revision. Metadata: the resulting structure revision.
	ActionLanguagesReordered AuditAction = "structure.language.reordered"
	// ActionSourceLocaleSet records one default-source reassignment (DOM-004):
	// it increments the structure revision without changing
	// exportStructureHash. Metadata: the new source locale and the resulting
	// structure revision.
	ActionSourceLocaleSet AuditAction = "structure.language.source-set"
	// ActionApplicationUpdated records one application display-name update
	// (DOM-002). Metadata: the application slug.
	ActionApplicationUpdated AuditAction = "structure.application.updated"
)

// AuditEvent is one contract-level structure audit record. Every field is
// non-secret: identifiers and bounded counts only.
type AuditEvent struct {
	// Action is one of the AuditAction constants.
	Action AuditAction
	// ActorType is "user" or "api-key" (the authz subject kind).
	ActorType string
	// ActorID is the stable actor identifier (user ID or API-key ID).
	ActorID string
	// ApplicationSlug identifies the application the mutation targeted.
	ApplicationSlug string
	// ResourceSlug identifies the mutated structure resource (the environment
	// or namespace slug, the language locale, or the application slug for
	// ActionApplicationUpdated; empty for collection-wide reorders).
	ResourceSlug string
	// StructureRevision is the application structure revision observed after
	// the mutation (DOM-011); it binds the event to the revision vector.
	// Mutations that advance the structure revision (creations, reorders,
	// language add, source reassignment) record the advanced value;
	// display-name updates never advance it (DOM-011, ADR-0017) and record
	// the current value.
	StructureRevision int64
	// ChangeCounts carries bounded, non-secret change counts (for example
	// {"environments": "3"} for a reorder).
	ChangeCounts map[string]string
	// IdempotencyKey is the API-008 ULID the triggering mutation carried.
	IdempotencyKey string
}

// AuditRecorder receives contract-level structure audit events. The
// production wiring is the audit package's durable StructureBridge; tests and
// the conformance suite use a recording implementation to prove the contract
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
// NewService returns an error on nil Audit (fail-fast for OPS-004). Tests
// that genuinely need no audit pass NoopAuditRecorder explicitly; the
// production composition root wires the durable StructureBridge from
// internal/audit.
var NoopAuditRecorder AuditRecorder = AuditRecorderFunc(func(context.Context, AuditEvent) {})
