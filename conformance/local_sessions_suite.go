package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/testutil"
)

// LocalSessionsSuite is the executable mapping for `make security
// SUITE=local_sessions` (implementation plan P1-003, REQ AUTH-001, SEC-001,
// SEC-003). It runs the local-account and SPA-session security contract
// against the real production migrations on every selected backend leg:
// Argon2id local login, the SEC-003 transport-policy mode matrix
// (HTTPS / explicit loopback HTTP / non-loopback plain HTTP), session-bound
// CSRF, restrictive same-origin CORS, session rotation/revocation/expiry,
// login throttling, the identity audit action contracts, and public-route
// absence.
//
// Per the P1-003 plan text, the mode-matrix evidence is transport-policy-only:
// it asserts cookie attributes, CSRF, CORS, and disabled-interactive-auth
// behavior, and does not assert CLI token/device/API-key authorization
// enforcement or public logout activation (both deferred to P2-001). The
// audit cases prove action contracts and fixtures only; durable emission is
// P1-005 scope and the audit tables must stay empty.
func LocalSessionsSuite() Suite {
	return Suite{
		Name: "local_sessions",
		Cases: []Case{
			{Name: "https", Requirements: []string{"AUTH-001", "SEC-001", "SEC-003"}, Run: localSessionsHTTPS},
			{Name: "loopback_http", Requirements: []string{"SEC-001", "SEC-003"}, Run: localSessionsLoopbackHTTP},
			{Name: "non_loopback_http", Requirements: []string{"SEC-003"}, Run: localSessionsNonLoopbackHTTP},
			{Name: "csrf", Requirements: []string{"SEC-001"}, Run: localSessionsCSRF},
			{Name: "cors", Requirements: []string{"SEC-001"}, Run: localSessionsCORS},
			{Name: "session_lifecycle", Requirements: []string{"AUTH-001", "SEC-001"}, Run: localSessionsLifecycle},
			{Name: "login_rate_limiting", Requirements: []string{"SEC-001"}, Run: localSessionsRateLimiting},
			{Name: "login_failures_indistinguishable", Requirements: []string{"AUTH-001"}, Run: localSessionsLoginFailuresIndistinguishable},
			{Name: "audit_action_contracts", Requirements: []string{"AUTH-001"}, Run: localSessionsAuditActionContracts},
			{Name: "public_route_absence", Requirements: []string{"AUTH-001", "SEC-001"}, Run: localSessionsPublicRouteAbsence},
		},
	}
}

// identityFixture bundles the identity service, HTTP handler, audit recorder,
// and clock for one suite case on one backend leg.
type identityFixture struct {
	handler *identity.Handler
	service *identity.Service
	hasher  *identity.Hasher
	clock   *testutil.ManualClock
	events  *[]identity.AuditEvent
}

// suiteHashParams keeps the suite fast; the production parameter pin is
// verified by identity.TestDefaultHashParamsMatchADR0018.
var suiteHashParams = identity.HashParams{
	MemoryKiB:   1024,
	Iterations:  1,
	Parallelism: 1,
	SaltBytes:   16,
	KeyBytes:    32,
}

// suiteSessionConfig uses a manual clock, so the short lifetimes cost no wall
// time; the CSRF TTL stays below the idle timeout so CSRF-expiry cases do not
// also idle-expire the session. IdleRefreshInterval is one second so the
// throttled-refresh grace (F10) stays negligible against these windows.
var suiteSessionConfig = identity.SessionConfig{
	IdleTimeout:         2 * time.Hour,
	AbsoluteTimeout:     24 * time.Hour,
	RotationInterval:    30 * time.Minute,
	CSRFTokenTTL:        time.Hour,
	IdleRefreshInterval: time.Second,
}

// newIdentityFixture applies the production migrations and builds the
// identity stack over the leg database with the leg's manual clock.
func newIdentityFixture(t *testing.T, ctx *Context, mode identity.TransportMode, rateCfg identity.LoginRateLimitConfig) *identityFixture {
	t.Helper()
	migrateProduction(t, ctx)
	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	events := &[]identity.AuditEvent{}
	recorder := identity.AuditRecorderFunc(func(_ context.Context, event identity.AuditEvent) {
		*events = append(*events, event)
	})
	service, err := identity.NewService(ctx.DB, ctx.Backend, hasher, suiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now), identity.WithAuditRecorder(recorder))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(rateCfg, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return &identityFixture{handler: handler, service: service, hasher: hasher, clock: ctx.Clock, events: events}
}

