package identity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// oidcFixture bundles the full OIDC stack for one test: the real migrated
// database, the fake provider, the service with an OIDC client, the HTTP
// handler, the manual clock, and the audit recorder.
type oidcFixture struct {
	handler  *Handler
	service  *Service
	provider *fakeOIDCProvider
	clock    *testutil.ManualClock
	events   *[]AuditEvent
	db       DB
	backend  contract.Backend
	// binding is the most recent flow-binding cookie, playing the role of
	// the browser's cookie jar: startFlow captures it and callback presents
	// it back, exactly like a real browser navigating the flow.
	binding *http.Cookie
}

// testOIDCPKCEKey is the fixed PKCE derivation key for tests.
var testOIDCPKCEKey = []byte("0123456789abcdef0123456789abcdef")

// newOIDCFixture builds the stack over one backend leg. The provider issuer
// is the fake server URL; the redirect URI matches the fake provider's
// registered value.
func newOIDCFixture(t *testing.T, backend contract.Backend, mode TransportMode) *oidcFixture {
	t.Helper()
	return newOIDCFixtureWithClient(t, backend, mode, nil)
}

// newOIDCFixtureWithClient is newOIDCFixture with an injected OIDC client
// (network-failure tests); a nil client builds the default one against the
// fake provider.
func newOIDCFixtureWithClient(t *testing.T, backend contract.Backend, mode TransportMode, client *OIDCClient) *oidcFixture {
	t.Helper()
	handle := openTestDB(t, backend)
	provider := newFakeOIDCProvider(t)
	clock := newManualClock()
	// Bind the provider clock to the manual clock so token lifetimes and the
	// service clock agree deterministically.
	provider.now = clock.Now
	if client == nil {
		var err error
		client, err = NewOIDCClient(context.Background(), OIDCConfig{
			Issuer:       provider.issuer,
			ClientID:     provider.clientID,
			ClientSecret: provider.clientSecret,
			RedirectURI:  provider.redirectURI,
		}, WithOIDCPKCEKey(testOIDCPKCEKey), WithOIDCHTTPClient(provider.server.Client()))
		if err != nil {
			t.Fatalf("NewOIDCClient: %v", err)
		}
	}
	events := &[]AuditEvent{}
	recorder := AuditRecorderFunc(func(_ context.Context, event AuditEvent) {
		*events = append(*events, event)
	})
	service, err := NewService(handle, handle.Backend, newTestHasher(t), fastSessionConfig(),
		WithServiceClock(clock.Now), WithAuditRecorder(recorder), WithOIDCClient(client))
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
	return &oidcFixture{
		handler:  handler,
		service:  service,
		provider: provider,
		clock:    clock,
		events:   events,
		db:       handle.DB,
		backend:  handle.Backend,
	}
}

// startFlow performs POST /v1/auth/oidc/start, captures the flow-binding
// cookie into the fixture's browser jar, and returns the parsed authorization
// URL query plus the raw Location.
func (f *oidcFixture) startFlow(t *testing.T, body string) (url.Values, string) {
	t.Helper()
	recorder := doJSON(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", body, nil)
	if recorder.Code != http.StatusFound {
		t.Fatalf("oidc start status = %d, want 302; body=%s", recorder.Code, recorder.Body.String())
	}
	location := recorder.Header().Get("Location")
	if location == "" {
		t.Fatal("oidc start returned no Location header")
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == f.handler.policy.OIDCBindingCookieName() {
			f.binding = cookie
		}
	}
	if f.binding == nil {
		t.Fatal("oidc start set no flow-binding cookie")
	}
	return parseAuthorizationURL(t, location), location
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
	request := httptest.NewRequest(http.MethodGet, "https://"+testHost+"/v1/auth/oidc/callback?"+query.Encode(), nil)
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
		if cookie.Name == f.handler.policy.CookieName() {
			out = append(out, cookie)
		}
	}
	return out
}

// linkUser creates a user and links the provider identity (issuer, subject)
// to it through the service primitive.
func (f *oidcFixture) linkUser(t *testing.T, email, subject string) User {
	t.Helper()
	user := createTestUser(t, f.service, email, "correct-horse-42")
	if err := f.service.LinkOIDCIdentity(context.Background(), f.provider.issuer, subject, user.ID); err != nil {
		t.Fatalf("LinkOIDCIdentity: %v", err)
	}
	return user
}

// auditReasons returns the recorded failure reasons in order.
func (f *oidcFixture) auditReasons() []string {
	var reasons []string
	for _, event := range *f.events {
		if event.Action == ActionOIDCLoginFailed {
			reasons = append(reasons, event.Metadata["reason"])
		}
	}
	return reasons
}

// countAuditActions counts recorded events per action.
func (f *oidcFixture) countAuditActions() map[AuditAction]int {
	counts := map[AuditAction]int{}
	for _, event := range *f.events {
		counts[event.Action]++
	}
	return counts
}

