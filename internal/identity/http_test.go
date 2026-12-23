package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// newTestHandler builds a handler over a real migrated database with a manual
// clock, a fast hasher, and a generous rate limiter.
func newTestHandler(t *testing.T, db DB, backend contract.Backend, mode TransportMode, clock *testutil.ManualClock) (*Handler, *Service) {
	t.Helper()
	service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(), WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	policy, err := NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
		PerIPPerMinute:      6000,
		PerIPBurst:          1000,
		PerAccountPerMinute: 6000,
		PerAccountBurst:     1000,
	}, clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := NewHandler(service, policy, limiter, WithHandlerClock(clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return handler, service
}

// testHost is the consistent request host used by doJSON so Origin checks
// are deterministic.
const testHost = "example.test"

// doJSON performs one JSON request against the handler routes.
func doJSON(t *testing.T, handler http.Handler, method, path, body string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "https://"+testHost+path, strings.NewReader(body))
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

// decodeError decodes the structured error envelope.
func decodeError(t *testing.T, recorder *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v; body=%s", err, recorder.Body.String())
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		t.Fatalf("error envelope identity = (%d, %q)", envelope.SchemaVersion, envelope.Kind)
	}
	return envelope.Error
}

func TestTransportPolicyModeMatrix(t *testing.T) {
	t.Parallel()
	https, err := NewTransportPolicy(ModeHTTPS)
	if err != nil {
		t.Fatalf("NewTransportPolicy(https): %v", err)
	}
	if !https.InteractiveAuthEnabled() || !https.CookieSecure() || https.CookieName() != "__Host-i18n_session" {
		t.Errorf("https policy = enabled %t secure %t name %q", https.InteractiveAuthEnabled(), https.CookieSecure(), https.CookieName())
	}
	loopback, err := NewTransportPolicy(ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy(loopback): %v", err)
	}
	if !loopback.InteractiveAuthEnabled() || loopback.CookieSecure() || loopback.CookieName() != "i18n_session_dev" {
		t.Errorf("loopback policy = enabled %t secure %t name %q", loopback.InteractiveAuthEnabled(), loopback.CookieSecure(), loopback.CookieName())
	}
	nonLoopback, err := NewTransportPolicy(ModeNonLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy(non-loopback): %v", err)
	}
	if nonLoopback.InteractiveAuthEnabled() || nonLoopback.CookieName() != "" {
		t.Errorf("non-loopback policy = enabled %t name %q, want disabled with no cookie", nonLoopback.InteractiveAuthEnabled(), nonLoopback.CookieName())
	}
	if _, err := NewTransportPolicy("ftp"); err == nil {
		t.Error("NewTransportPolicy accepted an unknown mode")
	}

	// Cookie attributes per mode (ADR-0018 section 3.1).
	expires := time.Date(2026, time.January, 9, 3, 4, 5, 0, time.UTC)
	httpsCookie := https.SessionCookie("raw-id", expires)
	if !httpsCookie.Secure || !httpsCookie.HttpOnly || httpsCookie.SameSite != http.SameSiteLaxMode ||
		httpsCookie.Path != "/" || httpsCookie.Domain != "" || httpsCookie.Name != "__Host-i18n_session" {
		t.Errorf("https cookie = %+v", httpsCookie)
	}
	loopbackCookie := loopback.SessionCookie("raw-id", expires)
	if loopbackCookie.Secure || !loopbackCookie.HttpOnly || loopbackCookie.SameSite != http.SameSiteLaxMode ||
		loopbackCookie.Path != "/" || loopbackCookie.Domain != "" || loopbackCookie.Name != "i18n_session_dev" {
		t.Errorf("loopback cookie = %+v", loopbackCookie)
	}
}

func TestLoginHTTPSModeSetsSecureCookie(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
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
			t.Errorf("HTTPS cookie attributes = %+v, want Secure+HttpOnly+SameSite=Lax+Path=/+no Domain", cookie)
		}
		if cookie.Value == "" {
			t.Error("cookie carries no session ID")
		}
		// The response carries non-secret metadata only.
		var response loginResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode login response: %v", err)
		}
		if response.UserID == "" || response.Email != "login@example.test" || response.DisplayName == "" || response.SessionExpiresAt == "" {
			t.Errorf("login response = %+v", response)
		}
		if strings.Contains(recorder.Body.String(), cookie.Value) {
			t.Error("response body leaked the raw session ID")
		}
	})
}