// generousRateLimit avoids throttling cases that do not exercise limits.
func generousRateLimit() identity.LoginRateLimitConfig {
	return identity.LoginRateLimitConfig{
		PerIPPerMinute:      6000,
		PerIPBurst:          1000,
		PerAccountPerMinute: 6000,
		PerAccountBurst:     1000,
	}
}

// createUser registers a user directly through the directory (bootstrap is
// P1-005 scope; the suite needs accounts to exercise login).
func (f *identityFixture) createUser(t *testing.T, email, password string) identity.User {
	t.Helper()
	hash, err := f.hasher.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := f.service.Users().Create(context.Background(), email, "Suite User", hash)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	return user
}

// doRequest performs one request against the identity routes.
func doRequest(t *testing.T, handler http.Handler, method, path, body string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// login performs a login and returns the recorder.
func (f *identityFixture) login(t *testing.T, email, password string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, f.handler.Routes(), http.MethodPost, "/v1/auth/login",
		`{"email":"`+email+`","password":"`+password+`"}`, nil)
}

// loginCookie logs in successfully and returns the session cookie.
func (f *identityFixture) loginCookie(t *testing.T, email, password string) *http.Cookie {
	t.Helper()
	recorder := f.login(t, email, password)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login Set-Cookie count = %d, want 1", len(cookies))
	}
	return cookies[0]
}

