package conformance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/testutil"
)

// OIDCSuite is the executable mapping for `make security SUITE=oidc`
// (implementation plan P1-004, REQ AUTH-001, SEC-001). It runs the browser
// OIDC authorization-code flow security contract against the real production
// migrations on every selected backend leg with a fake in-process provider:
// authorization URL generation (state, nonce, PKCE S256), callback handling
// (valid, invalid/expired/replayed state, nonce mismatch, PKCE interception,
// ID token validation, token exchange failures), the flow-binding cookie
// login-CSRF defense (ADR-0027), callback rate limiting, external-identity
// mapping to existing users with no auto-provisioning, the SEC-003 transport
// mode, the OIDC audit action contracts (contract-only; the audit tables stay
// empty), and CLI-server-route absence.
//
// Per the P1-004 plan text this suite proves contract fixtures only: durable
// audit emission is P1-005 scope, no CLI device/token/refresh/revocation
// server endpoint exists (P2-001/P2-011), and no user is auto-provisioned
// (P1-005 owns bootstrap).
func OIDCSuite() Suite {
	return Suite{
		Name: "oidc",
		Cases: []Case{
			{Name: "authorization_url", Requirements: []string{"AUTH-001", "SEC-001"}, Run: oidcAuthorizationURL},
			{Name: "flow_binding_cookie", Requirements: []string{"SEC-001"}, Run: oidcFlowBindingCookie},
			{Name: "login_csrf", Requirements: []string{"SEC-001"}, Run: oidcLoginCSRF},
			{Name: "callback_success", Requirements: []string{"AUTH-001", "SEC-001"}, Run: oidcCallbackSuccess},
			{Name: "callback_rate_limit", Requirements: []string{"SEC-001"}, Run: oidcCallbackRateLimit},
			{Name: "state_validation", Requirements: []string{"SEC-001"}, Run: oidcStateValidation},
			{Name: "nonce_validation", Requirements: []string{"SEC-001"}, Run: oidcNonceValidation},
			{Name: "pkce_enforcement", Requirements: []string{"SEC-001"}, Run: oidcPKCEEnforcement},
			{Name: "id_token_validation", Requirements: []string{"SEC-001"}, Run: oidcIDTokenValidation},
			{Name: "token_exchange_failures", Requirements: []string{"SEC-001"}, Run: oidcTokenExchangeFailures},
			{Name: "user_mapping", Requirements: []string{"AUTH-001"}, Run: oidcUserMapping},
			{Name: "transport_mode", Requirements: []string{"SEC-001", "SEC-003"}, Run: oidcTransportMode},
			{Name: "audit_action_contracts", Requirements: []string{"AUTH-001"}, Run: oidcAuditActionContracts},
			{Name: "cli_route_absence", Requirements: []string{"AUTH-001", "SEC-001"}, Run: oidcCLIRouteAbsence},
			{Name: "oidc_disabled_routes_absent", Requirements: []string{"AUTH-001"}, Run: oidcDisabledRoutesAbsent},
		},
	}
}

// oidcFixture bundles the OIDC stack for one suite case on one backend leg.
type oidcFixture struct {
	handler  *identity.Handler
	service  *identity.Service
	provider *fakeConformanceOIDCProvider
	clock    *testutil.ManualClock
	events   *[]identity.AuditEvent
	ctx      *Context
	// binding is the most recent flow-binding cookie, playing the role of
	// the browser's cookie jar: startFlow captures it and callback presents
	// it back, exactly like a real browser navigating the flow (ADR-0027).
	binding *http.Cookie
}

// conformanceOIDCPKCEKey is the fixed PKCE derivation key for the suite.
var conformanceOIDCPKCEKey = []byte("0123456789abcdef0123456789abcdef")