func TestLoginLoopbackModeOmitsSecure(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeLoopbackHTTP, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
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
		if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
			t.Errorf("loopback cookie attributes = %+v, want HttpOnly+SameSite=Lax+Path=/", cookie)
		}
	})
}

func TestLoginNonLoopbackModeDisabled(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeNonLoopbackHTTP, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("login status = %d, want 403", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "insecure_transport" {
			t.Errorf("error code = %q, want insecure_transport", body.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("non-loopback login set %d cookies, want none", len(cookies))
		}
		// The CSRF endpoint is interactive auth too: also disabled.
		recorder = doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("csrf status = %d, want 403", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "insecure_transport" {
			t.Errorf("csrf error code = %q, want insecure_transport", body.Code)
		}
	})
}

func TestLoginFailuresAreIdentical(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		user := createTestUser(t, service, "login@example.test", "correct-horse-42")

		wrongPassword := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"wrong-password-1"}`, nil)
		unknownEmail := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"missing@example.test","password":"correct-horse-42"}`, nil)
		if wrongPassword.Code != http.StatusUnauthorized || unknownEmail.Code != http.StatusUnauthorized {
			t.Fatalf("statuses = %d and %d, want both 401", wrongPassword.Code, unknownEmail.Code)
		}
		first := decodeError(t, wrongPassword)
		second := decodeError(t, unknownEmail)
		if first.Code != "authentication_failed" || second.Code != "authentication_failed" {
			t.Errorf("codes = %q and %q, want authentication_failed", first.Code, second.Code)
		}
		if first.Message != second.Message {
			t.Errorf("messages differ: %q vs %q; account enumeration is possible", first.Message, second.Message)
		}

		// Disabled user with the correct password gets the same 401 body.
		if err := service.SetUserDisabled(context.Background(), user.ID, true); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		disabled := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
		if disabled.Code != http.StatusUnauthorized {
			t.Fatalf("disabled login status = %d, want 401", disabled.Code)
		}
		third := decodeError(t, disabled)
		if third.Code != first.Code || third.Message != first.Message {
			t.Errorf("disabled login response differs: %+v vs %+v", third, first)
		}
	})
}

func TestLoginRejectsMalformedAndCLIRequests(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")
		routes := handler.Routes()

		cases := []struct {
			name string
			body string
			code string
		}{
			{"malformed json", `{"email":`, "invalid_json"},
			{"unknown field", `{"email":"login@example.test","password":"correct-horse-42","admin":true}`, "unknown_field"},
			{"cli flow deferred", `{"email":"login@example.test","password":"correct-horse-42","flow":"cli","clientId":"i18nctl"}`, "validation_failed"},
			{"missing password", `{"email":"login@example.test"}`, "validation_failed"},
			{"missing email", `{"password":"correct-horse-42"}`, "validation_failed"},
		}
		for _, testCase := range cases {
			recorder := doJSON(t, routes, "POST", "/v1/auth/login", testCase.body, nil)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", testCase.name, recorder.Code)
				continue
			}
			if body := decodeError(t, recorder); body.Code != testCase.code {
				t.Errorf("%s: code = %q, want %q", testCase.name, body.Code, testCase.code)
			}
		}
	})
}

func TestLoginRejectsOversizedBody(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")
		oversized := `{"email":"login@example.test","password":"` + strings.Repeat("a", maxLoginBodyBytes) + `"}`
		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login", oversized, nil)
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized login status = %d, want 413", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "payload_too_large" {
			t.Errorf("oversized login code = %q, want payload_too_large", body.Code)
		}
	})
}

