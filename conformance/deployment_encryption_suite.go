package conformance

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
)

// DeploymentEncryptionSuite is the executable mapping for `make security
// SUITE=deployment_encryption` (P8-008, REQ SEC-001, SEC-003, CLT-005). It
// proves the complete SEC-003 deployment mode matrix on the real identity
// HTTP layer and configuration validation:
//
//   - HTTPS mode: __Host- session cookie with Secure/HttpOnly/SameSite=Lax
//     and the TLS 1.2+ listener floor enforced by configuration validation;
//   - explicit loopback HTTP development: the cookie may omit Secure but
//     keeps HttpOnly/SameSite and CSRF enforcement;
//   - non-loopback plain HTTP (explicit insecure opt-in): interactive
//     cookie/SPA authentication and login are disabled (403
//     insecure_transport) while API-key access keeps working;
//   - CSRF enforcement is retained in every interactive mode: missing,
//     wrong, and cross-origin mutations are refused, the valid session-bound
//     token passes.
func DeploymentEncryptionSuite() Suite {
	return Suite{
		Name: "deployment_encryption",
		Cases: []Case{
			{Name: "https_mode_cookie_matrix", Requirements: []string{"SEC-003", "SEC-001"}, Run: deploymentHTTPSCookies},
			{Name: "loopback_mode_cookie_matrix", Requirements: []string{"SEC-003"}, Run: deploymentLoopbackCookies},
			{Name: "non_loopback_disables_interactive_auth", Requirements: []string{"SEC-003", "SEC-001", "CLT-005"}, Run: deploymentNonLoopback},
			{Name: "csrf_enforcement_retained_in_secure_modes", Requirements: []string{"SEC-003", "SEC-001"}, Run: deploymentCSRFEnforcement},
			{Name: "tls_min_version_floor", Requirements: []string{"SEC-003"}, Run: deploymentTLSFloor},
		},
	}
}

// deploymentIdentityHandler builds the real P1-003 identity HTTP layer for
// one transport mode over the fixture's identity service.
func deploymentIdentityHandler(t *testing.T, ctx *Context, fixture *p2_009Fixture, mode identity.TransportMode) (*identity.Handler, identity.TransportPolicy) {
	t.Helper()
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy(%s): %v", mode, err)
	}
	handler, err := identity.NewHandler(fixture.identity, policy, nil,
		identity.WithHandlerClock(ctx.Clock.Now),
		identity.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(%s): %v", mode, err)
	}
	return handler, policy
}

// deploymentLogin posts one SPA-variant login and returns the response.
func deploymentLogin(t *testing.T, routes http.Handler, email, password string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/login",
		strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	return recorder
}

// deploymentSessionCookie logs in over HTTP and returns the issued session
// cookie, asserting the login succeeded.
func deploymentSessionCookie(t *testing.T, routes http.Handler, email, password string) *http.Cookie {
	t.Helper()
	resp := deploymentLogin(t, routes, email, password)
	if resp.Code != http.StatusOK {
		t.Fatalf("login status = %d, body: %s", resp.Code, resp.Body.String())
	}
	for _, cookie := range resp.Result().Cookies() {
		if cookie.Value != "" {
			return cookie
		}
	}
	t.Fatal("login issued no session cookie")
	return nil
}