// newOIDCFixture applies the production migrations and builds the OIDC stack
// over the leg database with the leg's manual clock and a fake provider whose
// clock is bound to the same manual clock.
func newOIDCFixture(t *testing.T, ctx *Context, mode identity.TransportMode) *oidcFixture {
	t.Helper()
	migrateProduction(t, ctx)
	provider := newFakeConformanceOIDCProvider(t)
	provider.now = ctx.Clock.Now
	client, err := identity.NewOIDCClient(context.Background(), identity.OIDCConfig{
		Issuer:       provider.issuer,
		ClientID:     provider.clientID,
		ClientSecret: provider.clientSecret,
		RedirectURI:  provider.redirectURI,
	}, identity.WithOIDCPKCEKey(conformanceOIDCPKCEKey), identity.WithOIDCHTTPClient(provider.server.Client()))
	if err != nil {
		t.Fatalf("NewOIDCClient: %v", err)
	}
	events := &[]identity.AuditEvent{}
	recorder := identity.AuditRecorderFunc(func(_ context.Context, event identity.AuditEvent) {
		*events = append(*events, event)
	})
	service, err := identity.NewService(ctx.DB, ctx.Backend, suiteHasher(t), suiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now), identity.WithAuditRecorder(recorder),
		identity.WithOIDCClient(client))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(generousRateLimit(), ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return &oidcFixture{
		handler:  handler,
		service:  service,
		provider: provider,
		clock:    ctx.Clock,
		events:   events,
		ctx:      ctx,
	}
}

// suiteHasher builds the fast suite hasher (the production parameter pin is
// verified by identity.TestDefaultHashParamsMatchADR0018).
func suiteHasher(t *testing.T) *identity.Hasher {
	t.Helper()
	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	return hasher
}

// startFlow performs POST /v1/auth/oidc/start, captures the flow-binding
// cookie into the fixture's browser jar, and returns the authorization URL
// query.
func (f *oidcFixture) startFlow(t *testing.T, body string) url.Values {
	t.Helper()
	recorder := doRequest(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", body, nil)
	if recorder.Code != http.StatusFound {
		t.Fatalf("oidc start status = %d, want 302; body=%s", recorder.Code, recorder.Body.String())
	}
	location := recorder.Header().Get("Location")
	if location == "" {
		t.Fatal("oidc start returned no Location header")
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == identity.OIDCBindingCookieNameHTTPS || cookie.Name == identity.OIDCBindingCookieNameLoopback {
			f.binding = cookie
		}
	}
	if f.binding == nil {
		t.Fatal("oidc start set no flow-binding cookie")
	}
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	return parsed.Query()
}

// callback performs GET /v1/auth/oidc/callback with the given query values,
// presenting the jar's flow-binding cookie like a browser would.
func (f *oidcFixture) callback(t *testing.T, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return f.callbackWithBinding(t, query, f.binding)
}

// callbackWithBinding performs the callback with an explicit binding cookie;
// a nil cookie sends none (the login-CSRF attack case, ADR-0027).
func (f *oidcFixture) callbackWithBinding(t *testing.T, query url.Values, binding *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "https://example.test/v1/auth/oidc/callback?"+query.Encode(), nil)
	request.RemoteAddr = "203.0.113.10:12345"
	if binding != nil {
		request.AddCookie(&http.Cookie{Name: binding.Name, Value: binding.Value})
	}
	recorder := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(recorder, request)
	return recorder
}

// sessionCookies returns the response's session cookies. Every callback
// response also carries the flow-binding clear cookie, which is not a
// session and must not count toward "issued a session" assertions.
func (f *oidcFixture) sessionCookies(recorder *httptest.ResponseRecorder) []*http.Cookie {
	var out []*http.Cookie
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == identity.SessionCookieNameHTTPS || cookie.Name == identity.SessionCookieNameLoopback {
			out = append(out, cookie)
		}
	}
	return out
}