// TestOIDCAuthorizationURLGeneration proves the start leg: a 302 to the
// provider authorization endpoint carrying response_type=code, the exact
// client ID and redirect URI, scope=openid, fresh 256-bit state and nonce,
// and an S256 PKCE challenge — with only hashes persisted at rest.
func TestOIDCAuthorizationURLGeneration(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		query, location := f.startFlow(t, "")

		if !strings.HasPrefix(location, f.provider.issuer+"/authorize?") {
			t.Errorf("Location = %q, want provider authorization endpoint", location)
		}
		if got := requireStringQuery(t, query, "response_type"); got != "code" {
			t.Errorf("response_type = %q, want code", got)
		}
		if got := requireStringQuery(t, query, "client_id"); got != f.provider.clientID {
			t.Errorf("client_id = %q, want %q", got, f.provider.clientID)
		}
		if got := requireStringQuery(t, query, "redirect_uri"); got != f.provider.redirectURI {
			t.Errorf("redirect_uri = %q, want %q", got, f.provider.redirectURI)
		}
		if got := requireStringQuery(t, query, "scope"); got != "openid" {
			t.Errorf("scope = %q, want openid", got)
		}
		state := requireStringQuery(t, query, "state")
		nonce := requireStringQuery(t, query, "nonce")
		challenge := requireStringQuery(t, query, "code_challenge")
		if got := requireStringQuery(t, query, "code_challenge_method"); got != "S256" {
			t.Errorf("code_challenge_method = %q, want S256", got)
		}
		// State and nonce are 256 bits as 43 unpadded base64url characters;
		// the S256 challenge is a SHA-256 digest in the same encoding.
		for name, value := range map[string]string{"state": state, "nonce": nonce, "code_challenge": challenge} {
			if len(value) != 43 {
				t.Errorf("%s length = %d, want 43 unpadded base64url characters", name, len(value))
			}
			if _, err := base64.RawURLEncoding.DecodeString(value); err != nil {
				t.Errorf("%s is not unpadded base64url: %v", name, err)
			}
		}
		// The challenge binds to the derived verifier: S256(verifier).
		verifier := f.service.oidc.VerifierForState(state)
		if len(verifier) != 86 {
			t.Errorf("verifier length = %d, want 86 (64 bytes unpadded base64url)", len(verifier))
		}
		sum := sha256Sum(verifier)
		if base64.RawURLEncoding.EncodeToString(sum) != challenge {
			t.Error("code_challenge is not BASE64URL(SHA256(verifier))")
		}
		// The client secret never appears in the authorization URL.
		if strings.Contains(location, f.provider.clientSecret) {
			t.Error("authorization URL leaks the client secret")
		}

		// Only hashes persist: the flow row carries sha256: hashes, never the
		// raw state or nonce.
		var stateHash, nonceHash string
		if err := f.db.QueryRowContext(context.Background(),
			"SELECT state_hash, nonce_hash FROM oidc_flow_states").Scan(&stateHash, &nonceHash); err != nil {
			t.Fatalf("read flow state: %v", err)
		}
		if stateHash != hashToken(state) || nonceHash != hashToken(nonce) {
			t.Error("flow state row does not carry the state/nonce hashes")
		}
		if strings.Contains(stateHash, state) || strings.Contains(nonceHash, nonce) {
			t.Error("flow state row leaks raw state or nonce material")
		}

		// A second start produces independent state and nonce values.
		query2, _ := f.startFlow(t, "")
		if query2.Get("state") == state || query2.Get("nonce") == nonce {
			t.Error("two starts produced identical state or nonce")
		}
	})
}

// sha256Sum returns the SHA-256 digest of value.
func sha256Sum(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

// TestOIDCStartLoginHintAndReturnTo proves the optional start body: loginHint
// passes through as login_hint and a validated returnTo is stored and used as
// the post-callback redirect target.
func TestOIDCStartLoginHintAndReturnTo(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		user := f.linkUser(t, "hint@example.test", "subject-hint")

		query, _ := f.startFlow(t, `{"loginHint":"hint@example.test","returnTo":"/applications"}`)
		if got := query.Get("login_hint"); got != "hint@example.test" {
			t.Errorf("login_hint = %q, want hint@example.test", got)
		}
		state := query.Get("state")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-hint")
		recorder := f.callback(t, url.Values{"state": {state}, "code": {code}})
		if recorder.Code != http.StatusFound {
			t.Fatalf("callback status = %d, want 302; body=%s", recorder.Code, recorder.Body.String())
		}
		if location := recorder.Header().Get("Location"); location != "/applications" {
			t.Errorf("callback Location = %q, want /applications", location)
		}
		_ = user
	})
}

