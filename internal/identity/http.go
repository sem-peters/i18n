package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
)

// TransportMode is the SEC-003 authentication mode table as seen by the
// identity HTTP layer. It mirrors config.DeploymentMode; the composition
// root maps the configured value onto this type so this package stays
// independent of the configuration package.
type TransportMode string

const (
	// ModeHTTPS serves TLS 1.2+ with Secure, HttpOnly, SameSite cookies.
	ModeHTTPS TransportMode = "https"
	// ModeLoopbackHTTP is the explicit loopback development mode: the
	// cookie may omit Secure but HttpOnly, SameSite, and CSRF remain
	// required.
	ModeLoopbackHTTP TransportMode = "loopback-http"
	// ModeNonLoopbackHTTP is the explicit insecure opt-in: interactive
	// cookie/SPA authentication and CLI user/OIDC login are disabled.
	ModeNonLoopbackHTTP TransportMode = "non-loopback-http"
)

// Session cookie names from ADR-0018 section 3.1.
const (
	SessionCookieNameHTTPS    = "__Host-i18n_session"
	SessionCookieNameLoopback = "i18n_session_dev"
)

// OIDC flow-binding cookie names (ADR-0027). The binding cookie mirrors the
// session cookie naming rules: the __Host- prefix in HTTPS mode (which
// requires Secure, Path=/, and no Domain), a distinct development name in
// loopback mode, and no cookie at all when interactive authentication is
// disabled.
const (
	OIDCBindingCookieNameHTTPS    = "__Host-i18n_oidc_flow"
	OIDCBindingCookieNameLoopback = "i18n_oidc_flow_dev"
)

// CSRFHeader is the browser mutation header carrying the session-bound CSRF
// token (ADR-0018 section 3.2).
const CSRFHeader = "X-I18N-CSRF"

// maxLoginBodyBytes bounds a login request body. ADR-0012 sets the ordinary
// JSON body limit at 1 MiB; login credentials are far smaller, so a tighter
// bound applies.
const maxLoginBodyBytes = 64 << 10

// Retry-After hints for the 503 mappings (ADR-0026 D1/D2). overloaded uses
// the ADR-0012 normative value of 1 second; database_unavailable uses a
// conservative 5 seconds (within the contract's retryAfterMaxMs of 60000) so
// clients do not retry-storm a recovering database.
const (
	overloadedRetryAfterSeconds          = 1
	databaseUnavailableRetryAfterSeconds = 5
)

// TransportPolicy derives cookie and interactive-auth behavior from the
// deployment mode (SEC-003 mode table, ADR-0018 section 3.1).
type TransportPolicy struct {
	mode TransportMode
}

// NewTransportPolicy validates mode and returns its policy.
func NewTransportPolicy(mode TransportMode) (TransportPolicy, error) {
	switch mode {
	case ModeHTTPS, ModeLoopbackHTTP, ModeNonLoopbackHTTP:
		return TransportPolicy{mode: mode}, nil
	default:
		return TransportPolicy{}, fmt.Errorf("identity: unknown transport mode %q", mode)
	}
}

// Mode returns the deployment mode.
func (p TransportPolicy) Mode() TransportMode { return p.mode }

// InteractiveAuthEnabled reports whether interactive cookie/SPA
// authentication is permitted in this mode. Non-loopback plain HTTP disables
// it because Secure cookies cannot be used safely (SEC-003).
func (p TransportPolicy) InteractiveAuthEnabled() bool {
	return p.mode != ModeNonLoopbackHTTP
}

// CookieName returns the SPA session cookie name, or "" when interactive
// authentication is disabled.
func (p TransportPolicy) CookieName() string {
	switch p.mode {
	case ModeHTTPS:
		return SessionCookieNameHTTPS
	case ModeLoopbackHTTP:
		return SessionCookieNameLoopback
	default:
		return ""
	}
}

// CookieSecure reports whether the session cookie carries the Secure
// attribute. Only the explicit loopback development mode may omit it.
func (p TransportPolicy) CookieSecure() bool {
	return p.mode == ModeHTTPS
}

// Scheme returns the URL scheme same-origin checks expect for this mode:
// https when the listener serves TLS, http otherwise. P1-003 has no
// TLS-terminating-proxy mode (HTTPS mode requires certificate files on the
// listener itself), so the policy scheme is the scheme the browser used.
func (p TransportPolicy) Scheme() string {
	if p.mode == ModeHTTPS {
		return "https"
	}
	return "http"
}