// linkUser creates a user directly through the directory (bootstrap is P1-005
// scope) and links the external identity through the P1-004 primitive.
func (f *oidcFixture) linkUser(t *testing.T, email, subject string) identity.User {
	t.Helper()
	hash, err := suiteHasher(t).Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := f.service.Users().Create(context.Background(), email, "Suite User", hash)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	if err := f.service.LinkOIDCIdentity(context.Background(), f.provider.issuer, subject, user.ID); err != nil {
		t.Fatalf("LinkOIDCIdentity: %v", err)
	}
	return user
}

// auditReasonCounts counts recorded OIDC login failure reasons.
func (f *oidcFixture) auditReasonCounts() map[string]int {
	counts := map[string]int{}
	for _, event := range *f.events {
		if event.Action == identity.ActionOIDCLoginFailed {
			counts[event.Metadata["reason"]]++
		}
	}
	return counts
}

// oidcAuthorizationURL proves the start leg: a 302 to the provider
// authorization endpoint carrying response_type=code, the exact client ID and
// redirect URI, scope=openid, fresh 256-bit state and nonce, and an S256 PKCE
// challenge, with only SHA-256 hashes persisted at rest (ADR-0018 section
// 5.1).
func oidcAuthorizationURL(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	recorder := doRequest(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
	if recorder.Code != http.StatusFound {
		t.Fatalf("start status = %d, want 302", recorder.Code)
	}
	location := recorder.Header().Get("Location")
	if !strings.HasPrefix(location, f.provider.issuer+"/authorize?") {
		t.Errorf("Location = %q, want the provider authorization endpoint", location)
	}
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	query := parsed.Query()
	for name, want := range map[string]string{
		"response_type":         "code",
		"client_id":             f.provider.clientID,
		"redirect_uri":          f.provider.redirectURI,
		"scope":                 "openid",
		"code_challenge_method": "S256",
	} {
		if got := query.Get(name); got != want {
			t.Errorf("query %s = %q, want %q", name, got, want)
		}
	}
	state := query.Get("state")
	nonce := query.Get("nonce")
	challenge := query.Get("code_challenge")
	for name, value := range map[string]string{"state": state, "nonce": nonce, "code_challenge": challenge} {
		if len(value) != 43 {
			t.Errorf("%s length = %d, want 43 unpadded base64url characters", name, len(value))
		}
	}
	if strings.Contains(location, f.provider.clientSecret) {
		t.Error("authorization URL leaks the client secret")
	}
	// Only hashes persist at rest.
	var stateHash, nonceHash string
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT state_hash, nonce_hash FROM oidc_flow_states").Scan(&stateHash, &nonceHash); err != nil {
		t.Fatalf("read flow state: %v", err)
	}
	if !strings.HasPrefix(stateHash, "sha256:") || !strings.HasPrefix(nonceHash, "sha256:") {
		t.Errorf("flow state stores non-hash material: %q %q", stateHash, nonceHash)
	}
	if strings.Contains(stateHash, state) || strings.Contains(nonceHash, nonce) {
		t.Error("flow state row leaks raw state or nonce")
	}
}

// oidcCallbackSuccess proves the full flow on the leg backend: start, fake
// provider consent, callback, session cookie with the HTTPS attributes,
// redirect, and the contract audit events with no durable emission.
func oidcCallbackSuccess(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	user := f.linkUser(t, "oidc-suite@example.test", "suite-subject-1")

	query := f.startFlow(t, "")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-1")
	recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
	if recorder.Code != http.StatusFound {
		t.Fatalf("callback status = %d, want 302; body=%s", recorder.Code, recorder.Body.String())
	}
	if location := recorder.Header().Get("Location"); location != "/" {
		t.Errorf("callback Location = %q, want /", location)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("callback Cache-Control = %q, want no-store", got)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("Set-Cookie count = %d, want 2 (session + binding clear)", len(cookies))
	}
	var cookie *http.Cookie
	for _, c := range cookies {
		if c.Name == identity.SessionCookieNameHTTPS {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("callback issued no __Host-i18n_session cookie")
	}
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("session cookie = %+v, want __Host- Secure HttpOnly SameSite=Lax", cookie)
	}
	session, err := f.service.ValidateSession(context.Background(), cookie.Value)
	if err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}
	if session.UserID != user.ID {
		t.Errorf("session user = %q, want %q", session.UserID, user.ID)
	}
	var flowRows int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&flowRows); err != nil {
		t.Fatalf("count flow states: %v", err)
	}
	if flowRows != 0 {
		t.Errorf("flow states remaining = %d, want 0 (single-use)", flowRows)
	}
}