func TestLoginRateLimiting(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		createTestUser(t, service, "login@example.test", "correct-horse-42")
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		// Per-account: 2 per minute burst 2; per-IP generous.
		limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute:      6000,
			PerIPBurst:          1000,
			PerAccountPerMinute: 60,
			PerAccountBurst:     2,
		}, clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		handler, err := NewHandler(service, policy, limiter, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		routes := handler.Routes()
		body := `{"email":"login@example.test","password":"wrong-password-1"}`
		for i := 0; i < 2; i++ {
			recorder := doJSON(t, routes, "POST", "/v1/auth/login", body, nil)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d status = %d, want 401", i+1, recorder.Code)
			}
		}
		recorder := doJSON(t, routes, "POST", "/v1/auth/login", body, nil)
		if recorder.Code != http.StatusTooManyRequests {
			t.Fatalf("throttled status = %d, want 429", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "rate_limited" || !body.Retryable {
			t.Errorf("throttled error = %+v, want rate_limited retryable", body)
		}
		if retryAfter := recorder.Header().Get("Retry-After"); retryAfter == "" {
			t.Error("429 response carries no Retry-After header")
		}
		// A different account is not throttled by the first account's bucket.
		other := doJSON(t, routes, "POST", "/v1/auth/login",
			`{"email":"other@example.test","password":"wrong-password-1"}`, nil)
		if other.Code != http.StatusUnauthorized {
			t.Errorf("other account status = %d, want 401 (independent bucket)", other.Code)
		}
	})
}

func TestLoginPerIPRateLimiting(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute:      60,
			PerIPBurst:          2,
			PerAccountPerMinute: 6000,
			PerAccountBurst:     1000,
		}, clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		handler, err := NewHandler(service, policy, limiter, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		routes := handler.Routes()
		// Each attempt uses a different account so only the per-IP bucket
		// can throttle.
		for i := 0; i < 2; i++ {
			recorder := doJSON(t, routes, "POST", "/v1/auth/login",
				`{"email":"user`+string(rune('a'+i))+`@example.test","password":"wrong-password-1"}`, nil)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d status = %d, want 401", i+1, recorder.Code)
			}
		}
		recorder := doJSON(t, routes, "POST", "/v1/auth/login",
			`{"email":"userc@example.test","password":"wrong-password-1"}`, nil)
		if recorder.Code != http.StatusTooManyRequests {
			t.Errorf("per-IP throttled status = %d, want 429", recorder.Code)
		}
	})
}

// loginAndCookie logs in and returns the session cookie.
func loginAndCookie(t *testing.T, handler *Handler, email, password string) *http.Cookie {
	t.Helper()
	recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
		`{"email":"`+email+`","password":"`+password+`"}`, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login Set-Cookie count = %d, want 1", len(cookies))
	}
	return cookies[0]
}

func TestCSRFEndpointIssuesSessionBoundToken(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "csrf@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "csrf@example.test", "correct-horse-42")

		// Missing cookie: 401 authentication_required.
		recorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("csrf without cookie status = %d, want 401", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "authentication_required" {
			t.Errorf("code = %q, want authentication_required", body.Code)
		}

		// Valid session: 200 csrf-token-v1.
		recorder = doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		if recorder.Code != http.StatusOK {
			t.Fatalf("csrf status = %d, body=%s", recorder.Code, recorder.Body.String())
		}
		if contentType := recorder.Header().Get("Content-Type"); contentType != "application/vnd.i18n.canonical+json; schema=1" {
			t.Errorf("csrf Content-Type = %q", contentType)
		}
		var token csrfTokenResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &token); err != nil {
			t.Fatalf("decode csrf response: %v", err)
		}
		if token.SchemaVersion != 1 || token.Kind != "csrf-token" || len(token.Token) != 43 || token.ExpiresAt == "" {
			t.Errorf("csrf response = %+v", token)
		}

		// Invalid session cookie: 401 authentication_failed.
		bad := *cookie
		bad.Value = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		recorder = doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, &bad)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("csrf with unknown session status = %d, want 401", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "authentication_failed" {
			t.Errorf("code = %q, want authentication_failed", body.Code)
		}
	})
}

