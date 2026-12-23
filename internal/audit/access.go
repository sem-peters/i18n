package audit

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/sempeters/i18n/internal/access"
)

// AccessBridge adapts the durable Appender to the access package's
// delegation audit port (access.AuditAppender), so every committed
// delegation mutation appends one hash-chained audit event inside the same
// database transaction (implementation plan P2-003; requirements AUTH-006,
// OPS-004).
//
// The bridge lives in the audit package for the same reason IdentityBridge
// does (internal/audit/identity.go): ADR-0002 permits internal/audit to
// depend on the service package's audit contract types, while the access
// package depends only on its own port and never imports the audit
// implementation — the dependency is one-directional and acyclic.
//
// The append is transactional (AppendTx): the delegation mutation, its
// completed API-008 idempotency record, and this audit event commit or roll
// back together inside the idempotency DoTx handler. An append failure
// therefore rolls the delegation back — a delegation that cannot be audited
// does not commit (fail closed).
type AccessBridge struct {
	appender *Appender
}

// NewAccessBridge builds the bridge over appender. It panics on a nil
// appender, which is a programmer error at the composition root.
func NewAccessBridge(appender *Appender) *AccessBridge {
	if appender == nil {
		panic("audit: NewAccessBridge requires an appender")
	}
	return &AccessBridge{appender: appender}
}

// validAccessActions is the closed set of delegation audit actions the
// access package can emit. The bridge rejects any other action rather than
// stringifying it unvalidated, so a wiring bug fails closed instead of
// writing an unrecognized action into the durable chain (P2-003 round-1
// review, quality minor 6 — the actor type was already rejected; the action
// now is too).
var validAccessActions = map[access.AuditAction]struct{}{
	access.ActionRoleCreated:            {},
	access.ActionRoleDeleted:            {},
	access.ActionRoleDisplayNameUpdated: {},
	access.ActionRoleGrantAdded:         {},
	access.ActionRoleGrantRemoved:       {},
	access.ActionRoleAssigned:           {},
	access.ActionRoleUnassigned:         {},
	access.ActionGrantIssued:            {},
	access.ActionGrantRevoked:           {},
	// P2-004 API-key administration actions (AUTH-007).
	access.ActionAPIKeyCreated:        {},
	access.ActionAPIKeyRotated:        {},
	access.ActionAPIKeyDisabled:       {},
	access.ActionAPIKeyEnabled:        {},
	access.ActionAPIKeyRevoked:        {},
	access.ActionAPIKeyRoleAssigned:   {},
	access.ActionAPIKeyRoleUnassigned: {},
	access.ActionAPIKeyGrantIssued:    {},
	access.ActionAPIKeyGrantRevoked:   {},
}

// AppendAccessAuditTx implements access.AuditAppender: it maps the
// contract-level delegation event onto the durable audit event and appends
// it inside the caller's transaction.
//
// The event is application-scoped (scope_type "application", scope_id the
// application slug) with the caller as actor. The operation's target
// identifiers ride in the bounded change_counts map — non-secret values
// only, never credentials or translation content (ADR-0018 section 6). An
// unknown actor type is rejected rather than silently recorded as a system
// actor: the access package only ever emits its two known kinds, so any
// other value is a wiring bug that must fail closed.
func (b *AccessBridge) AppendAccessAuditTx(ctx context.Context, tx *sql.Tx, event access.AuditEvent) error {
	var actorType string
	switch event.ActorType {
	case access.AuditActorTypeUser:
		actorType = ActorTypeUser
	case access.AuditActorTypeAPIKey:
		actorType = ActorTypeAPIKey
	default:
		return fmt.Errorf("audit: unknown access audit actor type %q", event.ActorType)
	}
	if _, ok := validAccessActions[event.Action]; !ok {
		return fmt.Errorf("audit: unknown access audit action %q", event.Action)
	}
	changeCounts := make(map[string]string, 4)
	if event.TargetUserID != "" {
		changeCounts["targetUser"] = event.TargetUserID
	}
	if event.TargetAPIKeyID != "" {
		// P2-004: the stable API-key ID, never a key secret.
		changeCounts["apiKey"] = event.TargetAPIKeyID
	}
	if event.RoleSlug != "" {
		changeCounts["role"] = event.RoleSlug
	}
	if event.Scope != "" {
		changeCounts["scope"] = event.Scope
	}
	_, err := b.appender.AppendTx(ctx, tx, Event{
		ActorType:      actorType,
		ActorID:        event.ActorID,
		ScopeType:      ScopeTypeApplication,
		ScopeID:        event.ApplicationSlug,
		Action:         string(event.Action),
		IdempotencyKey: event.IdempotencyKey,
		ChangeCounts:   changeCounts,
	})
	if err != nil {
		return fmt.Errorf("audit: append access delegation event %q: %w", event.Action, err)
	}
	return nil
}