// oidcStateValidation proves state is the CSRF defense: unknown, expired, and
// replayed states all fail with one indistinguishable 401, and the state is
// single-use.
func oidcStateValidation(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "state-suite@example.test", "suite-subject-state")

	// Unknown state.
	recorder := f.callback(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"fake-code-1"}})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("unknown state status = %d, want 401", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "authentication_failed" {
		t.Errorf("unknown state code = %q, want authentication_failed", code)
	}

	// Expired state (past the fixed 10-minute flow lifetime).
	query := f.startFlow(t, "")
	state := query.Get("state")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-state")
	f.clock.Set(f.clock.Now().Add(identity.OIDCStateTTL + time.Second))
	recorder = f.callback(t, url.Values{"state": {state}, "code": {code}})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("expired state status = %d, want 401", recorder.Code)
	}
	if reasons := f.auditReasonCounts(); reasons["state_expired"] != 1 {
		t.Errorf("audit reasons = %v, want one state_expired", reasons)
	}

	// Replay: a consumed state never works again, even with a fresh code.
	f.clock.Set(f.clock.Now().Add(-identity.OIDCStateTTL)) // back inside the window
	query = f.startFlow(t, "")
	state = query.Get("state")
	code = f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-state")
	first := f.callback(t, url.Values{"state": {state}, "code": {code}})
	if first.Code != http.StatusFound {
		t.Fatalf("first callback status = %d, want 302", first.Code)
	}
	freshCode := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-state")
	replay := f.callback(t, url.Values{"state": {state}, "code": {freshCode}})
	if replay.Code != http.StatusUnauthorized {
		t.Errorf("replayed state status = %d, want 401", replay.Code)
	}
	if cookies := f.sessionCookies(replay); len(cookies) != 0 {
		t.Error("replayed callback issued a session cookie")
	}
}

// oidcNonceValidation proves the nonce check prevents replayed ID tokens: a
// token whose nonce does not match the flow-bound nonce hash fails closed.
func oidcNonceValidation(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "nonce-suite@example.test", "suite-subject-nonce")

	query := f.startFlow(t, "")
	code := f.provider.authorizeCode(query.Get("code_challenge"), "attacker-nonce", "suite-subject-nonce")
	recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("nonce mismatch status = %d, want 401", recorder.Code)
	}
	if reasons := f.auditReasonCounts(); reasons["nonce_mismatch"] != 1 {
		t.Errorf("audit reasons = %v, want one nonce_mismatch", reasons)
	}
	if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
		t.Error("nonce-mismatch callback issued a session cookie")
	}
}

// oidcPKCEEnforcement proves PKCE prevents code interception: a code bound to
// a different S256 challenge than the flow's derived verifier is rejected at
// the token endpoint and the login fails closed.
func oidcPKCEEnforcement(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "pkce-suite@example.test", "suite-subject-pkce")

	query := f.startFlow(t, "")
	// The intercepted code is bound to a challenge that does not match the
	// verifier the server derives from its own state.
	injected := f.provider.authorizeCodeWithExpiry(
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		query.Get("nonce"), "suite-subject-pkce", f.clock.Now().Add(5*time.Minute))
	recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {injected}})
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("pkce mismatch status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
	}
	if reasons := f.auditReasonCounts(); reasons["token_exchange_rejected"] != 1 {
		t.Errorf("audit reasons = %v, want one token_exchange_rejected", reasons)
	}
	if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
		t.Error("pkce-mismatch callback issued a session cookie")
	}
}

