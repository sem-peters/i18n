// Package reqscope implements the fail-closed HTTP request-scope middleware
// of implementation plan P2-005 (requirements AUTH-009, API-001): it
// constructs authorization subjects from authenticated credentials, enforces
// that API-key subjects are always authenticated before they reach the
// engine, rejects mixed-scope direct requests wholly, filters collection
// listings to authorized items, and applies one consistent optional 404
// anti-enumeration policy to single-resource lookups, collection listings,
// and application existence.
//
// # Scope
//
// The package owns:
//
//   - Subject construction from the two production credential forms
//     (ADR-0035 section 2): the SPA session cookie resolves through the
//     P1-003 identity service to a user subject; an "Authorization: Bearer
//     i18n_k_..." credential resolves through the P2-004 domain API-key store
//     to an api-key subject. An api-key subject is constructed ONLY after
//     authentication succeeds — the store enforces key state (active, not
//     expired, inside any rotation overlap) — so the authn-gating invariant
//     of ADR-0033's SINGLE-MOUNT discussion is established here, at the one
//     place subjects enter the HTTP pipeline. The SEC-003 transport-mode
//     table is enforced at the same point: interactive cookie authentication
//     is refused outside the modes that permit it, and API-key access on
//     non-loopback plain HTTP requires the explicit insecure opt-in.
//   - The AUTH-009 fail-closed request-scope gates handlers call after
//     authentication (ADR-0035 section 4): AuthorizeDirect and
//     AuthorizeRequest (direct fetches and writes — including the compound
//     diff/copy/exact-replace/auto-translate shapes — fail WHOLLY with 403
//     when any requested resource exceeds the caller's grants, never
//     silently narrowed, never partially applied), AuthorizeInstance
//     (instance-scoped actions), FilterAuthorized / FilterAuthorizedRefs /
//     FilterAuthorizedApplications (collection listings contain only
//     authorized items), and AuthorizeSingle / AuthorizeApplication (single
//     -resource and application-level lookups under the consistent optional
//     anti-enumeration policy).
//   - Uniform application-existence shaping (ResolveApplication /
//     AuthorizeApplication): the ADR-0030 round-1 quality-m2 deferral — a
//     missing application must not be distinguishable from an existing but
//     unauthorized one where the specification permits the 404 shape — is
//     resolved here. The exact per-route-shape policy boundary, including
//     the spec-mandated residual for direct routes, is specified in ADR-0035
//     section 5; it is normative for mounting tasks (P2-009/P2-014).
//
// The package deliberately does NOT implement: the authorization engine
// itself (P2-001's internal/authz), credential storage or validation
// (P1-003 internal/identity and P2-004 internal/domain own those; this
// package consumes them through small ports), any public route mounting
// (P2-009/P2-014 compose this middleware with their handlers), CSRF
// enforcement (the P1-003 identity handler owns the cookie-mutation CSRF
// contract — mounting tasks MUST wrap cookie-authenticated mutations with
// identity.Handler.RequireCSRF in addition to this package's Authenticator,
// which authenticates but does not replace CSRF; see ADR-0035 section 7),
// or CLI JWT access tokens (the cliAccessToken scheme is P2-011 scope; a
// bearer credential that is not an application API key is rejected
// fail-closed).
//
// # Dependencies
//
// The package depends on the standard library (net/http), internal/authz
// (subject kinds and the engine), internal/domain (the APIKey type and
// sentinels behind the authentication port), and internal/identity (the
// Session type, session sentinels, and the SEC-003 TransportPolicy). It
// selects no concrete driver (ADR-0002) and runs unchanged on SQLite and
// PostgreSQL (ARC-003). Every dependency (clock, request-ID generator) is
// constructor-injected.
package reqscope

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sempeters/i18n/internal/authz"
)

// Contract error codes emitted by this package. Every code is registered in
// docs/contract/error-codes-v1.json (ADR-0010); this package adds no new
// codes.
const (
	CodeAuthenticationRequired = "authentication_required"
	CodeAuthenticationFailed   = "authentication_failed"
	CodePermissionDenied       = "permission_denied"
	CodeScopeExceeded          = "scope_exceeded"
	CodeResourceNotFound       = "resource_not_found"
	CodeInsecureTransport      = "insecure_transport"
	CodeValidationFailed       = "validation_failed"
	CodeDatabaseUnavailable    = "database_unavailable"
	CodeInternalError          = "internal_error"
)

// Fixed error-envelope messages (P2-005 round-1 ux minor 3). They are package
// constants for two reasons: every call site emits byte-identical text for
// the same condition, and the anti-enumeration policy compares messages across
// responses — a single source makes the indistinguishability guarantee
// structural rather than conventional. Messages never echo request paths,
// slugs, credentials, or resource names.
const (
	messageAuthenticationRequired = "authentication is required"
	messageAuthenticationFailed   = "the presented credential is not valid"
	messagePermissionDenied       = "the subject lacks the required grant"
	messageScopeExceeded          = "one or more requested resources exceed the subject's grants"
	messageResourceNotFound       = "the requested resource was not found"
	messageInsecureTransportAuth  = "interactive authentication is disabled in this deployment mode"
	messageInsecureTransportKey   = "API-key authentication is disabled in this deployment mode"
	messageValidationDirect       = "a direct request must name at least one resource"
	messageValidationRequest      = "the request scope is not valid for this operation"
	messageDatabaseUnavailable    = "the database is temporarily unavailable; retry shortly"
	messageInternalError          = "the request could not be completed"
)