// deploymentHTTPSCookies proves the HTTPS mode cookie matrix: the __Host-
// prefixed session cookie carries Secure, HttpOnly, SameSite=Lax, Path=/,
// and no Domain attribute (ADR-0018 section 3.1).
func deploymentHTTPSCookies(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	fixture.createUser(t, "admin@example.com", "correct-horse-battery-staple")
	handler, policy := deploymentIdentityHandler(t, ctx, fixture, identity.ModeHTTPS)
	routes := handler.Routes()

	cookie := deploymentSessionCookie(t, routes, "admin@example.com", "correct-horse-battery-staple")
	if cookie.Name != identity.SessionCookieNameHTTPS {
		t.Errorf("HTTPS cookie name = %q, want %q", cookie.Name, identity.SessionCookieNameHTTPS)
	}
	if !strings.HasPrefix(cookie.Name, "__Host-") {
		t.Errorf("HTTPS cookie name %q lacks the __Host- prefix", cookie.Name)
	}
	if !cookie.Secure {
		t.Error("HTTPS session cookie must carry Secure")
	}
	if !cookie.HttpOnly {
		t.Error("HTTPS session cookie must carry HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("HTTPS session cookie SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Errorf("HTTPS session cookie Path = %q, want /", cookie.Path)
	}
	if cookie.Domain != "" {
		t.Errorf("HTTPS session cookie must not carry a Domain attribute, got %q", cookie.Domain)
	}
	if policy.CookieSecure() != true || policy.InteractiveAuthEnabled() != true {
		t.Errorf("HTTPS policy = secure:%v interactive:%v", policy.CookieSecure(), policy.InteractiveAuthEnabled())
	}
}

// deploymentLoopbackCookies proves the explicit loopback development mode:
// the development cookie name omits Secure but retains HttpOnly and
// SameSite=Lax, and CSRF token issuance still requires the session cookie.
func deploymentLoopbackCookies(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	fixture.createUser(t, "admin@example.com", "correct-horse-battery-staple")
	handler, policy := deploymentIdentityHandler(t, ctx, fixture, identity.ModeLoopbackHTTP)
	routes := handler.Routes()

	cookie := deploymentSessionCookie(t, routes, "admin@example.com", "correct-horse-battery-staple")
	if cookie.Name != identity.SessionCookieNameLoopback {
		t.Errorf("loopback cookie name = %q, want %q", cookie.Name, identity.SessionCookieNameLoopback)
	}
	if cookie.Secure {
		t.Error("loopback development cookie may omit Secure, but must not be marked Secure against policy")
	}
	if !cookie.HttpOnly {
		t.Error("loopback session cookie must retain HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("loopback session cookie SameSite = %v, want Lax", cookie.SameSite)
	}
	if policy.CookieSecure() {
		t.Error("loopback policy must not require Secure")
	}

	// CSRF issuance still demands the session cookie in loopback mode.
	req := httptest.NewRequest(http.MethodGet, "/v1/auth/csrf", nil)
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("csrf without cookie status = %d, want 401", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/auth/csrf", nil)
	req.AddCookie(&http.Cookie{Name: policy.CookieName(), Value: cookie.Value})
	recorder = httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("csrf with cookie status = %d, body: %s", recorder.Code, recorder.Body.String())
	}
	var token struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &token); err != nil || token.Token == "" {
		t.Fatalf("csrf token response unparseable: %v body: %s", err, recorder.Body.String())
	}
}

// deploymentNonLoopback proves the explicit insecure opt-in mode: interactive
// cookie/SPA authentication and login are disabled (403 insecure_transport),
// API-key access is refused by default in that mode (403 insecure_transport),
// and only the ADDITIONAL explicit API-key opt-in
// (reqscope.WithAPIKeyNonLoopbackOptIn) permits API-key bearer
// authentication on the plaintext transport.
func deploymentNonLoopback(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	fixture.createUser(t, "admin@example.com", "correct-horse-battery-staple")
	handler, policy := deploymentIdentityHandler(t, ctx, fixture, identity.ModeNonLoopbackHTTP)
	routes := handler.Routes()

	if policy.InteractiveAuthEnabled() {
		t.Fatal("non-loopback policy must disable interactive authentication")
	}
	if policy.CookieName() != "" {
		t.Fatalf("non-loopback cookie name = %q, want empty (no cookie at all)", policy.CookieName())
	}

	resp := deploymentLogin(t, routes, "admin@example.com", "correct-horse-battery-staple")
	if resp.Code != http.StatusForbidden {
		t.Fatalf("non-loopback login status = %d, want 403; body: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "insecure_transport") {
		t.Fatalf("non-loopback login body missing insecure_transport: %s", resp.Body.String())
	}
	for _, cookie := range resp.Result().Cookies() {
		if cookie.Value != "" {
			t.Fatal("non-loopback login must not issue a session cookie")
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/auth/csrf", nil)
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), "insecure_transport") {
		t.Fatalf("non-loopback csrf = %d body: %s, want 403 insecure_transport", recorder.Code, recorder.Body.String())
	}

	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)

	// Without the additional opt-in, the mode refuses API-key bearer
	// authentication too: 403 insecure_transport.
	defaultHandler := fixture.api(t, ctx, identity.ModeNonLoopbackHTTP, false)
	defaultClient := newCLIClient(t, ctx, defaultHandler, secret)
	_, err := defaultClient.GetKey(context.Background(), application.Slug, "dev", "app", "missing")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("default non-loopback API-key err = %v, want *client.Error", err)
	}
	if clientErr.Status != http.StatusForbidden {
		t.Fatalf("default non-loopback API-key status = %d, want 403 insecure_transport", clientErr.Status)
	}

	// With the explicit API-key opt-in, bearer authentication works on the
	// plaintext transport (the operator accepted the risk): the missing key
	// is a plain 404, proving the credential authenticated.
	optInHandler := deploymentAPIKeyOptInHandler(t, ctx, fixture)
	optInClient := newCLIClient(t, ctx, optInHandler, secret)
	_, err = optInClient.GetKey(context.Background(), application.Slug, "dev", "app", "missing")
	if !errors.As(err, &clientErr) {
		t.Fatalf("opt-in non-loopback API-key err = %v, want *client.Error", err)
	}
	if clientErr.Status != http.StatusNotFound {
		t.Fatalf("opt-in API-key GetKey status = %d, want 404 (authenticated, key absent)", clientErr.Status)
	}
}

