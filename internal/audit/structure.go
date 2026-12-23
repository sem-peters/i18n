package audit

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/sempeters/i18n/internal/structure"
)

// StructureBridge adapts the durable Appender to the structure package's
// audit port (structure.AuditRecorder), so every committed application-
// structure mutation appends hash-chained audit events through the P1-005
// early durable AuditAppender (implementation plan P2-014; requirement
// OPS-004).
//
// The bridge lives in the audit package for the same reason IdentityBridge,
// TranslationBridge, ApplicationBridge, and AccessBridge do
// (internal/audit/identity.go, internal/audit/translations.go,
// internal/audit/applications.go, internal/audit/access.go): ADR-0002 permits
// internal/audit to depend on the service package's audit contract types,
// while the structure package depends only on its own port and never imports
// the audit implementation — the dependency is one-directional and acyclic.
//
// # Emission semantics (synchronous, best-effort, never fails the mutation)
//
// Structure mutations are LOW-VOLUME administrative operations (application,
// environment, namespace, and language management), unlike the high-volume
// translation writes that motivated the async TranslationBridge (ADR-0037
// section 4). The bridge therefore follows the synchronous ApplicationBridge
// posture: the structure port is the fire-and-forget shape (RecordAudit
// carries no error return) and the service calls it only AFTER the idempotency
// DoTx transaction has committed (internal/structure service.go runMutation):
// replays never re-emit, known-failure outcomes carry no event, and a
// rolled-back mutation never reaches the recorder at all. The bridge appends
// in its OWN transaction through Appender.Append and reports append failures
// through onError (logged in production) instead of returning them: an audit
// sink failure must never fail or roll back a committed mutation.
//
// # Event shape
//
// The durable event is application-scoped (scope_type "application",
// scope_id the application slug) with the caller as actor. The structure
// revision the mutation advanced to binds the event to the DOM-011 revision
// vector through the structure_revision column. The mutated resource
// identifier (environment/namespace slug or language locale) rides in the
// bounded change_counts map (non-secret identifier). No secret material is
// ever placed in an audit event.
type StructureBridge struct {
	appender *Appender
	// onError receives mapping and fire-and-forget append failures (the
	// AuditRecorder contract has no error return). The production wiring logs
	// them; tests capture them. Nil falls back to slog.Error.
	onError func(error)
}

// validStructureActions is the closed set of structure audit actions the
// structure package can emit. The bridge rejects any other action rather than
// stringifying it unvalidated, so a wiring bug fails closed instead of writing
// an unrecognized action into the durable chain (the same posture as
// validApplicationActions and validTranslationActions, ADR-0037).
var validStructureActions = map[structure.AuditAction]struct{}{
	structure.ActionEnvironmentCreated:    {},
	structure.ActionEnvironmentUpdated:    {},
	structure.ActionEnvironmentsReordered: {},
	structure.ActionNamespaceCreated:      {},
	structure.ActionNamespaceUpdated:      {},
	structure.ActionLanguageAdded:         {},
	structure.ActionLanguagesReordered:    {},
	structure.ActionSourceLocaleSet:       {},
	structure.ActionApplicationUpdated:    {},
}

// NewStructureBridge builds the bridge over appender. onError may be nil. A
// nil appender is a programmer error that panics at the composition root —
// the same convention as NewIdentityBridge, NewTranslationBridge,
// NewApplicationBridge, and NewAccessBridge.
func NewStructureBridge(appender *Appender, onError func(error)) *StructureBridge {
	if appender == nil {
		panic("audit: NewStructureBridge requires an appender")
	}
	return &StructureBridge{appender: appender, onError: onError}
}

// eventFromStructure maps one contract-level structure audit event onto the
// durable audit event. It fails closed on an unrecognized actor type or action
// (never stringified into the chain) and on an empty application slug.
//
// The actor type strings are the authz subject kinds ("user", "api-key"),
// which are exactly the ActorType* constants by construction
// (internal/structure sets ActorType from string(actor.Subject.Kind)). The
// structure revision is always applicable for the structure.* family — every
// action records the application structure revision observed after the
// mutation — so it is mapped unconditionally; the content revision is not
// applicable (structure mutations advance structure revisions only) and stays
// nil.
func eventFromStructure(event structure.AuditEvent) (Event, error) {
	switch event.ActorType {
	case ActorTypeUser, ActorTypeAPIKey:
	default:
		return Event{}, fmt.Errorf("audit: unknown structure audit actor type %q", event.ActorType)
	}
	if _, ok := validStructureActions[event.Action]; !ok {
		return Event{}, fmt.Errorf("audit: unknown structure audit action %q", event.Action)
	}
	if event.ApplicationSlug == "" {
		return Event{}, fmt.Errorf("audit: structure audit event %q lacks an application slug", event.Action)
	}
	// The mutated resource identifier and the operation's change counts share
	// the bounded change_counts map. The resource identity is written AFTER
	// the operation's counts so a count entry can never spoof it, and every
	// value is a non-secret identifier or bounded count. The appender's field
	// caps bound the map (64 entries, 256 bytes per value).
	changeCounts := make(map[string]string, len(event.ChangeCounts)+1)
	for key, value := range event.ChangeCounts {
		changeCounts[key] = value
	}
	if event.ResourceSlug != "" {
		changeCounts["resourceSlug"] = event.ResourceSlug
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

// RecordAudit implements structure.AuditRecorder: a durable, fire-and-forget
// append for the committed structure-mutation events. The append derives a
// bounded context from the caller's ctx (normally the HTTP request context):
// request cancellation propagates into the append instead of being ignored,
// and a stalled database can hold the caller for at most recordAuditTimeout
// (the same bound IdentityBridge.RecordAudit and ApplicationBridge.RecordAudit
// use). Mapping and append failures go to onError (logged in production)
// because the contract interface cannot return them and the triggering
// mutation has already committed — best-effort emission must never fail the
// mutation.
func (b *StructureBridge) RecordAudit(ctx context.Context, event structure.AuditEvent) {
	durable, err := eventFromStructure(event)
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

// report surfaces one mapping or append failure through onError, falling back
// to slog.Error when no handler is wired. The failure is never swallowed and
// never returned — the AuditRecorder contract has no error return and the
// triggering mutation has already committed.
func (b *StructureBridge) report(action structure.AuditAction, err error) {
	if b.onError != nil {
		b.onError(err)
		return
	}
	slog.Error("durable audit append failed", "action", string(action), "error", err)
}