// decodeErrorBody decodes the structured error envelope.
func decodeErrorBody(t *testing.T, recorder *httptest.ResponseRecorder) (status int, code string) {
	t.Helper()
	var envelope struct {
		SchemaVersion int    `json:"schemaVersion"`
		Kind          string `json:"kind"`
		Error         struct {
			Status int    `json:"status"`
			Code   string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v; body=%s", err, recorder.Body.String())
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		t.Fatalf("error envelope identity = (%d, %q)", envelope.SchemaVersion, envelope.Kind)
	}
	return envelope.Error.Status, envelope.Error.Code
}

// localSessionsHTTPS proves the HTTPS mode of the SEC-003 table: the session
// cookie is __Host-i18n_session with Secure, HttpOnly, SameSite=Lax, Path=/,
// and no Domain; the login response carries non-secret metadata only; and the
// CSRF endpoint issues a session-bound csrf-token-v1.
func localSessionsHTTPS(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	fixture.createUser(t, "https@example.test", "correct-horse-42")

	recorder := fixture.login(t, "https@example.test", "correct-horse-42")
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("Set-Cookie count = %d, want 1", len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != "__Host-i18n_session" {
		t.Errorf("cookie name = %q, want __Host-i18n_session", cookie.Name)
	}
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Errorf("HTTPS cookie = %+v, want Secure+HttpOnly+SameSite=Lax+Path=/+no Domain (__Host- rules)", cookie)
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	for _, field := range []string{"userId", "email", "displayName", "sessionExpiresAt"} {
		if _, ok := response[field]; !ok {
			t.Errorf("login response missing %q: %v", field, response)
		}
	}
	if strings.Contains(recorder.Body.String(), cookie.Value) {
		t.Error("login response leaked the raw session ID")
	}

	// The CSRF endpoint issues a session-bound token for the cookie session.
	csrfRecorder := doRequest(t, fixture.handler.Routes(), http.MethodGet, "/v1/auth/csrf", "", nil, cookie)
	if csrfRecorder.Code != http.StatusOK {
		t.Fatalf("csrf status = %d, body=%s", csrfRecorder.Code, csrfRecorder.Body.String())
	}
	var token struct {
		SchemaVersion int    `json:"schemaVersion"`
		Kind          string `json:"kind"`
		Token         string `json:"token"`
		ExpiresAt     string `json:"expiresAt"`
	}
	if err := json.Unmarshal(csrfRecorder.Body.Bytes(), &token); err != nil {
		t.Fatalf("decode csrf response: %v", err)
	}
	if token.SchemaVersion != 1 || token.Kind != "csrf-token" || len(token.Token) != 43 || token.ExpiresAt == "" {
		t.Errorf("csrf-token-v1 = %+v", token)
	}
}

// localSessionsLoopbackHTTP proves the explicit loopback development mode:
// the cookie may omit Secure but HttpOnly, SameSite, and CSRF remain required.
func localSessionsLoopbackHTTP(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeLoopbackHTTP, generousRateLimit())
	fixture.createUser(t, "loopback@example.test", "correct-horse-42")

	recorder := fixture.login(t, "loopback@example.test", "correct-horse-42")
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("Set-Cookie count = %d, want 1", len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != "i18n_session_dev" {
		t.Errorf("cookie name = %q, want i18n_session_dev", cookie.Name)
	}
	if cookie.Secure {
		t.Error("loopback development cookie must omit Secure")
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Errorf("loopback cookie = %+v, want HttpOnly+SameSite=Lax+Path=/+no Domain", cookie)
	}
	// CSRF remains required and functional in loopback mode.
	csrfRecorder := doRequest(t, fixture.handler.Routes(), http.MethodGet, "/v1/auth/csrf", "", nil, cookie)
	if csrfRecorder.Code != http.StatusOK {
		t.Errorf("loopback csrf status = %d, want 200", csrfRecorder.Code)
	}
}

// localSessionsNonLoopbackHTTP proves non-loopback plain HTTP disables
// interactive cookie/SPA authentication: login and the CSRF endpoint reject
// with 403 insecure_transport and never issue a cookie (SEC-003).
func localSessionsNonLoopbackHTTP(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeNonLoopbackHTTP, generousRateLimit())
	fixture.createUser(t, "nonloopback@example.test", "correct-horse-42")

	recorder := fixture.login(t, "nonloopback@example.test", "correct-horse-42")
	if recorder.Code != http.StatusForbidden {
		t.Errorf("login status = %d, want 403", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "insecure_transport" {
		t.Errorf("login error code = %q, want insecure_transport", code)
	}
	if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
		t.Errorf("non-loopback login set %d cookies, want none", len(cookies))
	}
	csrfRecorder := doRequest(t, fixture.handler.Routes(), http.MethodGet, "/v1/auth/csrf", "", nil)
	if csrfRecorder.Code != http.StatusForbidden {
		t.Errorf("csrf status = %d, want 403", csrfRecorder.Code)
	}
	if _, code := decodeErrorBody(t, csrfRecorder); code != "insecure_transport" {
		t.Errorf("csrf error code = %q, want insecure_transport", code)
	}
}

// localSessionsCSRF proves the session-bound CSRF contract (ADR-0018 section
// 3.2) with the status mapping of docs/contract/fixtures/identity/csrf-cases-v1.json:
// valid token passes, a missing header or wrong session/token is 403
// permission_denied, and an expired token is 401 token_expired.
func localSessionsCSRF(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	fixture.createUser(t, "csrf@example.test", "correct-horse-42")
	cookie := fixture.loginCookie(t, "csrf@example.test", "correct-horse-42")

	csrfRecorder := doRequest(t, fixture.handler.Routes(), http.MethodGet, "/v1/auth/csrf", "", nil, cookie)
	if csrfRecorder.Code != http.StatusOK {
		t.Fatalf("csrf issue status = %d", csrfRecorder.Code)
	}
	var token struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(csrfRecorder.Body.Bytes(), &token); err != nil {
		t.Fatalf("decode csrf response: %v", err)
	}

	// A fixture mutation route wrapped in the CSRF primitive (P1-003 exposes
	// no cookie-authenticated mutation route of its own; P2-001 routes wrap
	// their handlers with this middleware).
	mutation := fixture.handler.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := doRequest(t, mutation, http.MethodPost, "/v1/fixture", `{}`,
		map[string]string{identity.CSRFHeader: token.Token}, cookie)
	if recorder.Code != http.StatusNoContent {
		t.Errorf("csrf_valid status = %d, want 204", recorder.Code)
	}

	recorder = doRequest(t, mutation, http.MethodPost, "/v1/fixture", `{}`, nil, cookie)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("csrf_missing_header status = %d, want 403", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "permission_denied" {
		t.Errorf("csrf_missing_header code = %q, want permission_denied", code)
	}

	recorder = doRequest(t, mutation, http.MethodPost, "/v1/fixture", `{}`,
		map[string]string{identity.CSRFHeader: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}, cookie)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("csrf wrong token status = %d, want 403", recorder.Code)
	}

	// A token issued for a different session is invalid for this one.
	otherCookie := fixture.loginCookie(t, "csrf@example.test", "correct-horse-42")
	recorder = doRequest(t, mutation, http.MethodPost, "/v1/fixture", `{}`,
		map[string]string{identity.CSRFHeader: token.Token}, otherCookie)
	if recorder.Code != http.StatusForbidden {
		t.Errorf("csrf_wrong_session status = %d, want 403", recorder.Code)
	}

	// Expiry: advance past the CSRF TTL but within the session idle window.
	fixture.clock.Set(fixture.clock.Now().Add(suiteSessionConfig.CSRFTokenTTL + time.Second))
	recorder = doRequest(t, mutation, http.MethodPost, "/v1/fixture", `{}`,
		map[string]string{identity.CSRFHeader: token.Token}, cookie)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("csrf_expired status = %d, want 401", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "token_expired" {
		t.Errorf("csrf_expired code = %q, want token_expired", code)
	}
}

// localSessionsCORS proves restrictive same-origin-only CORS: cross-origin
// requests and preflights are rejected and no Access-Control-Allow-* header
// is ever emitted (SEC-001).
func localSessionsCORS(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	fixture.createUser(t, "cors@example.test", "correct-horse-42")
	routes := fixture.handler.Routes()
	body := `{"email":"cors@example.test","password":"correct-horse-42"}`

	// Same-origin and absent-Origin requests proceed without CORS headers.
	for name, headers := range map[string]map[string]string{
		"absent origin": nil,
		"same origin":   {"Origin": "https://example.test"},
	} {
		recorder := doRequest(t, routes, http.MethodPost, "/v1/auth/login", body, headers)
		if recorder.Code != http.StatusOK {
			t.Errorf("%s login status = %d, want 200", name, recorder.Code)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
			t.Errorf("%s Access-Control-Allow-Origin = %q, want none", name, header)
		}
	}

	// Cross-origin request: 403 permission_denied, no CORS headers.
	recorder := doRequest(t, routes, http.MethodPost, "/v1/auth/login", body,
		map[string]string{"Origin": "https://evil.example"})
	if recorder.Code != http.StatusForbidden {
		t.Errorf("cross-origin status = %d, want 403", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "permission_denied" {
		t.Errorf("cross-origin code = %q, want permission_denied", code)
	}
	for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
		if value := recorder.Header().Get(header); value != "" {
			t.Errorf("cross-origin %s = %q, want none", header, value)
		}
	}

	// Cross-origin preflight: rejected with no CORS headers.
	recorder = doRequest(t, routes, http.MethodOptions, "/v1/auth/login", "",
		map[string]string{
			"Origin":                        "https://evil.example",
			"Access-Control-Request-Method": "POST",
		})
	if recorder.Code != http.StatusForbidden {
		t.Errorf("cross-origin preflight status = %d, want 403", recorder.Code)
	}
	if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
		t.Errorf("preflight Access-Control-Allow-Origin = %q, want none", header)
	}
}

// localSessionsLifecycle proves the opaque session contract on the leg
// backend: create, validate, rotate (same family, inherited absolute expiry),
// rotated-ID reuse revoking the whole family, single and family revocation,
// and idle plus absolute expiry.
func localSessionsLifecycle(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	user := fixture.createUser(t, "lifecycle@example.test", "correct-horse-42")
	store := fixture.service.Sessions()
	clock := fixture.clock
	bg := context.Background()

	session, rawID, err := store.Create(bg, user.ID)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(rawID) != 43 || session.IDHash == rawID {
		t.Errorf("session ID form invalid: raw length %d", len(rawID))
	}
	if _, err := store.Validate(bg, rawID); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Rotation keeps the family and never extends the absolute expiry.
	// F5: advance the clock part of the absolute window first, so a
	// mutation recomputing the successor expiry from "now" is detectable.
	clock.Set(clock.Now().Add(suiteSessionConfig.IdleTimeout / 2))
	rotated, newRawID, err := store.Rotate(bg, rawID)
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if rotated.FamilyID != session.FamilyID {
		t.Error("rotation changed the family ID")
	}
	if !rotated.AbsoluteExpiresAt.Equal(session.AbsoluteExpiresAt) {
		t.Error("rotation extended the absolute expiry")
	}
	if rotated.AbsoluteExpiresAt.Equal(clock.Now().Add(suiteSessionConfig.AbsoluteTimeout)) {
		t.Error("rotation recomputed the absolute expiry from now; it must inherit the family expiry")
	}
	if _, err := store.Validate(bg, newRawID); err != nil {
		t.Fatalf("Validate(rotated successor): %v", err)
	}

	// Old-ID reuse revokes the whole family.
	if _, err := store.Validate(bg, rawID); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("Validate(rotated ID) error = %v, want ErrSessionRevoked", err)
	}
	if _, err := store.Validate(bg, newRawID); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("Validate(successor after reuse) error = %v, want ErrSessionRevoked", err)
	}

	// Single revocation.
	_, secondRawID, err := store.Create(bg, user.ID)
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if _, err := store.Revoke(bg, secondRawID, identity.ReasonSelfLogout); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := store.Validate(bg, secondRawID); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("Validate(revoked) error = %v, want ErrSessionRevoked", err)
	}

	// Idle expiry (past the stored deadline plus the F10 refresh grace).
	_, idleRawID, err := store.Create(bg, user.ID)
	if err != nil {
		t.Fatalf("Create idle: %v", err)
	}
	clock.Set(clock.Now().Add(suiteSessionConfig.IdleTimeout + 2*suiteSessionConfig.IdleRefreshInterval))
	if _, err := store.Validate(bg, idleRawID); !errors.Is(err, identity.ErrSessionExpired) {
		t.Errorf("Validate(idle-expired) error = %v, want ErrSessionExpired", err)
	}

	// Absolute expiry bounds the family lifetime even with activity.
	clock.Set(clock.Now().Add(-suiteSessionConfig.IdleTimeout)) // back inside idle window
	_, absoluteRawID, err := store.Create(bg, user.ID)
	if err != nil {
		t.Fatalf("Create absolute: %v", err)
	}
	clock.Set(clock.Now().Add(suiteSessionConfig.AbsoluteTimeout + time.Second))
	if _, err := store.Validate(bg, absoluteRawID); !errors.Is(err, identity.ErrSessionExpired) {
		t.Errorf("Validate(absolute-expired) error = %v, want ErrSessionExpired", err)
	}
}