// deploymentAPIKeyOptInHandler builds the translation API stack for the
// non-loopback mode WITH the explicit API-key opt-in, mirroring
// p2_009Fixture.apiWithOptions plus reqscope.WithAPIKeyNonLoopbackOptIn.
func deploymentAPIKeyOptInHandler(t *testing.T, ctx *Context, fixture *p2_009Fixture) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(identity.ModeNonLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(fixture.identity, fixture.apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
		reqscope.WithAPIKeyNonLoopbackOptIn(),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(fixture.engine, fixture.applications,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	handler, err := translationapi.NewHandler(fixture.service, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return authenticator.Middleware(handler.Routes())
}

// deploymentCSRFEnforcement proves CSRF enforcement is retained in every
// interactive mode: a cookie-authenticated mutation without a token, with a
// wrong token, or from a cross-origin page is refused; the valid
// session-bound token passes.
func deploymentCSRFEnforcement(t *testing.T, ctx *Context) {
	for _, mode := range []identity.TransportMode{identity.ModeHTTPS, identity.ModeLoopbackHTTP} {
		t.Run(string(mode), func(t *testing.T) {
			fixture := newP2_009Fixture(t, ctx)
			// Nested subtests share the case's leg database, so each mode
			// uses its own user email.
			email := "admin-" + string(mode) + "@example.com"
			fixture.createUser(t, email, "correct-horse-battery-staple")
			handler, policy := deploymentIdentityHandler(t, ctx, fixture, mode)
			routes := handler.Routes()
			cookie := deploymentSessionCookie(t, routes, email, "correct-horse-battery-staple")

			// Issue the session-bound CSRF token through the real endpoint.
			req := httptest.NewRequest(http.MethodGet, "/v1/auth/csrf", nil)
			req.AddCookie(&http.Cookie{Name: policy.CookieName(), Value: cookie.Value})
			recorder := httptest.NewRecorder()
			routes.ServeHTTP(recorder, req)
			if recorder.Code != http.StatusOK {
				t.Fatalf("csrf issuance status = %d, body: %s", recorder.Code, recorder.Body.String())
			}
			var token struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &token); err != nil || token.Token == "" {
				t.Fatalf("csrf token unparseable: %v", err)
			}

			probe := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "mutation applied")
			})
			mux := http.NewServeMux()
			mux.Handle("POST /v1/mutation-probe", handler.RequireCSRF(probe))

			do := func(mutate func(*http.Request)) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/mutation-probe", nil)
				req.AddCookie(&http.Cookie{Name: policy.CookieName(), Value: cookie.Value})
				if mutate != nil {
					mutate(req)
				}
				recorder := httptest.NewRecorder()
				mux.ServeHTTP(recorder, req)
				return recorder
			}

			if resp := do(nil); resp.Code != http.StatusForbidden {
				t.Errorf("mutation without CSRF token = %d, want 403", resp.Code)
			}
			if resp := do(func(r *http.Request) { r.Header.Set(identity.CSRFHeader, "wrong-token") }); resp.Code != http.StatusForbidden {
				t.Errorf("mutation with wrong CSRF token = %d, want 403", resp.Code)
			}
			if resp := do(func(r *http.Request) {
				r.Header.Set(identity.CSRFHeader, token.Token)
				r.Header.Set("Origin", "http://evil.example")
			}); resp.Code != http.StatusForbidden {
				t.Errorf("cross-origin mutation with valid token = %d, want 403", resp.Code)
			}
			if resp := do(func(r *http.Request) { r.Header.Set(identity.CSRFHeader, token.Token) }); resp.Code != http.StatusOK {
				t.Errorf("mutation with valid session-bound token = %d, want 200; body: %s", resp.Code, resp.Body.String())
			}
		})
	}
}