func TestCSRFEndpointRotatesDueSession(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "csrf@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "csrf@example.test", "correct-horse-42")

		// Advance past the rotation interval; the CSRF endpoint rotates the
		// session and issues a token bound to the successor ID.
		cfg := fastSessionConfig()
		clock.Set(clock.Now().Add(cfg.RotationInterval + time.Second))
		recorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		if recorder.Code != http.StatusOK {
			t.Fatalf("csrf status = %d, body=%s", recorder.Code, recorder.Body.String())
		}
		cookies := recorder.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("rotation Set-Cookie count = %d, want 1", len(cookies))
		}
		if cookies[0].Value == cookie.Value {
			t.Error("rotation did not change the session ID")
		}
		// The old ID is now rotated; presenting it revokes the family.
		recorder = doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("old-ID status = %d, want 401", recorder.Code)
		}
		// And the successor was revoked by the family-reuse detection.
		recorder = doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookies[0])
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("successor status = %d, want 401 after family revocation", recorder.Code)
		}
	})
}

func TestRequireCSRFMiddleware(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "csrf@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "csrf@example.test", "correct-horse-42")

		// Issue a token through the real endpoint.
		recorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		if recorder.Code != http.StatusOK {
			t.Fatalf("csrf issue status = %d", recorder.Code)
		}
		var token csrfTokenResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &token); err != nil {
			t.Fatalf("decode csrf response: %v", err)
		}

		// A fixture mutation route wrapped in RequireCSRF.
		mutation := handler.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))

		// Valid token + same origin: 204.
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: token.Token, "Origin": "https://" + testHost}, cookie)
		if recorder.Code != http.StatusNoContent {
			t.Errorf("valid CSRF mutation status = %d, want 204", recorder.Code)
		}
		// Missing header: 403 permission_denied (csrf_missing_header fixture).
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`, nil, cookie)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("missing header status = %d, want 403", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "permission_denied" {
			t.Errorf("missing header code = %q, want permission_denied", body.Code)
		}
		// Wrong token: 403 permission_denied (csrf_wrong_session fixture).
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}, cookie)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("wrong token status = %d, want 403", recorder.Code)
		}
		// Cross-origin mutation with a valid token: 403 permission_denied.
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: token.Token, "Origin": "https://evil.example"}, cookie)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("cross-origin mutation status = %d, want 403", recorder.Code)
		}
		// Expired token: 401 token_expired (csrf_expired fixture).
		clock.Set(clock.Now().Add(fastSessionConfig().CSRFTokenTTL + time.Second))
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: token.Token}, cookie)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("expired token status = %d, want 401", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "token_expired" {
			t.Errorf("expired token code = %q, want token_expired", body.Code)
		}
	})
}

func TestCORSSameOriginOnly(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "cors@example.test", "correct-horse-42")
		routes := handler.Routes()
		body := `{"email":"cors@example.test","password":"correct-horse-42"}`

		// No Origin header (non-browser or same-origin): allowed.
		recorder := doJSON(t, routes, "POST", "/v1/auth/login", body, nil)
		if recorder.Code != http.StatusOK {
			t.Errorf("no-Origin login status = %d, want 200", recorder.Code)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
			t.Errorf("Access-Control-Allow-Origin = %q, want none (restrictive CORS)", header)
		}

		// Same-origin Origin: allowed, still no CORS headers.
		recorder = doJSON(t, routes, "POST", "/v1/auth/login", body,
			map[string]string{"Origin": "https://" + testHost})
		if recorder.Code != http.StatusOK {
			t.Errorf("same-origin login status = %d, want 200", recorder.Code)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
			t.Errorf("same-origin Access-Control-Allow-Origin = %q, want none", header)
		}

		// Cross-origin Origin: rejected with 403 and no CORS headers.
		recorder = doJSON(t, routes, "POST", "/v1/auth/login", body,
			map[string]string{"Origin": "https://evil.example"})
		if recorder.Code != http.StatusForbidden {
			t.Errorf("cross-origin login status = %d, want 403", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "permission_denied" {
			t.Errorf("cross-origin code = %q, want permission_denied", body.Code)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
			t.Errorf("cross-origin Access-Control-Allow-Origin = %q, want none", header)
		}

		// Cross-origin OPTIONS preflight: rejected, no CORS headers.
		recorder = doJSON(t, routes, "OPTIONS", "/v1/auth/login", "",
			map[string]string{
				"Origin":                         "https://evil.example",
				"Access-Control-Request-Method":  "POST",
				"Access-Control-Request-Headers": "content-type",
			})
		if recorder.Code != http.StatusForbidden {
			t.Errorf("cross-origin preflight status = %d, want 403", recorder.Code)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Origin"); header != "" {
			t.Errorf("preflight Access-Control-Allow-Origin = %q, want none", header)
		}
		if header := recorder.Header().Get("Access-Control-Allow-Methods"); header != "" {
			t.Errorf("preflight Access-Control-Allow-Methods = %q, want none", header)
		}
	})
}

func TestPublicRouteAbsence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, _ := newTestHandler(t, db, backend, ModeHTTPS, clock)
		routes := handler.Routes()
		// P1-003 exposes no public logout (P2-001), no registration
		// (P1-005), and no CLI identity endpoints (P2-001/P2-011).
		for _, path := range []struct {
			method string
			path   string
		}{
			{"POST", "/v1/auth/logout"},
			{"POST", "/v1/auth/register"},
			{"POST", "/v1/auth/signup"},
			{"POST", "/v1/auth/cli/login"},
			{"POST", "/v1/auth/cli/token"},
			{"POST", "/v1/auth/cli/token:refresh"},
			{"POST", "/v1/auth/cli/token:revoke"},
			{"POST", "/v1/auth/cli/device"},
			{"GET", "/v1/auth/cli/status"},
			{"GET", "/v1/auth/jwks"},
			{"POST", "/v1/auth/oidc/token"},
			{"POST", "/v1/auth/oidc/token:revoke"},
			{"GET", "/v1/auth/oidc/start"},
		} {
			recorder := doJSON(t, routes, path.method, path.path, `{}`, nil)
			if recorder.Code != http.StatusNotFound {
				t.Errorf("%s %s status = %d, want 404 (route must be absent)", path.method, path.path, recorder.Code)
			}
			if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
				t.Errorf("%s %s set cookies; absent routes must not issue sessions", path.method, path.path)
			}
		}
	})
}

func TestErrorEnvelopeShape(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, _ := newTestHandler(t, db, backend, ModeHTTPS, clock)
		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login", `{"email":`, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", recorder.Code)
		}
		if contentType := recorder.Header().Get("Content-Type"); contentType != "application/vnd.i18n.error+json; schema=1" {
			t.Errorf("error Content-Type = %q", contentType)
		}
		body := decodeError(t, recorder)
		if body.Status != http.StatusBadRequest {
			t.Errorf("envelope status = %d, want 400", body.Status)
		}
		if len(body.RequestID) != 26 {
			t.Errorf("requestId = %q, want a 26-character ULID", body.RequestID)
		}
		if body.Retryable {
			t.Error("invalid_json must not be retryable")
		}
	})
}

// TestAPIResponseFormatsMatchContractSchemas proves the wire formats match
// the published contract schemas: common-v1 timestamp (exactly millisecond
// precision), csrf-token-v1 token (43 unpadded base64url characters), and the
// canonical ULID requestId pattern.
func TestAPIResponseFormatsMatchContractSchemas(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "format@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "format@example.test", "correct-horse-42")

		timestampPattern := regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)
		tokenPattern := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
		ulidPattern := regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

		// Login response sessionExpiresAt.
		loginRecorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"format@example.test","password":"correct-horse-42"}`, nil)
		var login loginResponse
		if err := json.Unmarshal(loginRecorder.Body.Bytes(), &login); err != nil {
			t.Fatalf("decode login response: %v", err)
		}
		if !timestampPattern.MatchString(login.SessionExpiresAt) {
			t.Errorf("sessionExpiresAt = %q, want millisecond-precision RFC 3339 UTC", login.SessionExpiresAt)
		}
		if !ulidPattern.MatchString(login.UserID) {
			t.Errorf("userId = %q, want a canonical ULID", login.UserID)
		}

		// CSRF token response.
		csrfRecorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		var token csrfTokenResponse
		if err := json.Unmarshal(csrfRecorder.Body.Bytes(), &token); err != nil {
			t.Fatalf("decode csrf response: %v", err)
		}
		if !tokenPattern.MatchString(token.Token) {
			t.Errorf("csrf token = %q, want 43 unpadded base64url characters", token.Token)
		}
		if !timestampPattern.MatchString(token.ExpiresAt) {
			t.Errorf("csrf expiresAt = %q, want millisecond-precision RFC 3339 UTC", token.ExpiresAt)
		}

		// Error envelope requestId.
		errorRecorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login", `{"email":`, nil)
		if body := decodeError(t, errorRecorder); !ulidPattern.MatchString(body.RequestID) {
			t.Errorf("requestId = %q, want a canonical ULID", body.RequestID)
		}
	})
}