// oidcIDTokenValidation proves ID token validation fail-closed behavior:
// wrong issuer, wrong audience, bad signature, and expiry beyond the
// 60-second skew all fail; expiry within the skew still passes (ADR-0018
// section 5.1).
func oidcIDTokenValidation(t *testing.T, ctx *Context) {
	// Each subtest shares the case database, so every run uses a distinct
	// email and subject.
	runCase := func(t *testing.T, name string, mutate func(f *oidcFixture), wantStatus int) {
		f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
		f.linkUser(t, name+"@example.test", "suite-subject-"+name)
		mutate(f)
		query := f.startFlow(t, "")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-"+name)
		recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		if recorder.Code != wantStatus {
			t.Errorf("status = %d, want %d; body=%s", recorder.Code, wantStatus, recorder.Body.String())
		}
	}

	t.Run("wrong_issuer", func(t *testing.T) {
		runCase(t, "wrong-issuer", func(f *oidcFixture) {
			f.provider.claimsMutator = func(claims map[string]any) { claims["iss"] = "https://evil.example" }
		}, http.StatusUnauthorized)
	})
	t.Run("wrong_audience", func(t *testing.T) {
		runCase(t, "wrong-audience", func(f *oidcFixture) {
			f.provider.claimsMutator = func(claims map[string]any) { claims["aud"] = "someone-else" }
		}, http.StatusUnauthorized)
	})
	t.Run("bad_signature", func(t *testing.T) {
		runCase(t, "bad-signature", func(f *oidcFixture) {
			f.provider.tokenSigningKey = f.provider.otherKey(t)
		}, http.StatusUnauthorized)
	})
	t.Run("expired_beyond_skew", func(t *testing.T) {
		runCase(t, "expired-beyond", func(f *oidcFixture) {
			f.provider.claimsMutator = func(claims map[string]any) {
				claims["exp"] = f.clock.Now().Add(-2 * time.Minute).Unix()
			}
		}, http.StatusUnauthorized)
	})
	t.Run("expired_within_skew", func(t *testing.T) {
		runCase(t, "expired-within", func(f *oidcFixture) {
			f.provider.claimsMutator = func(claims map[string]any) {
				claims["exp"] = f.clock.Now().Add(-30 * time.Second).Unix()
			}
		}, http.StatusFound)
	})
}

// oidcTokenExchangeFailures proves exchange-leg failures fail closed: an
// expired code is a 401 credential failure, while a provider 5xx is a
// retryable 503 provider_unavailable, never a credential failure.
func oidcTokenExchangeFailures(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "exchange-suite@example.test", "suite-subject-exchange")

	// Expired code.
	query := f.startFlow(t, "")
	expired := f.provider.authorizeCodeWithExpiry(query.Get("code_challenge"), query.Get("nonce"),
		"suite-subject-exchange", f.clock.Now().Add(-time.Minute))
	recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {expired}})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("expired code status = %d, want 401", recorder.Code)
	}

	// Provider 5xx.
	query = f.startFlow(t, "")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-exchange")
	f.provider.setTokenStatus(http.StatusInternalServerError)
	recorder = f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
	f.provider.setTokenStatus(0)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Errorf("provider 5xx status = %d, want 503", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "provider_unavailable" {
		t.Errorf("provider 5xx code = %q, want provider_unavailable", code)
	}
	if recorder.Header().Get("Retry-After") == "" {
		t.Error("503 response carries no Retry-After header")
	}
}