// TestOIDCStartValidation proves the start leg rejects unsafe and malformed
// input: open-redirect return targets, unknown JSON fields, Idempotency-Key,
// wrong content type, and the disabled transport mode.
func TestOIDCStartValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		routes := f.handler.Routes()

		for _, returnTo := range []string{
			"//evil.example", "https://evil.example/x", "/\\evil.example", "javascript:alert(1)", "relative/path",
		} {
			body, _ := json.Marshal(map[string]string{"returnTo": returnTo})
			recorder := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", string(body), nil)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("returnTo %q: status = %d, want 400", returnTo, recorder.Code)
			}
			if _, code := decodeErrorCode(t, recorder); code != "validation_failed" {
				t.Errorf("returnTo %q: code = %q, want validation_failed", returnTo, code)
			}
		}

		recorder := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", `{"unknown":true}`, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("unknown field status = %d, want 400", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "unknown_field" {
			t.Errorf("unknown field code = %q, want unknown_field", code)
		}

		recorder = doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", "",
			map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("Idempotency-Key status = %d, want 400", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "validation_failed" {
			t.Errorf("Idempotency-Key code = %q, want validation_failed", code)
		}

		request := httptest.NewRequest(http.MethodPost, "https://"+testHost+"/v1/auth/oidc/start", strings.NewReader("{}"))
		request.Header.Set("Content-Type", "text/plain")
		recorder = httptest.NewRecorder()
		routes.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnsupportedMediaType {
			t.Errorf("content-type status = %d, want 415", recorder.Code)
		}
	})
}

// decodeErrorCode decodes the structured error envelope and returns its
// status and code.
func decodeErrorCode(t *testing.T, recorder *httptest.ResponseRecorder) (int, string) {
	t.Helper()
	body := decodeError(t, recorder)
	return body.Status, body.Code
}

// TestOIDCStartRateLimited proves the dedicated per-IP OIDC start bucket
// (defaults-v1.json rateLimits.oidcStartPerIp) throttles flow initiation
// with 429 rate_limited and Retry-After.
func TestOIDCStartRateLimited(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		handle := openTestDB(t, backend)
		provider := newFakeOIDCProvider(t)
		clock := newManualClock()
		client, err := NewOIDCClient(context.Background(), OIDCConfig{
			Issuer:       provider.issuer,
			ClientID:     provider.clientID,
			ClientSecret: provider.clientSecret,
			RedirectURI:  provider.redirectURI,
		}, WithOIDCPKCEKey(testOIDCPKCEKey), WithOIDCHTTPClient(provider.server.Client()))
		if err != nil {
			t.Fatalf("NewOIDCClient: %v", err)
		}
		service, err := NewService(handle, handle.Backend, newTestHasher(t), fastSessionConfig(),
			WithServiceClock(clock.Now), WithOIDCClient(client))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute:      60,
			PerIPBurst:          1,
			PerAccountPerMinute: 6000,
			PerAccountBurst:     1000,
		}, clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		startLimiter, err := NewIPRateLimiter(60, 1, clock.Now)
		if err != nil {
			t.Fatalf("NewIPRateLimiter: %v", err)
		}
		handler, err := NewHandler(service, policy, limiter, WithHandlerClock(clock.Now), WithOIDCStartRateLimiter(startLimiter))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		routes := handler.Routes()
		first := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if first.Code != http.StatusFound {
			t.Fatalf("first start status = %d, want 302", first.Code)
		}
		second := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if second.Code != http.StatusTooManyRequests {
			t.Fatalf("throttled start status = %d, want 429", second.Code)
		}
		if _, code := decodeErrorCode(t, second); code != "rate_limited" {
			t.Errorf("throttled code = %q, want rate_limited", code)
		}
		if second.Header().Get("Retry-After") == "" {
			t.Error("429 response carries no Retry-After header")
		}
	})
}

// TestOIDCNonLoopbackTransportDisabled proves the SEC-003 mode table:
// non-loopback plain HTTP disables the OIDC routes with 403
// insecure_transport and never starts a flow.
func TestOIDCNonLoopbackTransportDisabled(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeNonLoopbackHTTP)
		routes := f.handler.Routes()
		recorder := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("start status = %d, want 403", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "insecure_transport" {
			t.Errorf("start code = %q, want insecure_transport", code)
		}
		recorder = f.callback(t, url.Values{"state": {"x"}, "code": {"y"}})
		if recorder.Code != http.StatusForbidden {
			t.Errorf("callback status = %d, want 403", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "insecure_transport" {
			t.Errorf("callback code = %q, want insecure_transport", code)
		}
		var count int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
			t.Fatalf("count flow states: %v", err)
		}
		if count != 0 {
			t.Errorf("disabled transport created %d flow states, want 0", count)
		}
	})
}