// TestLoginRejectsIdempotencyKey proves F2: localLogin is API-008 exempt,
// so a supplied Idempotency-Key is rejected as not applicable (400) rather
// than silently ignored.
func TestLoginRejectsIdempotencyKey(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`,
			map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("Idempotency-Key login status = %d, want 400; body=%s", recorder.Code, recorder.Body.String())
		}
		if body := decodeError(t, recorder); body.Code != "validation_failed" {
			t.Errorf("code = %q, want validation_failed", body.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Error("rejected login set a session cookie")
		}
		// Without the header the same request succeeds.
		recorder = doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
		if recorder.Code != http.StatusOK {
			t.Errorf("login without Idempotency-Key status = %d, want 200", recorder.Code)
		}
	})
}

// TestLoginSaturatedReturns503 proves D1/ADR-0026 at the HTTP boundary: when
// every Argon2id derivation slot is held, login fails fast with 503
// overloaded (retryable, Retry-After: 1 per ADR-0012) instead of allocating
// another 64 MiB block or misreporting a credential failure.
func TestLoginSaturatedReturns503(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		derivationLimit, err := NewDerivationLimiter(1)
		if err != nil {
			t.Fatalf("NewDerivationLimiter: %v", err)
		}
		hasher, err := NewHasher(fastHashParams(), testPepper(), WithDerivationLimiter(derivationLimit))
		if err != nil {
			t.Fatalf("NewHasher: %v", err)
		}
		service, err := NewService(db, backend, hasher, fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		rateLimiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute:      6000,
			PerIPBurst:          1000,
			PerAccountPerMinute: 6000,
			PerAccountBurst:     1000,
		}, clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		handler, err := NewHandler(service, policy, rateLimiter, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		// Hold the only derivation slot.
		if !derivationLimit.TryAcquire() {
			t.Fatal("could not hold the only derivation slot")
		}
		defer derivationLimit.Release()

		for _, body := range []string{
			`{"email":"login@example.test","password":"correct-horse-42"}`,
			`{"email":"missing@example.test","password":"correct-horse-42"}`,
		} {
			recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login", body, nil)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Errorf("saturated login status = %d, want 503; body=%s", recorder.Code, recorder.Body.String())
				continue
			}
			envelope := decodeError(t, recorder)
			if envelope.Code != "overloaded" || !envelope.Retryable {
				t.Errorf("saturated error = %+v, want overloaded retryable", envelope)
			}
			if retryAfter := recorder.Header().Get("Retry-After"); retryAfter != "1" {
				t.Errorf("Retry-After = %q, want 1 (ADR-0012)", retryAfter)
			}
		}
	})
}

// TestInfraErrorsReturn503DatabaseUnavailable proves D2/ADR-0026: when the
// database fails, every session-touching endpoint answers 503
// database_unavailable (retryable, with Retry-After) — the registry's
// purpose-built code — instead of collapsing the infrastructure failure
// into a 401 that would force a re-login or a non-retryable 500.
func TestInfraErrorsReturn503DatabaseUnavailable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "login@example.test", "correct-horse-42")

		// Close the underlying pool: every store call now fails with
		// "sql: database is closed" — infrastructural, not architectural.
		sqlDB, ok := db.(*sql.DB)
		if !ok {
			t.Skipf("db is %T, want *sql.DB", db)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}

		assertDatabaseUnavailable := func(name string, recorder *httptest.ResponseRecorder) {
			t.Helper()
			if recorder.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: status = %d, want 503; body=%s", name, recorder.Code, recorder.Body.String())
				return
			}
			body := decodeError(t, recorder)
			if body.Code != "database_unavailable" {
				t.Errorf("%s: code = %q, want database_unavailable", name, body.Code)
			}
			if !body.Retryable {
				t.Errorf("%s: retryable = false, want true (registry)", name)
			}
			if retryAfter := recorder.Header().Get("Retry-After"); retryAfter == "" {
				t.Errorf("%s: no Retry-After header (registry requires one)", name)
			}
		}

		// CSRF issuance: 503, not 401.
		recorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		assertDatabaseUnavailable("csrf", recorder)

		// RequireCSRF-wrapped mutation: 503, not 401/403.
		mutation := handler.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, cookie)
		assertDatabaseUnavailable("mutation", recorder)

		// Login: 503, not 401.
		recorder = doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`, nil)
		assertDatabaseUnavailable("login", recorder)
	})
}

