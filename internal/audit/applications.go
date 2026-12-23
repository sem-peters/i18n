package audit

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/sempeters/i18n/internal/applications"
)

// ApplicationBridge adapts the durable Appender to the applications
// package's creation audit port (applications.AuditRecorder), so every
// committed application creation appends hash-chained audit events through
// the P1-005 early durable AuditAppender (implementation plan P2-013;
// requirement OPS-004).
//
// The bridge lives in the audit package for the same reason IdentityBridge,
// TranslationBridge, and AccessBridge do (internal/audit/identity.go,
// internal/audit/translations.go, internal/audit/access.go): ADR-0002
// permits internal/audit to depend on the service package's audit contract
// types, while the applications package depends only on its own port and
// never imports the audit implementation — the dependency is
// one-directional and acyclic.
//
// # Emission semantics (best-effort, never fails the mutation)
//
// The applications port is the fire-and-forget shape (RecordAudit carries
// no error return) and the service calls it only AFTER the idempotency DoTx
// transaction has committed (internal/applications service.go
// CreateApplication): replays never re-emit, known-failure outcomes carry
// no event, and a rolled-back creation never reaches the recorder at all.
// The bridge therefore appends in its OWN transaction through
// Appender.Append — the same fire-and-forget posture as
// TranslationBridge.RecordAudit — and reports append failures through
// onError (logged in production) instead of returning them: an audit sink
// failure must never fail or roll back a committed creation.
//
// # Event shape
//
// The durable event is application-scoped (scope_type "application",
// scope_id the application slug) with the caller as actor. The structure
// revision the creation advanced to binds the event to the DOM-011 revision
// vector through the structure_revision column. The initial Owner's stable
// user ID rides in the bounded change_counts map (non-secret identifier,
// ADR-0018 section 6). No secret material is ever placed in an audit event.
type ApplicationBridge struct {
	appender *Appender
	// onError receives mapping and fire-and-forget append failures (the
	// AuditRecorder contract has no error return). The production wiring logs
	// them; tests capture them. Nil falls back to slog.Error.
	onError func(error)
}

// validApplicationActions is the closed set of application audit actions
// the applications package can emit. The bridge rejects any other action
// rather than stringifying it unvalidated, so a wiring bug fails closed
// instead of writing an unrecognized action into the durable chain (the
// same posture as validTranslationActions, ADR-0037).
var validApplicationActions = map[applications.AuditAction]struct{}{
	applications.ActionApplicationCreated:     {},
	applications.ActionInitialOwnerDesignated: {},
}

// NewApplicationBridge builds the bridge over appender. onError may be nil.
// A nil appender is a programmer error that panics at the composition root —
// the same convention as NewIdentityBridge, NewTranslationBridge, and
// NewAccessBridge.
func NewApplicationBridge(appender *Appender, onError func(error)) *ApplicationBridge {
	if appender == nil {
		panic("audit: NewApplicationBridge requires an appender")
	}
	return &ApplicationBridge{appender: appender, onError: onError}
}

// eventFromApplication maps one contract-level application audit event onto
// the durable audit event. It fails closed on an unrecognized actor type or
// action (never stringified into the chain) and on an empty application
// slug.
//
// The actor type strings are the authz subject kinds ("user", "api-key"),
// which are exactly the ActorType* constants by construction
// (internal/applications sets ActorType from string(actor.Subject.Kind)).
// The structure revision is always applicable for the application.* family
// — every action records the application structure revision after the
// creation — so it is mapped unconditionally; the content revision is not
// applicable (application creation advances structure revisions only) and
// stays nil.
func eventFromApplication(event applications.AuditEvent) (Event, error) {
	switch event.ActorType {
	case ActorTypeUser, ActorTypeAPIKey:
	default:
		return Event{}, fmt.Errorf("audit: unknown application audit actor type %q", event.ActorType)
	}
	if _, ok := validApplicationActions[event.Action]; !ok {
		return Event{}, fmt.Errorf("audit: unknown application audit action %q", event.Action)
	}
	if event.ApplicationSlug == "" {
		return Event{}, fmt.Errorf("audit: application audit event %q lacks an application slug", event.Action)
	}
	// The initial Owner's user ID and the operation's change counts share
	// the bounded change_counts map. The owner identity is written AFTER
	// the operation's counts so a count entry can never spoof it, and every
	// value is a non-secret identifier or bounded count. The appender's
	// field caps bound the map (64 entries, 256 bytes per value).
	changeCounts := make(map[string]string, len(event.ChangeCounts)+1)
	for key, value := range event.ChangeCounts {
		changeCounts[key] = value
	}
	if event.OwnerUserID != "" {
		changeCounts["ownerUserId"] = event.OwnerUserID
	}
	structureRevision := event.StructureRevision
	return Event{
		ActorType:         event.ActorType,
		ActorID:           event.ActorID,
		ScopeType:         ScopeTypeApplication,
		ScopeID:           event.ApplicationSlug,
		Action:            string(event.Action),
		IdempotencyKey:    event.IdempotencyKey,
		StructureRevision: &structureRevision,
		ChangeCounts:      changeCounts,
	}, nil
}

// RecordAudit implements applications.AuditRecorder: a durable,
// fire-and-forget append for the committed application-creation events. The
// append derives a bounded context from the caller's ctx (normally the HTTP
// request context): request cancellation propagates into the append instead
// of being ignored, and a stalled database can hold the caller for at most
// recordAuditTimeout (the same bound IdentityBridge.RecordAudit uses).
// Mapping and append failures go to onError (logged in production) because
// the contract interface cannot return them and the triggering creation has
// already committed — best-effort emission must never fail the mutation.
func (b *ApplicationBridge) RecordAudit(ctx context.Context, event applications.AuditEvent) {
	durable, err := eventFromApplication(event)
	if err != nil {
		b.report(event.Action, err)
		return
	}
	bounded, cancel := context.WithTimeout(ctx, recordAuditTimeout)
	defer cancel()
	if _, err := b.appender.Append(bounded, durable); err != nil {
		b.report(event.Action, err)
	}
}

// report surfaces one mapping or append failure through onError, falling
// back to slog.Error when no handler is wired. The failure is never
// swallowed and never returned — the AuditRecorder contract has no error
// return and the triggering creation has already committed.
func (b *ApplicationBridge) report(action applications.AuditAction, err error) {
	if b.onError != nil {
		b.onError(err)
		return
	}
	slog.Error("durable audit append failed", "action", string(action), "error", err)
}
