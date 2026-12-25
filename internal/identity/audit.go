package identity

import "context"

// Audit action contracts (ADR-0018 section 6). P1-003 defines the identity
// and login action contracts and their fixtures only; durable emission is
// deliberately NOT implemented here and arrives with the P1-005
// AuditAppender, which commits the minimal bootstrap/recovery append
// atomically before success. The service invokes the AuditRecorder hook at
// each contract point so the contract is executable today and the durable
// appender can be wired in later without changing call sites.
//
// Logs and audit metadata contain correlation IDs and non-secret metadata
// only: never passwords, raw session IDs, raw CSRF tokens, or token hashes.
type AuditAction string

const (
	// ActionLoginSucceeded records a successful local login.
	ActionLoginSucceeded AuditAction = "identity.login.succeeded"
	// ActionLoginFailed records a failed local login. The service records
	// the distinct non-secret reason (credential_lookup_failed,
	// password_mismatch, user_disabled) in the event metadata for the
	// durable appender; only the HTTP boundary collapses every credential
	// failure into one indistinguishable 401 response (anti-enumeration,
	// ADR-0018 section 4).
	ActionLoginFailed AuditAction = "identity.login.failed"
	// ActionSessionRotated records a session rotation.
	ActionSessionRotated AuditAction = "identity.session.rotated"
	// ActionSessionRevoked records a session or family revocation.
	ActionSessionRevoked AuditAction = "identity.session.revoked"

	// ActionOIDCLinked records an external OIDC identity being linked to an
	// existing user (P1-004). Metadata: issuer and subject (the mapping tuple,
	// an identifier rather than a credential). Emitted only when a link row
	// is actually created; idempotent re-links record nothing.
	ActionOIDCLinked AuditAction = "identity.oidc.linked"
	// ActionOIDCLoginSucceeded records a successful OIDC browser login: the
	// external identity mapped to an existing user and a session was created.
	// Metadata: method=oidc, issuer.
	ActionOIDCLoginSucceeded AuditAction = "identity.oidc.login.succeeded"
	// ActionOIDCLoginFailed records a failed OIDC login. The distinct
	// non-secret reason (state_mismatch, state_expired, token_exchange_rejected,
	// provider_unavailable, id_token_invalid, nonce_mismatch,
	// identity_not_linked, user_disabled, provider_error,
	// provider_access_denied) stays in the event metadata for the durable
	// appender; the HTTP boundary collapses the credential-facing failures
	// into one indistinguishable response.
	ActionOIDCLoginFailed AuditAction = "identity.oidc.login.failed"

	// ActionBootstrapCompleted records a completed offline bootstrap
	// (P1-005): an operator with deployment and database access created the
	// initial local or OIDC instance administrator. Metadata: method
	// (local_password or oidc). Emitted atomically with the bootstrap
	// transaction before success is returned (ADR-0018 section 6).
	ActionBootstrapCompleted AuditAction = "identity.bootstrap.completed"
	// ActionBootstrapRecoveryRotated records a recovery-state rotation
	// (P1-005): a one-time recovery credential was consumed or replaced, the
	// relevant sessions were revoked, and the recovery state moved to a
	// terminal or successor state. Metadata: reason (consumed, rotated,
	// revoked). Emitted atomically with the recovery transaction.
	ActionBootstrapRecoveryRotated AuditAction = "identity.bootstrap.recovery_rotated"

	// ActionSessionAdminRevoked records an authorized administrator
	// revoking every active session of a user account (P7-008 account
	// recovery and session administration). Metadata: target_user_id,
	// reason, revoked_count. Emitted atomically with the revocation
	// transaction.
	ActionSessionAdminRevoked AuditAction = "identity.session.admin_revoked"
	// ActionRecoveryCredentialIssued records an authorized administrator
	// issuing a one-time account recovery credential for a user (P7-008).
	// The raw credential is never audited; metadata carries target_user_id
	// only. Emitted atomically with the credential insert.
	ActionRecoveryCredentialIssued AuditAction = "identity.recovery.credential_issued"
)

// P1-003 owns the identity.login.* and identity.session.* actions; P1-004
// owns the identity.oidc.* actions; P1-005 owns the identity.bootstrap.*
// actions and the durable AuditAppender that emits all of them.

// AuditEvent is one contract-level audit record. Every field is non-secret:
// the actor is the user ID, the session is identified by family ID, and
// Metadata carries stable non-secret keys only.
type AuditEvent struct {
	Action        AuditAction
	ActorUserID   string
	SessionFamily string
	Metadata      map[string]string
}

// AuditRecorder receives contract-level audit events. The P1-003 production
// wiring uses a recorder that drops events (no durable emission before
// P1-005); tests and conformance fixtures use a recording implementation to
// prove the contract points fire.
//
// The call ctx is the triggering operation's context (normally the HTTP
// request context). Implementations MUST bound their work by it: the durable
// P1-005 bridge derives a bounded timeout from it so a stalled database can
// never hold a handler goroutine unboundedly, and request cancellation
// propagates into the append instead of being ignored.
type AuditRecorder interface {
	RecordAudit(ctx context.Context, event AuditEvent)
}

// AuditRecorderFunc adapts a function to AuditRecorder.
type AuditRecorderFunc func(context.Context, AuditEvent)

// RecordAudit implements AuditRecorder.
func (f AuditRecorderFunc) RecordAudit(ctx context.Context, event AuditEvent) { f(ctx, event) }

// NoopAuditRecorder drops every event. It is the P1-003 production default
// until the P1-005 durable appender exists.
var NoopAuditRecorder AuditRecorder = AuditRecorderFunc(func(context.Context, AuditEvent) {})