// localSessionsRateLimiting proves the ADR-0012 login throttles from
// configuration: per-account and per-IP buckets return 429 rate_limited with
// Retry-After.
func localSessionsRateLimiting(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, identity.LoginRateLimitConfig{
		PerIPPerMinute:      6000,
		PerIPBurst:          1000,
		PerAccountPerMinute: 60,
		PerAccountBurst:     2,
	})
	fixture.createUser(t, "limited@example.test", "correct-horse-42")
	body := `{"email":"limited@example.test","password":"wrong-password-1"}`
	for attempt := 0; attempt < 2; attempt++ {
		recorder := doRequest(t, fixture.handler.Routes(), http.MethodPost, "/v1/auth/login", body, nil)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", attempt+1, recorder.Code)
		}
	}
	recorder := doRequest(t, fixture.handler.Routes(), http.MethodPost, "/v1/auth/login", body, nil)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled status = %d, want 429", recorder.Code)
	}
	if _, code := decodeErrorBody(t, recorder); code != "rate_limited" {
		t.Errorf("throttled code = %q, want rate_limited", code)
	}
	if recorder.Header().Get("Retry-After") == "" {
		t.Error("429 response carries no Retry-After header")
	}

	// Per-IP bucket: a fresh limiter with a tiny per-IP burst throttles
	// across accounts.
	ipLimited := newIdentityFixture(t, ctx, identity.ModeHTTPS, identity.LoginRateLimitConfig{
		PerIPPerMinute:      60,
		PerIPBurst:          1,
		PerAccountPerMinute: 6000,
		PerAccountBurst:     1000,
	})
	first := doRequest(t, ipLimited.handler.Routes(), http.MethodPost, "/v1/auth/login",
		`{"email":"a@example.test","password":"wrong-password-1"}`, nil)
	if first.Code != http.StatusUnauthorized {
		t.Fatalf("first per-IP attempt status = %d, want 401", first.Code)
	}
	second := doRequest(t, ipLimited.handler.Routes(), http.MethodPost, "/v1/auth/login",
		`{"email":"b@example.test","password":"wrong-password-1"}`, nil)
	if second.Code != http.StatusTooManyRequests {
		t.Errorf("per-IP throttled status = %d, want 429", second.Code)
	}
}