// oidcUserMapping proves the (issuer, subject) mapping contract: an unknown
// identity fails closed with 403 and provisions nothing, a disabled user
// fails with the indistinguishable 401, and link conflicts never re-point an
// identity.
func oidcUserMapping(t *testing.T, ctx *Context) {
	// Unknown identity: 403, no auto-provisioning.
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	query := f.startFlow(t, "")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "unknown-subject")
	recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unknown identity status = %d, want 403", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "permission_denied" {
		t.Errorf("unknown identity code = %q, want permission_denied", code)
	}
	var userCount int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM users").Scan(&userCount); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if userCount != 0 {
		t.Errorf("unknown identity auto-provisioned %d users; no auto-provisioning is allowed", userCount)
	}
	if reasons := f.auditReasonCounts(); reasons["identity_not_linked"] != 1 {
		t.Errorf("audit reasons = %v, want one identity_not_linked", reasons)
	}

	// Disabled user: indistinguishable 401.
	f2 := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	user := f2.linkUser(t, "disabled-suite@example.test", "suite-subject-disabled")
	if err := f2.service.SetUserDisabled(context.Background(), user.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	query = f2.startFlow(t, "")
	code = f2.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-disabled")
	recorder = f2.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("disabled user status = %d, want 401", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "authentication_failed" {
		t.Errorf("disabled user code = %q, want authentication_failed", code)
	}

	// Link conflict never re-points the identity.
	other := f2.linkUser(t, "other-suite@example.test", "suite-subject-other")
	if err := f2.service.LinkOIDCIdentity(context.Background(), f2.provider.issuer, "suite-subject-disabled", other.ID); !errors.Is(err, identity.ErrOIDCIdentityConflict) {
		t.Errorf("LinkOIDCIdentity(conflict) error = %v, want ErrOIDCIdentityConflict", err)
	}
}

// oidcTransportMode proves the SEC-003 mode table for OIDC: non-loopback
// plain HTTP disables both OIDC routes with 403 insecure_transport and starts
// no flow.
func oidcTransportMode(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeNonLoopbackHTTP)
	recorder := doRequest(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("start status = %d, want 403", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "insecure_transport" {
		t.Errorf("start code = %q, want insecure_transport", code)
	}
	recorder = f.callback(t, url.Values{"state": {"x"}, "code": {"y"}})
	if recorder.Code != http.StatusForbidden {
		t.Errorf("callback status = %d, want 403", recorder.Code)
	}
	var flowRows int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&flowRows); err != nil {
		t.Fatalf("count flow states: %v", err)
	}
	if flowRows != 0 {
		t.Errorf("disabled transport created %d flow states, want 0", flowRows)
	}
}

// oidcAuditActionContracts proves the P1-004 audit contract: the OIDC action
// constants match the published fixture, link and login transitions fire the
// contract events through the recorder hook with non-secret metadata only,
// and no durable emission happens (the audit tables stay empty; P1-005 owns
// the durable appender).
func oidcAuditActionContracts(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "audit-suite@example.test", "suite-subject-audit")

	// Successful login.
	query := f.startFlow(t, "")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-audit")
	if recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}}); recorder.Code != http.StatusFound {
		t.Fatalf("success callback status = %d", recorder.Code)
	}
	// Failed login (unknown state).
	if recorder := f.callback(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"x"}}); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("failed callback status = %d", recorder.Code)
	}

	var linked, succeeded, failed int
	for _, event := range *f.events {
		switch event.Action {
		case identity.ActionOIDCLinked:
			linked++
		case identity.ActionOIDCLoginSucceeded:
			succeeded++
			if event.Metadata["method"] != "oidc" {
				t.Errorf("login.succeeded method = %q, want oidc", event.Metadata["method"])
			}
		case identity.ActionOIDCLoginFailed:
			failed++
		}
		for key, value := range event.Metadata {
			if strings.Contains(value, code) || strings.Contains(value, "fake-client-secret") || strings.Contains(value, query.Get("state")) {
				t.Errorf("audit metadata %q leaks flow secret material", key)
			}
		}
	}
	if linked != 1 || succeeded != 1 || failed != 1 {
		t.Errorf("audit contract events: linked=%d succeeded=%d failed=%d, want 1/1/1", linked, succeeded, failed)
	}

	// No durable emission before P1-005: the audit tables stay empty.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if count != 0 {
		t.Errorf("audit_events holds %d rows; P1-004 defines contracts only, durable emission is P1-005 scope", count)
	}
}