// TestErrorEnvelopeMatchesRegistry asserts the emitted envelope fields
// against docs/contract/error-codes-v1.json for the codes this package
// emits: status, retryable, and Retry-After presence must match the registry
// exactly (ADR-0026 D1/D2).
func TestErrorEnvelopeMatchesRegistry(t *testing.T) {
	t.Parallel()
	registry := loadErrorRegistry(t)
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")

		check := func(name string, recorder *httptest.ResponseRecorder, wantCode string) {
			t.Helper()
			entry, ok := registry[wantCode]
			if !ok {
				t.Fatalf("%s: code %q not in error-codes-v1.json", name, wantCode)
			}
			if recorder.Code != entry.status {
				t.Errorf("%s: status = %d, want registry %d for %s", name, recorder.Code, entry.status, wantCode)
			}
			body := decodeError(t, recorder)
			if body.Code != wantCode {
				t.Errorf("%s: code = %q, want %q", name, body.Code, wantCode)
			}
			if body.Retryable != entry.retryable {
				t.Errorf("%s: retryable = %t, want registry %t for %s", name, body.Retryable, entry.retryable, wantCode)
			}
			retryAfter := recorder.Header().Get("Retry-After")
			if entry.retryAfterRequired && retryAfter == "" {
				t.Errorf("%s: registry requires Retry-After for %s but none was emitted", name, wantCode)
			}
			if !entry.retryAfterRequired && retryAfter != "" {
				t.Errorf("%s: Retry-After = %q but registry does not require it for %s", name, retryAfter, wantCode)
			}
		}

		// 400 validation_failed (Idempotency-Key rejection).
		recorder := doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"correct-horse-42"}`,
			map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		check("idempotency-key", recorder, "validation_failed")

		// 401 authentication_failed (wrong password).
		recorder = doJSON(t, handler.Routes(), "POST", "/v1/auth/login",
			`{"email":"login@example.test","password":"wrong-password-1"}`, nil)
		check("wrong-password", recorder, "authentication_failed")

		// 403 insecure_transport (non-loopback mode).
		nonLoopback, nonLoopbackService := newTestHandler(t, db, backend, ModeNonLoopbackHTTP, clock)
		createTestUser(t, nonLoopbackService, "nl@example.test", "correct-horse-42")
		recorder = doJSON(t, nonLoopback.Routes(), "POST", "/v1/auth/login",
			`{"email":"nl@example.test","password":"correct-horse-42"}`, nil)
		check("non-loopback", recorder, "insecure_transport")
	})
}

// registryEntry is one row of docs/contract/error-codes-v1.json.
type registryEntry struct {
	status             int
	retryable          bool
	retryAfterRequired bool
}

// loadErrorRegistry reads the published error-code registry.
func loadErrorRegistry(t *testing.T) map[string]registryEntry {
	t.Helper()
	raw, err := os.ReadFile("../../docs/contract/error-codes-v1.json")
	if err != nil {
		t.Fatalf("read error-codes-v1.json: %v", err)
	}
	var doc struct {
		Errors []struct {
			Code               string `json:"code"`
			Status             int    `json:"status"`
			Retryable          bool   `json:"retryable"`
			RetryAfterRequired bool   `json:"retryAfterRequired"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse error-codes-v1.json: %v", err)
	}
	registry := make(map[string]registryEntry, len(doc.Errors))
	for _, e := range doc.Errors {
		registry[e.Code] = registryEntry{status: e.Status, retryable: e.Retryable, retryAfterRequired: e.RetryAfterRequired}
	}
	return registry
}