// deploymentTLSFloor proves the configuration valley floor for listener
// security: HTTPS mode rejects TLS minimum versions below 1.2 and maps the
// accepted values onto the crypto/tls constants the listener uses.
func deploymentTLSFloor(t *testing.T, ctx *Context) {
	load := func(env ...string) (config.Config, error) {
		return config.Load(config.LoadOptions{Environ: env, SearchPaths: []string{}})
	}
	httpsEnv := func(minVersion string) []string {
		return []string{
			"I18N_HTTP__MODE=https",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
			"I18N_HTTP__TLS__MIN_VERSION=" + minVersion,
		}
	}

	for _, rejected := range []string{"1.0", "1.1", "0.9"} {
		if _, err := load(httpsEnv(rejected)...); err == nil {
			t.Errorf("HTTPS mode accepted TLS min version %q, want a validation error", rejected)
		} else if !strings.Contains(err.Error(), "TLS 1.2 or later") {
			t.Errorf("TLS %q rejection message = %q, want it to name the TLS 1.2 floor", rejected, err.Error())
		}
	}

	cfg, err := load(httpsEnv("1.2")...)
	if err != nil {
		t.Fatalf("HTTPS mode with TLS 1.2 rejected: %v", err)
	}
	if cfg.HTTP.TLS.MinVersionTLS() != tls.VersionTLS12 {
		t.Errorf("MinVersionTLS(1.2) = %#x, want tls.VersionTLS12", cfg.HTTP.TLS.MinVersionTLS())
	}
	cfg, err = load(httpsEnv("1.3")...)
	if err != nil {
		t.Fatalf("HTTPS mode with TLS 1.3 rejected: %v", err)
	}
	if cfg.HTTP.TLS.MinVersionTLS() != tls.VersionTLS13 {
		t.Errorf("MinVersionTLS(1.3) = %#x, want tls.VersionTLS13", cfg.HTTP.TLS.MinVersionTLS())
	}

	// TLS settings are refused outside HTTPS mode.
	if _, err := load("I18N_HTTP__MODE=loopback-http", "I18N_HTTP__TLS__MIN_VERSION=1.2"); err == nil {
		t.Error("loopback-http mode accepted TLS settings, want a validation error")
	}
}