// oidcCLIRouteAbsence proves P1-004 exposes no CLI device/token/refresh/
// revocation server endpoint, no local JWKS route, and no logout route; the
// only OIDC routes are the browser start and callback.
func oidcCLIRouteAbsence(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	routes := f.handler.Routes()
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/auth/oidc/device-codes"},
		{http.MethodGet, "/v1/auth/oidc/device-codes:verify"},
		{http.MethodPost, "/v1/auth/oidc/device-codes:verify"},
		{http.MethodPost, "/v1/auth/oidc/token:poll"},
		{http.MethodPost, "/v1/auth/oidc/token:refresh"},
		{http.MethodPost, "/v1/auth/oidc/token:revoke"},
		{http.MethodGet, "/v1/auth/cli/status"},
		{http.MethodGet, "/v1/auth/jwks"},
		{http.MethodPost, "/v1/auth/logout"},
		{http.MethodPost, "/v1/auth/register"},
		{http.MethodGet, "/v1/auth/oidc/login"},
	} {
		recorder := doRequest(t, routes, route.method, route.path, `{}`, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (route must be absent)", route.method, route.path, recorder.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("%s %s issued cookies; absent routes must not create sessions", route.method, route.path)
		}
	}
	// Method-contract cases, asserted exactly (round-1 Tests minor 9): the
	// start and callback paths ARE registered, but only for their contract
	// methods, so the wrong method must be 405 Method Not Allowed — not 404
	// (which would mean the route is absent) and not a handler response.
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/auth/oidc/start"},
		{http.MethodPost, "/v1/auth/oidc/callback"},
	} {
		recorder := doRequest(t, routes, route.method, route.path, `{}`, nil)
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s status = %d, want 405 (path registered for its contract method only)", route.method, route.path, recorder.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("%s %s issued cookies; method-rejected routes must not create sessions", route.method, route.path)
		}
	}
}