// TestSentinelErrorsStillReturn401 proves the other half of F3: genuine
// session failures (here: a revoked session) still map to 401 — the 500
// mapping must not swallow real authentication failures.
func TestSentinelErrorsStillReturn401(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		handler, service := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, service, "login@example.test", "correct-horse-42")
		cookie := loginAndCookie(t, handler, "login@example.test", "correct-horse-42")
		if err := service.RevokeSession(ctx, cookie.Value, ReasonSelfLogout); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}

		recorder := doJSON(t, handler.Routes(), "GET", "/v1/auth/csrf", "", nil, cookie)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("csrf with revoked session status = %d, want 401", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "authentication_failed" {
			t.Errorf("csrf code = %q, want authentication_failed", body.Code)
		}

		mutation := handler.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		recorder = doJSON(t, mutation, "POST", "/v1/fixture", `{}`,
			map[string]string{CSRFHeader: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, cookie)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("mutation with revoked session status = %d, want 401", recorder.Code)
		}
	})
}

// TestOriginSchemeMismatch proves the origin check compares schemes, not
// just hosts: in loopback mode an https Origin naming the same host is a
// different origin, and in HTTPS mode an http Origin is a downgrade — both
// are rejected.
func TestOriginSchemeMismatch(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()

		loopbackHandler, loopbackService := newTestHandler(t, db, backend, ModeLoopbackHTTP, clock)
		createTestUser(t, loopbackService, "loopback@example.test", "correct-horse-42")
		loopbackBody := `{"email":"loopback@example.test","password":"correct-horse-42"}`
		// http origin on the loopback HTTP listener: same origin, allowed.
		recorder := doJSON(t, loopbackHandler.Routes(), "POST", "/v1/auth/login", loopbackBody,
			map[string]string{"Origin": "http://" + testHost})
		if recorder.Code != http.StatusOK {
			t.Errorf("loopback http-origin login status = %d, want 200", recorder.Code)
		}
		// https origin on the loopback HTTP listener: scheme mismatch, 403.
		recorder = doJSON(t, loopbackHandler.Routes(), "POST", "/v1/auth/login", loopbackBody,
			map[string]string{"Origin": "https://" + testHost})
		if recorder.Code != http.StatusForbidden {
			t.Errorf("loopback https-origin login status = %d, want 403 (scheme mismatch)", recorder.Code)
		}

		httpsHandler, httpsService := newTestHandler(t, db, backend, ModeHTTPS, clock)
		createTestUser(t, httpsService, "https@example.test", "correct-horse-42")
		httpsBody := `{"email":"https@example.test","password":"correct-horse-42"}`
		// http origin on the HTTPS listener: downgrade, 403.
		recorder = doJSON(t, httpsHandler.Routes(), "POST", "/v1/auth/login", httpsBody,
			map[string]string{"Origin": "http://" + testHost})
		if recorder.Code != http.StatusForbidden {
			t.Errorf("https http-origin login status = %d, want 403 (downgrade)", recorder.Code)
		}
	})
}