// SessionCookie builds the session cookie for a raw session ID. Cookies are
// HttpOnly, SameSite=Lax, Path=/, with no Domain attribute; HTTPS cookies
// are Secure and satisfy the __Host- rules (ADR-0018 section 3.1).
func (p TransportPolicy) SessionCookie(rawID string, expiresAt time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     p.CookieName(),
		Value:    rawID,
		Path:     "/",
		Expires:  expiresAt.UTC(),
		HttpOnly: true,
		Secure:   p.CookieSecure(),
		SameSite: http.SameSiteLaxMode,
	}
}

// OIDCBindingCookieName returns the flow-binding cookie name, or "" when
// interactive authentication is disabled.
func (p TransportPolicy) OIDCBindingCookieName() string {
	switch p.mode {
	case ModeHTTPS:
		return OIDCBindingCookieNameHTTPS
	case ModeLoopbackHTTP:
		return OIDCBindingCookieNameLoopback
	default:
		return ""
	}
}

// OIDCBindingCookie builds the short-lived flow-binding cookie set by the
// OIDC start leg (ADR-0027). It is HttpOnly and SameSite=Lax — Lax because
// the callback is a top-level GET navigation from the provider, which Lax
// cookies accompany — with Path=/ and no Domain attribute; HTTPS cookies are
// Secure and satisfy the __Host- rules. MaxAge matches the flow lifetime so
// the cookie never outlives the flow row.
func (p TransportPolicy) OIDCBindingCookie(value string, maxAgeSeconds int) *http.Cookie {
	return &http.Cookie{
		Name:     p.OIDCBindingCookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		Secure:   p.CookieSecure(),
		SameSite: http.SameSiteLaxMode,
	}
}

// clearOIDCBindingCookie returns the cookie that removes the flow-binding
// cookie. Every callback response carries it: the flow is over on any
// outcome, and a stale binding must never authorize a later flow.
func (p TransportPolicy) clearOIDCBindingCookie() *http.Cookie {
	return &http.Cookie{
		Name:     p.OIDCBindingCookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   p.CookieSecure(),
		SameSite: http.SameSiteLaxMode,
	}
}

// Handler is the P1-003 identity HTTP layer: local login, the session-bound
// CSRF token endpoint, the SEC-003 transport-policy mode matrix, CSRF
// enforcement for cookie-authenticated mutations, and restrictive
// same-origin CORS. The zero value is not usable; construct one with
// NewHandler.
type Handler struct {
	service *Service
	policy  TransportPolicy
	limiter *LoginRateLimiter
	// oidcStartLimiter is the dedicated per-IP bucket for the OIDC start
	// route (defaults-v1.json rateLimits.oidcStartPerIp). The callback charges
	// the shared login bucket (limiter) instead.
	oidcStartLimiter *LoginRateLimiter
	now              func() time.Time
	newRequestID     func() (string, error)
}

// HandlerOption customizes a Handler.
type HandlerOption func(*Handler)

// WithHandlerClock overrides the time source (tests).
func WithHandlerClock(now func() time.Time) HandlerOption {
	return func(h *Handler) { h.now = now }
}

// WithRequestIDGenerator overrides the error-envelope request ID generator
// (tests).
func WithRequestIDGenerator(newID func() (string, error)) HandlerOption {
	return func(h *Handler) { h.newRequestID = newID }
}

// WithOIDCStartRateLimiter overrides the dedicated per-IP limiter for the
// OIDC start route (tests and composition roots with configured buckets). Nil
// keeps the default built from DefaultOIDCStartPerIPPerMinute/Burst.
func WithOIDCStartRateLimiter(limiter *LoginRateLimiter) HandlerOption {
	return func(h *Handler) {
		if limiter != nil {
			h.oidcStartLimiter = limiter
		}
	}
}

// NewHandler builds the identity HTTP layer. limiter throttles login
// attempts; nil selects a default-configured limiter.
func NewHandler(service *Service, policy TransportPolicy, limiter *LoginRateLimiter, options ...HandlerOption) (*Handler, error) {
	if service == nil {
		return nil, fmt.Errorf("identity: handler requires a service")
	}
	if limiter == nil {
		defaultLimiter, err := NewLoginRateLimiter(DefaultLoginRateLimitConfig(), nil)
		if err != nil {
			return nil, fmt.Errorf("identity: default login rate limiter: %w", err)
		}
		limiter = defaultLimiter
	}
	h := &Handler{service: service, policy: policy, limiter: limiter, now: realClock}
	h.newRequestID = func() (string, error) { return newULID(h.now()) }
	for _, option := range options {
		option(h)
	}
	if h.oidcStartLimiter == nil {
		startLimiter, err := NewIPRateLimiter(DefaultOIDCStartPerIPPerMinute, DefaultOIDCStartPerIPBurst, h.now)
		if err != nil {
			return nil, fmt.Errorf("identity: default OIDC start rate limiter: %w", err)
		}
		h.oidcStartLimiter = startLimiter
	}
	return h, nil
}

