package reqscope

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// SessionValidator is the consumer-owned port over the P1-003 session
// pipeline. *identity.Service implements it. Validation includes expiry,
// revocation, rotated-ID family-reuse detection, and the current disabled
// flag, so a subject constructed from a successful call is always
// authenticated.
type SessionValidator interface {
	ValidateSession(ctx context.Context, rawID string) (identity.Session, error)
}

// APIKeyAuthenticator is the consumer-owned port over the P2-004 domain
// API-key store. *domain.APIKeyStore implements it. Authentication enforces
// the key lifecycle (active state, not expired, rotation-overlap previous
// secrets) and returns ErrAPIKeyNotFound for an unknown secret so a presented
// secret never reveals whether a key exists.
type APIKeyAuthenticator interface {
	Authenticate(ctx context.Context, rawSecret string) (domain.APIKey, error)
}

// Authenticator is the P2-005 authentication middleware: it constructs the
// request's authorization subject from the presented credential and refuses
// the request when no credential authenticates. The zero value is not
// usable; construct one with NewAuthenticator.
//
// # Subject construction and the authn-gating invariant
//
// Subjects enter the HTTP pipeline ONLY here:
//
//   - A valid session cookie yields authz.Subject{Kind: user, ID: session
//     .UserID} — never before ValidateSession succeeds.
//   - A valid "Authorization: Bearer i18n_k_..." credential yields
//     authz.Subject{Kind: api-key, ID: key.ID} — never before the domain
//     store's Authenticate succeeds, which enforces state='active', expiry,
//     and the rotation overlap. An api-key subject therefore always reaches
//     the engine authenticated (the ADR-0033 SINGLE-MOUNT authn-gating
//     invariant), and the engine remains revocation-aware behind it through
//     the P2-004 state-filtering effective-scopes read.
//
// # Credential resolution order (normative; P2-005 round-1 quality minor 4)
//
//  1. An Authorization header is present: it must be a Bearer credential
//     (RFC 7235, case-insensitive scheme). Shape validation precedes mode
//     policy: a malformed header or a bearer token without the
//     domain.APIKeySecretPrefix is 401 authentication_failed in EVERY mode
//     (malformed input never probes deployment configuration; the CLI JWT
//     scheme is P2-011 scope and is never guessed at). A well-formed API-key
//     credential then faces the SEC-003 mode check: in the non-loopback
//     plain-HTTP mode without the explicit opt-in it is 403
//     insecure_transport. The explicit header credential takes precedence
//     over the ambient session cookie when both are present — including when
//     the bearer credential is INVALID (no fallback to the cookie; a request
//     presenting an explicit credential is judged by that credential alone).
//  2. No Authorization header: the session-cookie path. A request presenting
//     NO session cookie is 401 authentication_required in EVERY mode
//     (anonymous responses are mode-independent, so they leak no deployment
//     configuration). A request presenting a session cookie under either
//     known cookie name in a mode that disables interactive authentication
//     is 403 insecure_transport. Otherwise the policy's session cookie
//     resolves through the session pipeline.
//  3. No credential of any kind: 401 authentication_required.
//
// # Error mapping (ADR-0026 D2, mirroring the identity HTTP layer)
//
//   - missing credential: 401 authentication_required;
//   - invalid, expired, revoked, disabled, or unknown credential: 401
//     authentication_failed — one indistinguishable response for every
//     credential failure so credentials cannot be enumerated;
//   - mode-forbidden credential flow: 403 insecure_transport;
//   - storage failure: 503 database_unavailable (retryable, Retry-After);
//   - anything else: 500 internal_error.
//
// CSRF is deliberately NOT enforced here: this middleware authenticates.
// Cookie-authenticated MUTATIONS must additionally be wrapped with the P1-003
// identity.Handler.RequireCSRF by the mounting task (P2-009/P2-014); see
// ADR-0035 section 7.
type Authenticator struct {
	sessions SessionValidator
	apiKeys  APIKeyAuthenticator
	policy   identity.TransportPolicy
	// allowAPIKeyNonLoopback is the explicit SEC-003 insecure opt-in that
	// permits API-key access on non-loopback plain HTTP, where credentials
	// traverse plaintext at the operator's risk.
	allowAPIKeyNonLoopback bool
	errors                 *errorWriter
}

// AuthenticatorOption customizes an Authenticator.
type AuthenticatorOption func(*Authenticator)