// TestIdempotencyKeyRequestsStillRateLimited proves F11: the
// Idempotency-Key rejection runs AFTER the per-IP bucket charge, so
// header-bearing requests cannot bypass login rate limiting.
func TestIdempotencyKeyRequestsStillRateLimited(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		// Per-IP burst 2; per-account generous.
		limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute:      60,
			PerIPBurst:          2,
			PerAccountPerMinute: 6000,
			PerAccountBurst:     1000,
		}, clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		handler, err := NewHandler(service, policy, limiter, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		routes := handler.Routes()
		headers := map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"}
		body := `{"email":"login@example.test","password":"correct-horse-42"}`
		// The first two header-bearing requests are rejected with 400 but
		// still consume the per-IP bucket.
		for i := 0; i < 2; i++ {
			recorder := doJSON(t, routes, "POST", "/v1/auth/login", body, headers)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("attempt %d status = %d, want 400", i+1, recorder.Code)
			}
		}
		// The third is throttled at the per-IP bucket before the header
		// check: 429, not 400.
		recorder := doJSON(t, routes, "POST", "/v1/auth/login", body, headers)
		if recorder.Code != http.StatusTooManyRequests {
			t.Errorf("third header-bearing request status = %d, want 429 (rate limit applies before the header check)", recorder.Code)
		}
		if body := decodeError(t, recorder); body.Code != "rate_limited" {
			t.Errorf("code = %q, want rate_limited", body.Code)
		}
	})
}
