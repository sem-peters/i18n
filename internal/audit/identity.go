package audit

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/sempeters/i18n/internal/identity"
)

// recordAuditTimeout bounds one durable append. The identity bridge's
// fire-and-forget appends run synchronously on the request path, so without a
// bound a stalled database would hold handler goroutines unboundedly; the
// translation bridge's background appender uses the same bound per queued
// append (round-2 I: the constant is shared, not request-path-specific).
// Five seconds is well above normal append latency and well below any
// request-level timeout.
const recordAuditTimeout = 5 * time.Second

// IdentityBridge adapts the durable Appender to the identity package's audit
// ports: the fire-and-forget identity.AuditRecorder (login, session, and OIDC
// contract events) and the transactional identity.TxAuditAppender (the
// bootstrap/recovery minimal append that must commit atomically with the
// identity mutation, ADR-0018 section 6).
//
// The bridge lives in the audit package because ADR-0002 permits internal/audit
// to depend on domain audit types (the identity package owns the
// identity.* action contracts and the AuditEvent type), while the identity
// package depends only on its own ports and never imports the audit
// implementation — the dependency is one-directional and acyclic.
type IdentityBridge struct {
	appender *Appender
	// onError receives fire-and-forget append failures (the AuditRecorder
	// contract has no error return). The production wiring logs them; tests
	// capture them. Nil falls back to slog.Error (P2-012 round-1 quality
	// minor 5 / UX minor 4: an earlier comment claimed nil dropped the error,
	// which the code contradicts).
	onError func(error)
}

// NewIdentityBridge builds the bridge over appender. onError may be nil. A
// nil appender is a programmer error that panics at the composition root —
// the same convention as NewAccessBridge (P2-003 round-1 review, quality
// minor 2: the audit bridges now share one nil-dependency convention).
func NewIdentityBridge(appender *Appender, onError func(error)) *IdentityBridge {
	if appender == nil {
		panic("audit: NewIdentityBridge requires an appender")
	}
	return &IdentityBridge{appender: appender, onError: onError}
}

// eventFromIdentity maps the identity contract event onto the durable audit
// event. Identity events are instance-scoped (scope_type "instance", no scope
// ID); the actor is the user when an actor user ID is present and the system
// otherwise (a failed login for an unknown account has no user ID). The
// session family and the contract metadata ride in the bounded change_counts
// map — non-secret values only, never passwords, raw session IDs, or token
// hashes (ADR-0018 section 6).
func eventFromIdentity(event identity.AuditEvent) Event {
	actorType := ActorTypeSystem
	actorID := "identity"
	if event.ActorUserID != "" {
		actorType = ActorTypeUser
		actorID = event.ActorUserID
	}
	changeCounts := make(map[string]string, len(event.Metadata)+1)
	for key, value := range event.Metadata {
		changeCounts[key] = value
	}
	if event.SessionFamily != "" {
		changeCounts["sessionFamily"] = event.SessionFamily
	}
	return Event{
		ActorType:    actorType,
		ActorID:      actorID,
		ScopeType:    ScopeTypeInstance,
		Action:       string(event.Action),
		ChangeCounts: changeCounts,
	}
}

// RecordAudit implements identity.AuditRecorder: a durable, fire-and-forget
// append for the login/session/OIDC contract events. The append derives a
// bounded context from the caller's ctx (normally the HTTP request context):
// request cancellation propagates into the append instead of being ignored,
// and a stalled database can hold the handler goroutine for at most
// recordAuditTimeout. Append failures go to onError (logged in production)
// because the contract interface cannot return them; the atomic
// bootstrap/recovery path uses AppendAuditTx instead, where failures roll
// back the triggering mutation.
func (b *IdentityBridge) RecordAudit(ctx context.Context, event identity.AuditEvent) {
	bounded, cancel := context.WithTimeout(ctx, recordAuditTimeout)
	defer cancel()
	if _, err := b.appender.Append(bounded, eventFromIdentity(event)); err != nil {
		if b.onError != nil {
			b.onError(err)
		} else {
			slog.Error("durable audit append failed", "action", event.Action, "error", err)
		}
	}
}

// AppendAuditTx implements identity.TxAuditAppender: the minimal durable
// append inside the caller's transaction, so the bootstrap/recovery audit
// event commits or rolls back with the identity mutation.
func (b *IdentityBridge) AppendAuditTx(ctx context.Context, tx *sql.Tx, event identity.AuditEvent) error {
	_, err := b.appender.AppendTx(ctx, tx, eventFromIdentity(event))
	return err
}
