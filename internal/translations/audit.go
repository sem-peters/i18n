package translations

import (
	"context"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
)

// Audit action contracts (the translation.* family), following the identity
// package's P1-003 pattern (internal/identity/audit.go). P2-007 defines the
// action contracts and emits them through the AuditRecorder port so the
// contract points are executable and the conformance suite can prove audit
// evidence with a recording implementation. Durable emission through the
// P1-005 AuditAppender — operation-level mutation auditing with actor, scope,
// revision, and change counts — is delivered by the audit package's
// TranslationBridge (internal/audit/translations.go, P2-012, ADR-0037),
// exactly as audit/identity.go bridges the identity port; the P2-014
// composition root will inject it (no production composition root mounts the
// translation service yet). This package never imports internal/audit.
//
// Audit metadata is non-secret: the actor is the stable subject ID, the
// resource is identified by its slugs and key (identifiers, never value
// content), and AuditChangeCounts carries bounded counts only. Translation
// VALUE bytes are never placed in an audit event.
type AuditAction string

const (
	// ActionKeyCreated records environment-local key presence being created
	// (DOM-007). Metadata: changeCounts {"created":"1"}. Emitted only when a
	// presence row is actually inserted; an already-present key is an
	// actual-change no-op and records nothing.
	ActionKeyCreated AuditAction = "translation.key.created"
	// ActionKeyDeleted records the integrated environment-local key deletion
	// (DOM-010): presence plus every value under the key removed in one
	// environment. Metadata: the environment content revision the deletion
	// advanced to (read under the revision-row lock, so exact). The
	// authoritative DOM-010 impact count belongs to P7-006's confirmation flow
	// (round-1 quality-m3: a service-side pre-count would be stale under
	// concurrency and is deliberately not recorded here).
	ActionKeyDeleted AuditAction = "translation.key.deleted"
	// ActionValueWritten records one exact value being supplied (DOM-008),
	// whether it inserted or updated. Metadata: the resulting per-value
	// version and the environment content revision.
	ActionValueWritten AuditAction = "translation.value.written"
	// ActionValueDeleted records one value returning to missing (DOM-009,
	// DOM-010 storage effect): the value row is removed while key presence
	// remains. Metadata: changeCounts {"deleted":"1"} and the environment
	// content revision.
	ActionValueDeleted AuditAction = "translation.value.deleted"
	// ActionBulkUpserted records one atomic canonical bulk upsert (P3-005,
	// API-004): the whole batch committed or rolled back as one unit.
	// Metadata: AuditChangeCounts carries the bounded batch deltas
	// ({"createdKeys":"n","createdValues":"n","modifiedValues":"n",
	// "deletedValues":"n","unchangedValues":"n"}) and the environment
	// content revision after the batch advanced it. NamespaceSlug, Key, and
	// Locale are empty — one batch spans many namespaces, keys, and locales;
	// the bounded counts are the truthful aggregate the store reports.
	ActionBulkUpserted AuditAction = "translation.bulk.upserted"
)

// Audit actor types recorded for the translation caller. They match the
// audit package's ActorTypeUser/ActorTypeAPIKey constants and the authz
// subject kinds, so the durable bridge maps them one-to-one — the same
// pattern as internal/access/delegation.go (P2-012 round-1 quality minor 1:
// the contract defines its own constants instead of borrowing the audit
// package's).
const (
	AuditActorTypeUser   = "user"
	AuditActorTypeAPIKey = "api-key"
)

// auditActorType maps the caller's subject kind onto the audit actor type
// constants. It fails closed: an unknown kind is an error rather than a raw
// string pass-through, so a wiring bug can never silently record a translation
// write under an unrecognized actor type. Every public flow validates the
// actor subject first (Actor.Validate rejects unknown kinds), so only the two
// known kinds ever reach the audit event construction; the error return keeps
// the mapping total and honest for future callers.
func auditActorType(kind authz.SubjectKind) (string, error) {
	switch kind {
	case authz.SubjectUser:
		return AuditActorTypeUser, nil
	case authz.SubjectAPIKey:
		return AuditActorTypeAPIKey, nil
	default:
		return "", fmt.Errorf("translations: unknown subject kind %q for audit actor", kind)
	}
}

// AuditEvent is one contract-level translation audit record. Every field is
// non-secret: identifiers and bounded counts only, never value content.
type AuditEvent struct {
	// Action is one of the AuditAction constants.
	Action AuditAction
	// ActorType is AuditActorTypeUser or AuditActorTypeAPIKey.
	ActorType string
	// ActorID is the stable actor identifier (user ID or API-key ID).
	ActorID string
	// ApplicationSlug, EnvironmentSlug, NamespaceSlug, Key, and Locale
	// identify the affected resource. Locale is empty for key-level events.
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	Locale          string
	// ContentRevision is the environment content revision after the mutation
	// advanced it (DOM-011); it binds the event to the revision vector.
	ContentRevision int64
	// AuditChangeCounts carries bounded, non-secret change counts (for example
	// {"deletedValues":"3"}). It is named to stay distinct from the wire
	// summary's ChangeCounts struct (service.go) — P2-009 round-2 finding G.
	AuditChangeCounts map[string]string
	// IdempotencyKey is the API-008 ULID the triggering mutation carried.
	IdempotencyKey string
}

// AuditRecorder receives contract-level translation audit events. The
// production wiring will be the audit package's durable TranslationBridge
// (internal/audit/translations.go, P2-012), injected by the P2-014 composition
// root; tests and the conformance suite use a recording implementation to
// prove the contract points fire. Replays never re-emit: the service calls
// RecordAudit only after a committed first execution.
//
// The call ctx is the triggering operation's context. Implementations MUST
// bound their work so a stalled sink can never hold a caller unboundedly. The
// durable TranslationBridge deliberately does NOT derive its append context
// from this ctx: it enqueues without blocking and bounds each background
// append with its own timeout, because the mutation has already committed and
// audit durability must not depend on the request's lifetime (P2-012 round-1
// M1, ADR-0037 section 3).
type AuditRecorder interface {
	RecordAudit(ctx context.Context, event AuditEvent)
}

// AuditRecorderFunc adapts a function to AuditRecorder.
type AuditRecorderFunc func(context.Context, AuditEvent)

// RecordAudit implements AuditRecorder.
func (f AuditRecorderFunc) RecordAudit(ctx context.Context, event AuditEvent) { f(ctx, event) }

// NoopAuditRecorder drops every event. It is the default for unwired
// composition roots and tests; the P2-014 composition root will inject the
// audit package's durable TranslationBridge (P2-012).
var NoopAuditRecorder AuditRecorder = AuditRecorderFunc(func(context.Context, AuditEvent) {})