// oidcDisabledRoutesAbsent proves that without an OIDC client the browser
// OIDC routes themselves are absent (enable/disable is a configuration
// decision, and a disabled configuration mounts nothing).
func oidcDisabledRoutesAbsent(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	service, err := identity.NewService(ctx.DB, ctx.Backend, suiteHasher(t), suiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if service.OIDCEnabled() {
		t.Fatal("OIDCEnabled() = true without a client")
	}
	policy, err := identity.NewTransportPolicy(identity.ModeHTTPS)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	handler, err := identity.NewHandler(service, policy, nil, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	routes := handler.Routes()
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/auth/oidc/start"},
		{http.MethodGet, "/v1/auth/oidc/callback"},
	} {
		recorder := doRequest(t, routes, route.method, route.path, "", nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 when OIDC is disabled", route.method, route.path, recorder.Code)
		}
	}
	// The service-level operations fail closed too.
	if _, err := service.BeginOIDCLogin(context.Background(), "", ""); !errors.Is(err, identity.ErrOIDCNotConfigured) {
		t.Errorf("BeginOIDCLogin error = %v, want ErrOIDCNotConfigured", err)
	}
}

// oidcFlowBindingCookie proves the flow-binding cookie contract (ADR-0027,
// P1-004 review F1): the start leg sets a short-lived __Host- prefixed,
// Secure, HttpOnly, SameSite=Lax cookie whose Max-Age matches the flow
// lifetime, and the start response carries Cache-Control: no-store.
func oidcFlowBindingCookie(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	recorder := doRequest(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
	if recorder.Code != http.StatusFound {
		t.Fatalf("start status = %d, want 302", recorder.Code)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("start Cache-Control = %q, want no-store", got)
	}
	var binding *http.Cookie
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == identity.OIDCBindingCookieNameHTTPS {
			binding = cookie
		}
	}
	if binding == nil {
		t.Fatal("start set no __Host-i18n_oidc_flow cookie")
	}
	if !strings.HasPrefix(binding.Name, "__Host-") || !binding.Secure || !binding.HttpOnly || binding.SameSite != http.SameSiteLaxMode {
		t.Errorf("binding cookie = %+v, want __Host- Secure HttpOnly SameSite=Lax", binding)
	}
	if binding.Path != "/" || binding.Domain != "" {
		t.Errorf("binding cookie Path/Domain = %q/%q, want / and empty", binding.Path, binding.Domain)
	}
	if binding.MaxAge <= 0 || binding.MaxAge > 600 {
		t.Errorf("binding cookie MaxAge = %d, want within the 10-minute flow lifetime", binding.MaxAge)
	}
	if binding.Value == "" {
		t.Error("binding cookie carries an empty value")
	}
}

// oidcLoginCSRF proves the login-CSRF defense (ADR-0027, P1-004 review F1): a
// callback URL captured by an attacker and replayed in a victim browser that
// lacks the flow-binding cookie issues no session, and the failure records
// the binding_mismatch audit reason.
func oidcLoginCSRF(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	f.linkUser(t, "csrf-suite@example.test", "suite-subject-csrf")

	query := f.startFlow(t, "")
	state := query.Get("state")
	code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-csrf")

	// The victim browser navigates to the captured callback URL with no
	// flow-binding cookie.
	recorder := f.callbackWithBinding(t, url.Values{"state": {state}, "code": {code}}, nil)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("cookieless callback status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
	}
	if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
		t.Error("cookieless callback issued a session cookie (login CSRF)")
	}
	if reasons := f.auditReasonCounts(); reasons["binding_mismatch"] != 1 {
		t.Errorf("audit reasons = %v, want one binding_mismatch", reasons)
	}

	// An attacker-chosen cookie value fails the same way.
	query = f.startFlow(t, "")
	code = f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "suite-subject-csrf")
	recorder = f.callbackWithBinding(t, url.Values{"state": {query.Get("state")}, "code": {code}},
		&http.Cookie{Name: f.binding.Name, Value: "attacker-controlled-value"})
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("wrong-cookie callback status = %d, want 401", recorder.Code)
	}
	if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
		t.Error("wrong-cookie callback issued a session cookie")
	}
	if reasons := f.auditReasonCounts(); reasons["binding_mismatch"] != 2 {
		t.Errorf("audit reasons = %v, want two binding_mismatch", reasons)
	}
}

// oidcCallbackRateLimit proves the callback charges the shared login per-IP
// bucket before any other work (P1-004 review F2): once the bucket is
// exhausted the callback answers 429 rate_limited with Retry-After instead of
// costing a database transaction per anonymous request.
func oidcCallbackRateLimit(t *testing.T, ctx *Context) {
	f := newOIDCFixture(t, ctx, identity.ModeHTTPS)
	policy, err := identity.NewTransportPolicy(identity.ModeHTTPS)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute:      60,
		PerIPBurst:          1,
		PerAccountPerMinute: 6000,
		PerAccountBurst:     1000,
	}, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(f.service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	routes := handler.Routes()

	first := doRequest(t, routes, http.MethodGet, "/v1/auth/oidc/callback?state=x&code=y", "", nil)
	if first.Code != http.StatusUnauthorized {
		t.Fatalf("first callback status = %d, want 401 (unknown state)", first.Code)
	}
	second := doRequest(t, routes, http.MethodGet, "/v1/auth/oidc/callback?state=x&code=y", "", nil)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled callback status = %d, want 429", second.Code)
	}
	if second.Header().Get("Retry-After") == "" {
		t.Error("429 callback carries no Retry-After header")
	}
	if cookies := f.sessionCookies(second); len(cookies) != 0 {
		t.Error("throttled callback issued a session cookie")
	}
}