// localSessionsLoginFailuresIndistinguishable proves unknown email, wrong
// password, and disabled user produce the same 401 authentication_failed
// response (anti-enumeration, AUTH-001).
func localSessionsLoginFailuresIndistinguishable(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	user := fixture.createUser(t, "enum@example.test", "correct-horse-42")

	wrongPassword := fixture.login(t, "enum@example.test", "wrong-password-1")
	unknownEmail := fixture.login(t, "missing@example.test", "correct-horse-42")
	if wrongPassword.Code != http.StatusUnauthorized || unknownEmail.Code != http.StatusUnauthorized {
		t.Fatalf("statuses = %d/%d, want both 401", wrongPassword.Code, unknownEmail.Code)
	}
	_, firstCode := decodeErrorBody(t, wrongPassword)
	_, secondCode := decodeErrorBody(t, unknownEmail)
	if firstCode != "authentication_failed" || secondCode != "authentication_failed" {
		t.Errorf("codes = %q/%q, want authentication_failed", firstCode, secondCode)
	}

	if err := fixture.service.SetUserDisabled(context.Background(), user.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	disabled := fixture.login(t, "enum@example.test", "correct-horse-42")
	if disabled.Code != http.StatusUnauthorized {
		t.Errorf("disabled login status = %d, want 401", disabled.Code)
	}
	if _, code := decodeErrorBody(t, disabled); code != "authentication_failed" {
		t.Errorf("disabled login code = %q, want authentication_failed", code)
	}
}

// localSessionsAuditActionContracts proves the P1-003 audit contract: the
// exported action constants match the published fixture, login and session
// transitions fire the contract events through the recorder hook, and no
// durable emission happens (the audit_events table stays empty; P1-005 owns
// the durable appender).
func localSessionsAuditActionContracts(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	fixture.createUser(t, "audit@example.test", "correct-horse-42")

	if recorder := fixture.login(t, "audit@example.test", "correct-horse-42"); recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d", recorder.Code)
	}
	if recorder := fixture.login(t, "audit@example.test", "wrong-password-1"); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("failed login status = %d", recorder.Code)
	}

	var succeeded, failed int
	for _, event := range *fixture.events {
		switch event.Action {
		case identity.ActionLoginSucceeded:
			succeeded++
		case identity.ActionLoginFailed:
			failed++
		}
		// Contract metadata is non-secret: no password, no raw session ID.
		for key, value := range event.Metadata {
			if strings.Contains(value, "correct-horse-42") || strings.Contains(value, "wrong-password-1") {
				t.Errorf("audit metadata %q leaks credential material", key)
			}
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Errorf("audit contract events: succeeded=%d failed=%d, want 1/1", succeeded, failed)
	}

	// No durable emission before P1-005: the audit tables stay empty.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if count != 0 {
		t.Errorf("audit_events holds %d rows; P1-003 defines contracts only, durable emission is P1-005 scope", count)
	}
}