// databaseUnavailableRetryAfterSeconds is the conservative Retry-After hint
// for 503 database_unavailable responses (ADR-0026 D2: within the contract's
// retryAfterMaxMs of 60000, matching the identity HTTP layer's mapping).
const databaseUnavailableRetryAfterSeconds = 5

// Identity is the authenticated principal bound to one request context by
// the Authenticator. Subject is the engine principal; APIKeyApplicationID
// records the home application of an authenticated API-key subject ("" for
// user subjects) so the enforcer can bind machine credentials to their own
// application as defense in depth behind the engine's own per-application
// grant reads.
type Identity struct {
	Subject             authz.Subject
	APIKeyApplicationID string
}

// contextKey is the private type of the request-context key this package
// writes, so no other package can collide with or forge it.
type contextKey int

const identityContextKey contextKey = iota

// withIdentity returns a request carrying the authenticated identity. It is
// UNEXPORTED (P2-005 round-1 ux minor 2): outside this package no caller can
// forge an identity, because both the context key type and its only writer
// are private. Production requests receive their identity exclusively from
// the Authenticator, which constructs subjects only after successful
// credential validation (the authn-gating invariant); white-box tests use
// this seam to build authenticated requests directly.
func withIdentity(r *http.Request, identity Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityContextKey, identity))
}

// IdentityFromContext returns the identity the Authenticator bound to the
// request. ok is false when the request never passed through the
// Authenticator or the bound identity is malformed — handlers must treat
// that as an authentication failure (fail closed), never as an anonymous
// principal. The subject is re-validated on read (P2-005 round-1 tests
// minor 7): a context value whose subject fails authz.Subject.Validate is
// rejected even if it was somehow injected.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	identity, ok := ctx.Value(identityContextKey).(Identity)
	if !ok {
		return Identity{}, false
	}
	if err := identity.Subject.Validate(); err != nil {
		return Identity{}, false
	}
	return identity, true
}

// SubjectFromContext returns the authenticated subject bound to the request.
func SubjectFromContext(ctx context.Context) (authz.Subject, bool) {
	identity, ok := IdentityFromContext(ctx)
	return identity.Subject, ok
}

// errorEnvelope is the structured error contract
// (docs/contract/schemas/error-v1.schema.json), identical in shape to the
// identity HTTP layer's envelope so every /v1 error response is uniform.
// Details is always emitted as an empty array, matching the identity layer's
// envelope (the pre-existing contract shape; see ADR-0035 section 7).
type errorEnvelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	Kind          string    `json:"kind"`
	Error         errorBody `json:"error"`
}

// errorBody is the error object inside the envelope.
type errorBody struct {
	Status            int      `json:"status"`
	Code              string   `json:"code"`
	Message           string   `json:"message"`
	RequestID         string   `json:"requestId"`
	Retryable         bool     `json:"retryable"`
	RetryAfterSeconds int      `json:"retryAfterSeconds,omitempty"`
	Details           []string `json:"details"`
}

// errorWriter emits contract error envelopes. It is always constructed with
// newErrorWriter and held through a pointer so the default request-ID
// generator reads the clock FIELD at call time: the WithAuthenticatorClock /
// WithEnforcerClock options (applied after construction) therefore
// demonstrably affect request IDs (P2-005 round-1 F3 — an earlier value-semantics
// closure captured the constructor parameter and the clock options were dead).
type errorWriter struct {
	now          func() time.Time
	newRequestID func() (string, error)
}

func newErrorWriter() *errorWriter {
	w := &errorWriter{now: func() time.Time { return time.Now().UTC() }}
	w.newRequestID = func() (string, error) { return newULID(w.now()) }
	return w
}

// write emits the structured error envelope with a fresh request ID.
// retryAfterSeconds > 0 sets Retry-After and the envelope field (ADR-0012).
func (w *errorWriter) write(rw http.ResponseWriter, status int, code, message string, retryable bool, retryAfterSeconds int) {
	requestID, err := w.newRequestID()
	if err != nil {
		requestID = "00000000000000000000000000"
	}
	if retryAfterSeconds > 0 {
		rw.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(errorEnvelope{
		SchemaVersion: 1,
		Kind:          "error",
		Error: errorBody{
			Status:            status,
			Code:              code,
			Message:           message,
			RequestID:         requestID,
			Retryable:         retryable,
			RetryAfterSeconds: retryAfterSeconds,
			Details:           []string{},
		},
	})
}