// Routes returns a handler carrying exactly the P1-003 public identity
// routes plus, when the service was built with an OIDC client (P1-004), the
// OIDC browser routes, wrapped in restrictive same-origin CORS:
//
//	POST /v1/auth/login          (operationId localLogin, SPA variant)
//	GET  /v1/auth/csrf           (operationId getCsrfToken)
//	POST /v1/auth/oidc/start     (operationId oidcStart, P1-004, when enabled)
//	GET  /v1/auth/oidc/callback  (operationId oidcCallback, P1-004, when enabled)
//
// The callback is exempt from the Origin check: it is a cross-site top-level
// navigation by definition, and its CSRF defense is the single-use state plus
// the flow-binding cookie (see sameOriginCORS).
//
// Deliberately absent (public-route absence is verified by the security
// suite): POST /v1/auth/logout (deferred to P2-001), any registration route
// (P1-005), and every CLI token/device route (P2-001/P2-011).
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/login", h.handleLogin)
	mux.HandleFunc("GET /v1/auth/csrf", h.handleGetCSRFToken)
	if h.service.OIDCEnabled() {
		mux.HandleFunc("POST /v1/auth/oidc/start", h.handleOIDCStart)
		mux.HandleFunc("GET /v1/auth/oidc/callback", h.handleOIDCCallback)
	}
	return h.sameOriginCORS(mux)
}

// loginRequest is the closed SPA variant of LocalLoginRequest. The CLI
// variant (flow=cli) is deferred to P2-001; any flow or clientId property is
// rejected rather than ignored.
type loginRequest struct {
	Email    string  `json:"email"`
	Password string  `json:"password"`
	Flow     *string `json:"flow"`
	ClientID *string `json:"clientId"`
}

// loginResponse is LocalLoginResponse: non-secret session metadata; the
// session credential travels only in the protected Set-Cookie header.
type loginResponse struct {
	UserID           string `json:"userId"`
	Email            string `json:"email"`
	DisplayName      string `json:"displayName"`
	SessionExpiresAt string `json:"sessionExpiresAt"`
}

// handleLogin authenticates a local email/password identity and establishes
// the opaque SPA session cookie.
func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.policy.InteractiveAuthEnabled() {
		// SEC-003: non-loopback plain HTTP disables interactive
		// authentication; credentials must never traverse it.
		h.writeError(w, r, http.StatusForbidden, "insecure_transport",
			"interactive authentication is disabled in this deployment mode", false, 0)
		return
	}
	ip := remoteIP(r)
	if allowed, retryAfter := h.limiter.AllowIP(ip); !allowed {
		h.writeError(w, r, http.StatusTooManyRequests, "rate_limited",
			"login rate limit exceeded", true, retryAfter)
		return
	}
	if r.Header.Get("Idempotency-Key") != "" {
		// localLogin is API-008 exempt (x-api008-exempt): a supplied
		// Idempotency-Key is rejected as not applicable rather than
		// silently ignored. The check runs AFTER the per-IP bucket charge
		// so header-bearing requests cannot bypass rate limiting (F11).
		h.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"Idempotency-Key is not applicable to this operation", false, 0)
		return
	}
	if contentType := r.Header.Get("Content-Type"); contentType != "" &&
		!strings.HasPrefix(contentType, "application/json") {
		h.writeError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"login requires an application/json body", false, 0)
		return
	}
	var request loginRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoginBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		var maxBytesErr *http.MaxBytesError
		code := "invalid_json"
		message := "malformed login request body"
		switch {
		case errors.As(err, &maxBytesErr):
			code = "payload_too_large"
			message = "login request body is too large"
		case strings.Contains(err.Error(), "unknown field"):
			code = "unknown_field"
			message = "login request body contains an unknown field"
		}
		status := http.StatusBadRequest
		if code == "payload_too_large" {
			status = http.StatusRequestEntityTooLarge
		}
		h.writeError(w, r, status, code, message, false, 0)
		return
	}
	if request.Flow != nil || request.ClientID != nil {
		// The CLI token variant of localLogin is deferred to P2-001; P1-003
		// exposes the SPA variant only.
		h.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"the CLI login variant is not enabled in this deployment", false, 0)
		return
	}
	if request.Email == "" || request.Password == "" {
		h.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"email and password are required", false, 0)
		return
	}
	if allowed, retryAfter := h.limiter.AllowAccount(request.Email); !allowed {
		h.writeError(w, r, http.StatusTooManyRequests, "rate_limited",
			"login rate limit exceeded", true, retryAfter)
		return
	}
	result, err := h.service.Login(r.Context(), request.Email, request.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidCredentials), errors.Is(err, ErrUserDisabled):
			// Identical status, code, and body for every credential failure
			// so accounts cannot be enumerated (AUTH-001, ADR-0018 section 4).
			h.writeError(w, r, http.StatusUnauthorized, "authentication_failed",
				"invalid email or password", false, 0)
		case errors.Is(err, ErrDerivationSaturated):
			// Every Argon2id slot is held: fail fast instead of allocating
			// another 64 MiB memory block. ADR-0012 and ADR-0026 D1 map
			// concurrency saturation to 503 overloaded with Retry-After: 1.
			h.writeError(w, r, http.StatusServiceUnavailable, "overloaded",
				"login capacity is temporarily saturated; retry shortly", true, overloadedRetryAfterSeconds)
		case errors.Is(err, ErrStorageUnavailable):
			// Storage failure: the registry's purpose-built retryable code
			// (ADR-0026 D2), never a credential failure or a bare 500.
			h.writeError(w, r, http.StatusServiceUnavailable, "database_unavailable",
				"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
		default:
			// Truly unexpected errors only: 500 internal_error is
			// retryable=false per docs/contract/error-codes-v1.json.
			h.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"login failed", false, 0)
		}
		return
	}
	http.SetCookie(w, h.policy.SessionCookie(result.RawSessionID, result.Session.AbsoluteExpiresAt))
	h.writeJSON(w, http.StatusOK, "application/json", loginResponse{
		UserID:           result.User.ID,
		Email:            result.User.Email,
		DisplayName:      result.User.DisplayName,
		SessionExpiresAt: formatAPITimestamp(result.Session.AbsoluteExpiresAt),
	})
}