// WithAPIKeyNonLoopbackOptIn sets the explicit SEC-003 opt-in permitting
// API-key bearer authentication in the non-loopback plain-HTTP deployment
// mode. Without it, that mode refuses every credential flow.
func WithAPIKeyNonLoopbackOptIn() AuthenticatorOption {
	return func(a *Authenticator) { a.allowAPIKeyNonLoopback = true }
}

// WithAuthenticatorClock overrides the time source used for error-envelope
// request IDs (tests). The default request-ID generator reads this field at
// call time, so the option demonstrably affects emitted request IDs.
//
// Interaction with WithAuthenticatorRequestIDGenerator (P2-005 round-2 ux
// minor 3): the clock is consulted ONLY by the default generator. A custom
// generator installed via WithAuthenticatorRequestIDGenerator is invoked
// verbatim and ignores this clock — the two options are independent, and
// setting both affects only generators that actually call the clock. The
// clock exists solely for request IDs; no other authenticator behavior reads
// it.
func WithAuthenticatorClock(now func() time.Time) AuthenticatorOption {
	return func(a *Authenticator) {
		if now != nil {
			a.errors.now = now
		}
	}
}

// WithAuthenticatorRequestIDGenerator overrides the error-envelope request
// ID generator (tests).
func WithAuthenticatorRequestIDGenerator(newID func() (string, error)) AuthenticatorOption {
	return func(a *Authenticator) {
		if newID != nil {
			a.errors.newRequestID = newID
		}
	}
}

// NewAuthenticator builds the middleware over the session and API-key
// ports. Both ports are required: a nil port is a programmer error that must
// fail at composition time, not panic in the request path.
func NewAuthenticator(sessions SessionValidator, apiKeys APIKeyAuthenticator, policy identity.TransportPolicy, options ...AuthenticatorOption) (*Authenticator, error) {
	if sessions == nil {
		return nil, errors.New("reqscope: authenticator requires a session validator")
	}
	if apiKeys == nil {
		return nil, errors.New("reqscope: authenticator requires an API-key authenticator")
	}
	a := &Authenticator{
		sessions: sessions,
		apiKeys:  apiKeys,
		policy:   policy,
		errors:   newErrorWriter(),
	}
	for _, option := range options {
		option(a)
	}
	return a, nil
}

// Middleware authenticates the request and, on success, binds the
// constructed identity to the request context before invoking next. On
// failure it writes the contract error response and never invokes next.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := a.authenticate(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, withIdentity(r, principal))
	})
}

// authenticate resolves the request's credential to an Identity. On failure
// it writes the error response and returns ok=false. It is unexported
// (P2-005 round-1 quality minor 3): the middleware is the only production
// entry point, so subjects cannot be constructed through a second door.
func (a *Authenticator) authenticate(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	if authorization := strings.TrimSpace(r.Header.Get("Authorization")); authorization != "" {
		return a.authenticateBearer(w, r, authorization)
	}
	return a.authenticateSession(w, r)
}

// authenticateBearer resolves an Authorization header value. The explicit
// header credential takes precedence over any session cookie, in both
// directions: a valid bearer wins over a valid cookie, and an INVALID bearer
// is refused without falling back to the cookie.
func (a *Authenticator) authenticateBearer(w http.ResponseWriter, r *http.Request, authorization string) (Identity, bool) {
	scheme, token, found := strings.Cut(authorization, " ")
	if !found || !strings.EqualFold(strings.TrimSpace(scheme), "Bearer") || strings.TrimSpace(token) == "" {
		a.errors.write(w, http.StatusUnauthorized, CodeAuthenticationFailed,
			messageAuthenticationFailed, false, 0)
		return Identity{}, false
	}
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, domain.APIKeySecretPrefix) {
		// Not an application API key. The only other bearer scheme in the
		// contract (cliAccessToken JWT) belongs to P2-011; until a validator
		// is wired, an unrecognized bearer credential fails closed instead of
		// being guessed at.
		a.errors.write(w, http.StatusUnauthorized, CodeAuthenticationFailed,
			messageAuthenticationFailed, false, 0)
		return Identity{}, false
	}
	if a.policy.Mode() == identity.ModeNonLoopbackHTTP && !a.allowAPIKeyNonLoopback {
		// SEC-003: on non-loopback plain HTTP, API-key access is allowed only
		// by the same explicit insecure opt-in that permits the plaintext
		// transport itself. Shape validation deliberately precedes this mode
		// check (see the resolution-order documentation).
		a.errors.write(w, http.StatusForbidden, CodeInsecureTransport,
			messageInsecureTransportKey, false, 0)
		return Identity{}, false
	}
	key, err := a.apiKeys.Authenticate(r.Context(), token)
	if err != nil {
		a.writeAPIKeyError(w, err)
		return Identity{}, false
	}
	// The authn-gating invariant: this subject is constructed only now, after
	// the domain store validated the secret AND the key lifecycle state.
	return Identity{
		Subject:             authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID},
		APIKeyApplicationID: key.ApplicationID,
	}, true
}