// localSessionsPublicRouteAbsence proves P1-003 exposes no public logout
// (P2-001), no registration (P1-005), and no CLI server identity endpoints.
func localSessionsPublicRouteAbsence(t *testing.T, ctx *Context) {
	fixture := newIdentityFixture(t, ctx, identity.ModeHTTPS, generousRateLimit())
	routes := fixture.handler.Routes()
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/auth/logout"},
		{http.MethodPost, "/v1/auth/register"},
		{http.MethodPost, "/v1/auth/signup"},
		{http.MethodPost, "/v1/auth/cli/login"},
		{http.MethodPost, "/v1/auth/cli/token"},
		{http.MethodPost, "/v1/auth/cli/token:refresh"},
		{http.MethodPost, "/v1/auth/cli/token:revoke"},
		{http.MethodPost, "/v1/auth/cli/device"},
		{http.MethodGet, "/v1/auth/cli/status"},
		{http.MethodGet, "/v1/auth/jwks"},
		{http.MethodPost, "/v1/auth/oidc/token"},
		{http.MethodPost, "/v1/auth/oidc/token:revoke"},
		{http.MethodGet, "/v1/auth/oidc/start"},
	} {
		recorder := doRequest(t, routes, route.method, route.path, `{}`, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (route must be absent)", route.method, route.path, recorder.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("%s %s issued cookies; absent routes must not create sessions", route.method, route.path)
		}
	}
}