// csrfTokenResponse is the csrf-token-v1 contract (ADR-0018 section 3.2).
type csrfTokenResponse struct {
	SchemaVersion int    `json:"schemaVersion"`
	Kind          string `json:"kind"`
	Token         string `json:"token"`
	ExpiresAt     string `json:"expiresAt"`
}

// handleGetCSRFToken returns a fresh session-bound CSRF token for the
// current opaque SPA session. Issuance is a single pass: the session is
// validated exactly once, rotates first when its current ID is due (the
// successor cookie is set on the response), and the token binds to the
// resulting session ID. Rotation never happens mid-mutation, because
// rotated-ID reuse revokes the family and a retried mutation must never
// look like reuse (ADR-0025).
//
// Error mapping follows ADR-0026 D2: sentinel session failures map to 401,
// storage failures to 503 database_unavailable (retryable), and truly
// unexpected errors to 500 internal_error.
func (h *Handler) handleGetCSRFToken(w http.ResponseWriter, r *http.Request) {
	if !h.policy.InteractiveAuthEnabled() {
		h.writeError(w, r, http.StatusForbidden, "insecure_transport",
			"interactive authentication is disabled in this deployment mode", false, 0)
		return
	}
	cookie, err := r.Cookie(h.policy.CookieName())
	if err != nil || cookie.Value == "" {
		h.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"a session cookie is required", false, 0)
		return
	}
	issue, err := h.service.IssueCSRFToken(r.Context(), cookie.Value)
	if err != nil {
		h.writeSessionError(w, r, err, http.StatusUnauthorized, "authentication_failed",
			"session is no longer valid")
		return
	}
	if issue.Rotated {
		http.SetCookie(w, h.policy.SessionCookie(issue.RawSessionID, issue.Session.AbsoluteExpiresAt))
	}
	h.writeCanonicalJSON(w, http.StatusOK, csrfTokenResponse{
		SchemaVersion: 1,
		Kind:          "csrf-token",
		Token:         issue.Token,
		ExpiresAt:     formatAPITimestamp(issue.ExpiresAt),
	})
}

// oidcStartRequest is the closed OidcStartRequest contract shape: both
// properties are optional; unknown properties are rejected.
type oidcStartRequest struct {
	ReturnTo  string `json:"returnTo"`
	LoginHint string `json:"loginHint"`
}