// writeAPIKeyError maps a domain API-key authentication failure onto the
// contract response. Every credential-facing sentinel collapses into one
// indistinguishable 401 authentication_failed (anti-enumeration); storage
// failures surface as a retryable 503 so a transient hiccup never
// masquerades as "present a different credential".
func (a *Authenticator) writeAPIKeyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrAPIKeyNotFound),
		errors.Is(err, domain.ErrAPIKeyDisabled),
		errors.Is(err, domain.ErrAPIKeyRevoked),
		errors.Is(err, domain.ErrAPIKeyExpired):
		// ErrAPIKeyExpired also covers a rotation-overlap previous secret
		// presented after its window closed (evaluateAPIKeyAuth).
		a.errors.write(w, http.StatusUnauthorized, CodeAuthenticationFailed,
			messageAuthenticationFailed, false, 0)
	case errors.Is(err, domain.ErrStorageUnavailable):
		a.errors.write(w, http.StatusServiceUnavailable, CodeDatabaseUnavailable,
			messageDatabaseUnavailable, true, databaseUnavailableRetryAfterSeconds)
	default:
		a.errors.write(w, http.StatusInternalServerError, CodeInternalError,
			messageInternalError, false, 0)
	}
}

// authenticateSession resolves the SEC-003 session cookie through the P1-003
// session pipeline. Resolution order (normative): credential presence is
// determined BEFORE the mode check, so an anonymous request is 401
// authentication_required in every mode (leaking no deployment
// configuration), while a request that PRESENTS a session cookie in a mode
// disabling interactive authentication is 403 insecure_transport. In modes
// where interactive authentication is disabled the policy cookie name is
// empty, so both known production cookie names are probed for presence.
func (a *Authenticator) authenticateSession(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	cookie, err := r.Cookie(a.policy.CookieName())
	if a.policy.CookieName() == "" {
		// Interactive authentication is disabled in this mode: no policy
		// cookie name exists, so probe the known production names to
		// distinguish "no credential presented" (401) from "credential
		// presented into a forbidden flow" (403).
		for _, name := range []string{identity.SessionCookieNameHTTPS, identity.SessionCookieNameLoopback} {
			if presented, probeErr := r.Cookie(name); probeErr == nil && presented.Value != "" {
				cookie, err = presented, nil
				break
			}
		}
	}
	if err != nil || cookie.Value == "" {
		a.errors.write(w, http.StatusUnauthorized, CodeAuthenticationRequired,
			messageAuthenticationRequired, false, 0)
		return Identity{}, false
	}
	if !a.policy.InteractiveAuthEnabled() {
		// SEC-003: non-loopback plain HTTP disables interactive cookie/SPA
		// authentication because Secure cookies cannot be used safely.
		a.errors.write(w, http.StatusForbidden, CodeInsecureTransport,
			messageInsecureTransportAuth, false, 0)
		return Identity{}, false
	}
	session, err := a.sessions.ValidateSession(r.Context(), cookie.Value)
	if err != nil {
		a.writeSessionError(w, err)
		return Identity{}, false
	}
	return Identity{
		Subject: authz.Subject{Kind: authz.SubjectUser, ID: session.UserID},
	}, true
}

// writeSessionError maps a session-pipeline failure onto the contract
// response, mirroring the identity HTTP layer's mapping: every
// credential-facing sentinel collapses into one indistinguishable 401
// authentication_failed; storage failures are a retryable 503.
func (a *Authenticator) writeSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, identity.ErrSessionNotFound),
		errors.Is(err, identity.ErrSessionExpired),
		errors.Is(err, identity.ErrSessionRevoked),
		errors.Is(err, identity.ErrSessionNotActive),
		errors.Is(err, identity.ErrUserDisabled):
		a.errors.write(w, http.StatusUnauthorized, CodeAuthenticationFailed,
			messageAuthenticationFailed, false, 0)
	case errors.Is(err, identity.ErrStorageUnavailable):
		a.errors.write(w, http.StatusServiceUnavailable, CodeDatabaseUnavailable,
			messageDatabaseUnavailable, true, databaseUnavailableRetryAfterSeconds)
	default:
		a.errors.write(w, http.StatusInternalServerError, CodeInternalError,
			messageInternalError, false, 0)
	}
}