// callbackErrorPageTemplate is the minimal browser-facing error document
// rendered for OIDC callback failures when the request accepts HTML (a
// top-level browser navigation from the provider). It carries fixed messages
// only — never provider descriptions, query values, or credentials — under a
// strict Content-Security-Policy, so there is nothing to inject and nothing
// to leak. API clients that do not accept HTML keep receiving the contract
// structured error envelope with identical status and retry semantics.
const callbackErrorPageTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>i18n sign-in</title>
</head>
<body>
<main>
<h1>Sign-in could not be completed</h1>
<p>%s</p>
<p><a href="/">Return to the application</a></p>
</main>
</body>
</html>
`

// acceptsHTML reports whether the request's Accept header includes
// text/html. Browser top-level navigations send it; API clients typically do
// not and keep the structured JSON error contract.
func acceptsHTML(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		mediaType, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.TrimSpace(mediaType) == "text/html" {
			return true
		}
	}
	return false
}

// writeCallbackError answers one OIDC callback failure. Browser navigations
// (Accept: text/html) receive the minimal HTML error page; every other client
// receives the contract structured error envelope with the same status, code,
// and retry semantics (F4). retryAfterSeconds > 0 sets Retry-After on both
// forms. The message must be a fixed package constant: it is rendered into
// HTML (escaped) and into the JSON envelope, and must never echo provider
// responses or query values.
func (h *Handler) writeCallbackError(w http.ResponseWriter, r *http.Request, status int, code, message string, retryable bool, retryAfterSeconds int) {
	if !acceptsHTML(r) {
		h.writeError(w, r, status, code, message, retryable, retryAfterSeconds)
		return
	}
	if retryAfterSeconds > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, callbackErrorPageTemplate, html.EscapeString(message))
}

// handleOIDCStart implements POST /v1/auth/oidc/start (operationId oidcStart,
// P1-004): it begins one authorization-code flow, binds it to this browser
// with a short-lived flow-binding cookie (ADR-0027), and answers 302 with the
// provider authorization URL in Location. State, nonce, and the PKCE challenge
// are generated server-side and bound to the stored flow state; the optional
// JSON body carries only returnTo and loginHint.
//
// The route is API-008 exempt (x-api008-exemption: oidc): a supplied
// Idempotency-Key is rejected as not applicable rather than silently ignored.
// The dedicated OIDC start per-IP bucket (defaults-v1.json
// rateLimits.oidcStartPerIp) is charged BEFORE that rejection so
// header-bearing requests cannot bypass throttling (the P1-003 F11 ordering).
func (h *Handler) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	if !h.policy.InteractiveAuthEnabled() {
		// SEC-003: non-loopback plain HTTP disables interactive
		// authentication, including OIDC login.
		h.writeError(w, r, http.StatusForbidden, "insecure_transport",
			"interactive authentication is disabled in this deployment mode", false, 0)
		return
	}
	ip := remoteIP(r)
	if allowed, retryAfter := h.oidcStartLimiter.AllowIP(ip); !allowed {
		h.writeError(w, r, http.StatusTooManyRequests, "rate_limited",
			"login rate limit exceeded", true, retryAfter)
		return
	}
	if r.Header.Get("Idempotency-Key") != "" {
		h.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"Idempotency-Key is not applicable to this operation", false, 0)
		return
	}
	var request oidcStartRequest
	if r.Body != nil {
		contentType := r.Header.Get("Content-Type")
		if contentType != "" && !strings.HasPrefix(contentType, "application/json") {
			h.writeError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type",
				"OIDC start accepts an application/json body", false, 0)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoginBodyBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			if !errors.Is(err, io.EOF) {
				var maxBytesErr *http.MaxBytesError
				code := "invalid_json"
				message := "malformed OIDC start request body"
				switch {
				case errors.As(err, &maxBytesErr):
					code = "payload_too_large"
					message = "OIDC start request body is too large"
				case strings.Contains(err.Error(), "unknown field"):
					code = "unknown_field"
					message = "OIDC start request body contains an unknown field"
				}
				status := http.StatusBadRequest
				if code == "payload_too_large" {
					status = http.StatusRequestEntityTooLarge
				}
				h.writeError(w, r, status, code, message, false, 0)
				return
			}
		}
	}
	begin, err := h.service.BeginOIDCLogin(r.Context(), request.LoginHint, request.ReturnTo)
	if err != nil {
		switch {
		case errors.Is(err, ErrOIDCInvalidRequest):
			h.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"the OIDC start request is not valid", false, 0)
		case errors.Is(err, ErrStorageUnavailable):
			h.writeError(w, r, http.StatusServiceUnavailable, "database_unavailable",
				"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
		default:
			h.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"OIDC sign-in could not be started", false, 0)
		}
		return
	}
	// Bind the flow to this browser (ADR-0027): the callback must present
	// this cookie before any code exchange happens, so a callback URL captured
	// by an attacker and replayed in another browser issues no session.
	http.SetCookie(w, h.policy.OIDCBindingCookie(begin.BindingValue, begin.BindingMaxAge))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", begin.AuthorizationURL)
	w.WriteHeader(http.StatusFound)
}

// handleOIDCCallback implements GET /v1/auth/oidc/callback (operationId
// oidcCallback, P1-004): it verifies the flow-binding cookie (ADR-0027),
// consumes the single-use flow state, exchanges the code, validates the ID
// token and nonce, maps the external identity to an existing user, and answers
// 302 with the session cookie set and Location pointing at the validated
// return target. Every response clears the flow-binding cookie: the flow is
// over on any outcome.
//
// The shared login per-IP bucket is charged before anything else (F2): every
// anonymous callback costs a database transaction, so it must be throttled,
// and the charge precedes the Idempotency-Key rejection so header-bearing
// requests cannot bypass it (F11 ordering).
//
// Credential-facing failures (binding, state, nonce, token exchange, ID
// token, disabled user) collapse into one indistinguishable 401
// authentication_failed so the callback is not an oracle; the distinct reasons
// stay in the audit contract events. An authenticated identity with no linked
// user is 403 permission_denied (no auto-provisioning exists). Provider
// outages are a retryable 503 provider_unavailable whose message directs the
// user to restart the flow, because the consumed state makes retrying this
// URL futile. Browser navigations receive a minimal HTML error page; other
// clients keep the structured JSON envelope (F4). Provider error returns
// never echo the provider's error description.
func (h *Handler) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !h.policy.InteractiveAuthEnabled() {
		h.writeCallbackError(w, r, http.StatusForbidden, "insecure_transport",
			"interactive authentication is disabled in this deployment mode", false, 0)
		return
	}
	// The flow is over on any callback outcome: clear the binding cookie on
	// every response. (In modes without interactive authentication no binding
	// cookie exists, and the name is empty, so nothing is set.)
	if h.policy.OIDCBindingCookieName() != "" {
		http.SetCookie(w, h.policy.clearOIDCBindingCookie())
	}
	ip := remoteIP(r)
	if allowed, retryAfter := h.limiter.AllowIP(ip); !allowed {
		h.writeCallbackError(w, r, http.StatusTooManyRequests, "rate_limited",
			"login rate limit exceeded", true, retryAfter)
		return
	}
	if r.Header.Get("Idempotency-Key") != "" {
		h.writeCallbackError(w, r, http.StatusBadRequest, "validation_failed",
			"Idempotency-Key is not applicable to this operation", false, 0)
		return
	}
	query := r.URL.Query()
	state := query.Get("state")
	if providerError := query.Get("error"); providerError != "" {
		// The provider redirected with an error (for example the user denied
		// consent). The service burns the presented state and records the
		// contract event; the response uses a fixed message that never echoes
		// the provider's error description.
		reason := h.service.RecordOIDCProviderError(r.Context(), state, providerError)
		if reason == "provider_access_denied" {
			h.writeCallbackError(w, r, http.StatusForbidden, "permission_denied",
				"OIDC authorization was denied", false, 0)
			return
		}
		h.writeCallbackError(w, r, http.StatusUnauthorized, "authentication_failed",
			"OIDC sign-in could not be completed", false, 0)
		return
	}
	code := query.Get("code")
	if state == "" || code == "" {
		h.writeCallbackError(w, r, http.StatusBadRequest, "validation_failed",
			"state and code are required", false, 0)
		return
	}
	if len(state) > maxOIDCStateBytes || len(code) > maxOIDCCodeBytes {
		h.writeCallbackError(w, r, http.StatusBadRequest, "validation_failed",
			"the callback parameters are not valid", false, 0)
		return
	}
	// The flow-binding cookie must accompany the callback (ADR-0027). A
	// missing cookie presents the empty value, whose hash never matches a
	// stored binding hash.
	bindingValue := ""
	if cookie, err := r.Cookie(h.policy.OIDCBindingCookieName()); err == nil {
		bindingValue = cookie.Value
	}
	result, err := h.service.CompleteOIDCLogin(r.Context(), state, code, bindingValue)
	if err != nil {
		switch {
		case errors.Is(err, ErrOIDCStateNotFound), errors.Is(err, ErrOIDCStateExpired),
			errors.Is(err, ErrOIDCBindingMismatch), errors.Is(err, ErrOIDCNonceMismatch),
			errors.Is(err, ErrOIDCTokenExchange), errors.Is(err, ErrOIDCInvalidIDToken),
			errors.Is(err, ErrUserDisabled):
			// One indistinguishable response for every credential-facing
			// failure (anti-enumeration; the audit event keeps the reason).
			h.writeCallbackError(w, r, http.StatusUnauthorized, "authentication_failed",
				"OIDC sign-in could not be completed", false, 0)
		case errors.Is(err, ErrOIDCIdentityNotLinked):
			// The provider authenticated the identity, but no user account is
			// linked to it and no auto-provisioning exists (P1-005).
			h.writeCallbackError(w, r, http.StatusForbidden, "permission_denied",
				"no user account is linked to this identity", false, 0)
		case errors.Is(err, ErrOIDCProviderUnavailable):
			// The flow state is already consumed, so retrying this URL cannot
			// succeed; the message directs the user to restart the flow while
			// Retry-After still bounds automated retry storms.
			h.writeCallbackError(w, r, http.StatusServiceUnavailable, "provider_unavailable",
				"the OIDC provider is temporarily unavailable; restart the sign-in flow to try again", true, databaseUnavailableRetryAfterSeconds)
		case errors.Is(err, ErrStorageUnavailable):
			h.writeCallbackError(w, r, http.StatusServiceUnavailable, "database_unavailable",
				"the database is temporarily unavailable; restart the sign-in flow to try again", true, databaseUnavailableRetryAfterSeconds)
		default:
			h.writeCallbackError(w, r, http.StatusInternalServerError, "internal_error",
				"OIDC sign-in could not be completed", false, 0)
		}
		return
	}
	http.SetCookie(w, h.policy.SessionCookie(result.RawSessionID, result.Session.AbsoluteExpiresAt))
	returnTo := result.ReturnTo
	if returnTo == "" {
		returnTo = "/"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", returnTo)
	w.WriteHeader(http.StatusFound)
}

// isAuthSentinel reports whether err is a sentinel authentication/session
// failure that maps to an authentication error response (401/403). Any other
// error — in particular storage/infrastructure failures — must surface as a
// retryable 5xx so a transient hiccup never masquerades as "log in again".
func isAuthSentinel(err error) bool {
	return errors.Is(err, ErrSessionNotFound) ||
		errors.Is(err, ErrSessionExpired) ||
		errors.Is(err, ErrSessionRevoked) ||
		errors.Is(err, ErrSessionNotActive) ||
		errors.Is(err, ErrUserDisabled) ||
		errors.Is(err, ErrCSRFMissing) ||
		errors.Is(err, ErrCSRFInvalid) ||
		errors.Is(err, ErrCSRFExpired) ||
		errors.Is(err, ErrInvalidCredentials)
}

// writeSessionError maps a session/CSRF pipeline error to its contract
// response (ADR-0026 D2): auth sentinels take the caller's authentication
// mapping; storage failures map to 503 database_unavailable (retryable, with
// Retry-After) — the registry's purpose-built code; anything else is a truly
// unexpected error and maps to 500 internal_error with retryable=false.
func (h *Handler) writeSessionError(w http.ResponseWriter, r *http.Request, err error, sentinelStatus int, sentinelCode, sentinelMessage string) {
	switch {
	case isAuthSentinel(err):
		h.writeError(w, r, sentinelStatus, sentinelCode, sentinelMessage, false, 0)
	case errors.Is(err, ErrStorageUnavailable):
		h.writeError(w, r, http.StatusServiceUnavailable, "database_unavailable",
			"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
	default:
		h.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"the request could not be completed", false, 0)
	}
}

// authenticateRequest resolves the session cookie to a valid session. On
// failure it writes the error response and returns ok=false: a missing cookie
// is 401 authentication_required; an unknown, expired, revoked, or disabled
// session is 401 authentication_failed; a storage failure is 503
// database_unavailable (retryable); anything else is 500 internal_error
// (ADR-0026 D2).
func (h *Handler) authenticateRequest(w http.ResponseWriter, r *http.Request) (rawID string, session Session, ok bool) {
	cookie, err := r.Cookie(h.policy.CookieName())
	if err != nil || cookie.Value == "" {
		h.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"a session cookie is required", false, 0)
		return "", Session{}, false
	}
	session, err = h.service.ValidateSession(r.Context(), cookie.Value)
	if err != nil {
		h.writeSessionError(w, r, err, http.StatusUnauthorized, "authentication_failed",
			"session is not valid")
		return "", Session{}, false
	}
	return cookie.Value, session, true
}

// RequireCSRF enforces the ADR-0018 section 3.2 contract for one
// cookie-authenticated mutation: a valid session cookie, same-origin
// validation, and the current session-bound token in X-I18N-CSRF. It is the
// primitive P2-001 routes (including the deferred localLogout) wrap their
// handlers with; P1-003 exposes no cookie-authenticated mutation route of
// its own.
//
// Failure mapping mirrors docs/contract/fixtures/identity/csrf-cases-v1.json:
// a missing or mismatched token is 403 permission_denied; an expired token
// is 401 token_expired.
func (h *Handler) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.policy.InteractiveAuthEnabled() {
			h.writeError(w, r, http.StatusForbidden, "insecure_transport",
				"interactive authentication is disabled in this deployment mode", false, 0)
			return
		}
		rawID, _, ok := h.authenticateRequest(w, r)
		if !ok {
			return
		}
		if !h.sameOrigin(r) {
			h.writeError(w, r, http.StatusForbidden, "permission_denied",
				"cross-origin mutation rejected", false, 0)
			return
		}
		token := r.Header.Get(CSRFHeader)
		if token == "" {
			h.writeError(w, r, http.StatusForbidden, "permission_denied",
				"a CSRF token is required", false, 0)
			return
		}
		err := h.service.ValidateCSRFToken(r.Context(), rawID, token)
		switch {
		case err == nil:
			next.ServeHTTP(w, r)
		case errors.Is(err, ErrCSRFExpired):
			h.writeError(w, r, http.StatusUnauthorized, "token_expired",
				"the CSRF token has expired", false, 0)
		default:
			// Sentinels map to 403 permission_denied; storage failures to
			// 503 database_unavailable; the rest to 500 (ADR-0026 D2).
			h.writeSessionError(w, r, err, http.StatusForbidden, "permission_denied",
				"the CSRF token is not valid for this session")
		}
	})
}

// sameOriginCORS applies restrictive CORS to the identity routes: only
// same-origin requests proceed, and no Access-Control-Allow-Origin header is
// ever emitted (SEC-001). A cross-origin request — including an OPTIONS
// preflight — is rejected with 403 permission_denied.
func (h *Handler) sameOriginCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The OIDC callback is definitionally a cross-site top-level GET
		// navigation (app → provider → callback), so browsers may send
		// Origin: null or the provider's origin on it. The Origin check adds
		// no security value on this route — the callback's CSRF defense is
		// the single-use state plus the flow-binding cookie, both enforced
		// before any session exists — and rejecting such navigations would
		// break every sign-in in those browsers (P1-004 review round 3,
		// F1). Every other identity route keeps the check.
		if r.Method == http.MethodGet && r.URL.Path == "/v1/auth/oidc/callback" {
			next.ServeHTTP(w, r)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !originMatchesHost(origin, r.Host, h.policy.Scheme()) {
			h.writeError(w, r, http.StatusForbidden, "permission_denied",
				"cross-origin requests are not allowed", false, 0)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin reports whether the request's Origin header matches the request
// host and scheme. An absent Origin header is treated as same-origin:
// non-browser clients omit it, and the session-bound CSRF token remains the
// primary mutation defense.
func (h *Handler) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return originMatchesHost(origin, r.Host, h.policy.Scheme())
}

// originMatchesHost reports whether an Origin header value names the same
// scheme and host as the request. The scheme check matters: in loopback
// mode an https origin naming the same host is a different origin and must
// not pass (the listener serves plain HTTP there), and in HTTPS mode a
// downgrade to http is rejected as well.
func originMatchesHost(origin, host, scheme string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, scheme) {
		return false
	}
	return strings.EqualFold(parsed.Host, host)
}

// remoteIP extracts the client IP host part from RemoteAddr for the per-IP
// login bucket.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// errorEnvelope is the structured error contract
// (docs/contract/schemas/error-v1.schema.json).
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

// writeError emits the structured error envelope with a fresh request ID.
// retryAfterSeconds > 0 sets Retry-After and the envelope field (ADR-0012).
// The request parameter is accepted for call-site uniformity and future
// correlation logging; the envelope itself derives everything from the
// arguments.
func (h *Handler) writeError(w http.ResponseWriter, _ *http.Request, status int, code, message string, retryable bool, retryAfterSeconds int) {
	requestID, err := h.newRequestID()
	if err != nil {
		requestID = "00000000000000000000000000"
	}
	if retryAfterSeconds > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorEnvelope{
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

// writeJSON emits a struct response with the given media type.
func (h *Handler) writeJSON(w http.ResponseWriter, status int, mediaType string, payload any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeCanonicalJSON emits a response in the canonical JSON media type
// (P0-003 contract profile) using the shared canonical marshaler.
func (h *Handler) writeCanonicalJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := canonical.Marshal(canonicalValue(payload))
	if err != nil {
		h.writeError(w, nil, http.StatusInternalServerError, "internal_error",
			"could not encode response", false, 0)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", canonical.JSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte("\n"))
}

// canonicalValue converts a response struct into the map form the canonical
// marshaler accepts, preserving the contract field names.
func canonicalValue(payload any) any {
	switch value := payload.(type) {
	case csrfTokenResponse:
		return map[string]any{
			"schemaVersion": value.SchemaVersion,
			"kind":          value.Kind,
			"token":         value.Token,
			"expiresAt":     value.ExpiresAt,
		}
	default:
		return payload
	}
}
