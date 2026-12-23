package identity

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// limitFixtureBuckets replaces the fixture handler's rate limiters with
// test-configured buckets (white-box, same package): the login bucket the
// callback charges and the dedicated start bucket.
func limitFixtureBuckets(t *testing.T, f *oidcFixture, loginPerIPBurst, startPerIPBurst int) {
	t.Helper()
	limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
		PerIPPerMinute:      60,
		PerIPBurst:          loginPerIPBurst,
		PerAccountPerMinute: 6000,
		PerAccountBurst:     1000,
	}, f.clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	f.handler.limiter = limiter
	startLimiter, err := NewIPRateLimiter(60, startPerIPBurst, f.clock.Now)
	if err != nil {
		t.Fatalf("NewIPRateLimiter: %v", err)
	}
	f.handler.oidcStartLimiter = startLimiter
}

// countFlowRows returns the number of rows in oidc_flow_states.
func countFlowRows(t *testing.T, f *oidcFixture) int {
	t.Helper()
	var count int
	if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
		t.Fatalf("count flow states: %v", err)
	}
	return count
}

// TestOIDCBindingCookieAttributes proves the flow-binding cookie contract
// (P1-004 review F1, ADR-0027): __Host- prefix and Secure in HTTPS mode, the
// plain dev name without Secure in loopback mode, HttpOnly, SameSite=Lax,
// Path=/, no Domain, and a Max-Age matching the 10-minute flow lifetime. The
// start response must also carry Cache-Control: no-store.
func TestOIDCBindingCookieAttributes(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		recorder := doJSON(t, f.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if recorder.Code != http.StatusFound {
			t.Fatalf("start status = %d, want 302", recorder.Code)
		}
		if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("start Cache-Control = %q, want no-store", got)
		}
		var binding *http.Cookie
		for _, cookie := range recorder.Result().Cookies() {
			if cookie.Name == OIDCBindingCookieNameHTTPS {
				binding = cookie
			}
		}
		if binding == nil {
			t.Fatal("start set no __Host-i18n_oidc_flow cookie")
		}
		if !strings.HasPrefix(binding.Name, "__Host-") {
			t.Errorf("binding cookie name = %q, want __Host- prefix", binding.Name)
		}
		if !binding.Secure || !binding.HttpOnly || binding.SameSite != http.SameSiteLaxMode {
			t.Errorf("binding cookie = %+v, want Secure HttpOnly SameSite=Lax", binding)
		}
		if binding.Path != "/" || binding.Domain != "" {
			t.Errorf("binding cookie Path/Domain = %q/%q, want / and empty", binding.Path, binding.Domain)
		}
		if want := int(OIDCStateTTL / time.Second); binding.MaxAge != want {
			t.Errorf("binding cookie MaxAge = %d, want %d (flow lifetime)", binding.MaxAge, want)
		}
		if binding.Value == "" {
			t.Error("binding cookie carries an empty value")
		}

		// Loopback development mode: plain cookie name, no Secure attribute.
		dev := newOIDCFixture(t, backend, ModeLoopbackHTTP)
		devRecorder := doJSON(t, dev.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if devRecorder.Code != http.StatusFound {
			t.Fatalf("loopback start status = %d, want 302", devRecorder.Code)
		}
		var devBinding *http.Cookie
		for _, cookie := range devRecorder.Result().Cookies() {
			if cookie.Name == OIDCBindingCookieNameLoopback {
				devBinding = cookie
			}
		}
		if devBinding == nil {
			t.Fatal("loopback start set no i18n_oidc_flow_dev cookie")
		}
		if devBinding.Secure {
			t.Error("loopback binding cookie must not carry Secure")
		}
		if !devBinding.HttpOnly || devBinding.SameSite != http.SameSiteLaxMode {
			t.Errorf("loopback binding cookie = %+v, want HttpOnly SameSite=Lax", devBinding)
		}
	})
}

// TestOIDCLoginCSRFBinding proves the login-CSRF defense (P1-004 review F1,
// ADR-0027): a callback URL captured by an attacker and replayed in a victim
// browser — which lacks the flow-binding cookie — issues no session, never
// reaches the provider token endpoint, and records binding_mismatch. A wrong
// cookie value fails identically.
func TestOIDCLoginCSRFBinding(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "csrf@example.test", "subject-csrf")

		newFlow := func(t *testing.T) (state, code string) {
			query, _ := f.startFlow(t, "")
			state = query.Get("state")
			code = f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-csrf")
			return state, code
		}
		assertRejected := func(t *testing.T, recorder *httptest.ResponseRecorder, before int) {
			t.Helper()
			if recorder.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
			}
			if _, code := decodeErrorCode(t, recorder); code != "authentication_failed" {
				t.Errorf("code = %q, want authentication_failed (indistinguishable)", code)
			}
			if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
				t.Error("replayed callback issued a session cookie")
			}
			if got := f.provider.tokenRequestCount(); got != before {
				t.Errorf("token endpoint hits = %d, want %d (binding check must run before exchange)", got, before)
			}
			if reasons := f.auditReasons(); reasons[len(reasons)-1] != "binding_mismatch" {
				t.Errorf("last audit reason = %q, want binding_mismatch", reasons[len(reasons)-1])
			}
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("callback Cache-Control = %q, want no-store", got)
			}
		}

		// Victim browser: the captured callback URL arrives with no cookie.
		state, code := newFlow(t)
		before := f.provider.tokenRequestCount()
		recorder := f.callbackWithBinding(t, url.Values{"state": {state}, "code": {code}}, nil)
		assertRejected(t, recorder, before)
		if count := countFlowRows(t, f); count != 0 {
			t.Errorf("flow rows remaining = %d, want 0 (state burned on presentation)", count)
		}

		// Victim browser presenting an attacker-chosen cookie value.
		state, code = newFlow(t)
		before = f.provider.tokenRequestCount()
		recorder = f.callbackWithBinding(t, url.Values{"state": {state}, "code": {code}},
			&http.Cookie{Name: f.binding.Name, Value: "attacker-controlled-value"})
		assertRejected(t, recorder, before)

		// The full attack: the attacker runs the flow in their own browser,
		// captures the callback URL, and sends it to the victim. The victim
		// receives no session for the attacker's identity.
		attacker := newOIDCFixture(t, backend, ModeHTTPS)
		attacker.linkUser(t, "attacker@example.test", "subject-attacker")
		query, _ := attacker.startFlow(t, "")
		attackerState := query.Get("state")
		attackerCode := attacker.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-attacker")
		capturedURL := "https://" + testHost + "/v1/auth/oidc/callback?" + url.Values{
			"state": {attackerState}, "code": {attackerCode},
		}.Encode()
		// The victim's browser navigates to the captured URL: fresh jar, no
		// binding cookie. The request is built by hand to prove no fixture
		// state leaks into it.
		victimRequest := httptest.NewRequest(http.MethodGet, capturedURL, nil)
		victimRequest.RemoteAddr = "198.51.100.77:4321"
		victimRecorder := httptest.NewRecorder()
		attacker.handler.Routes().ServeHTTP(victimRecorder, victimRequest)
		if victimRecorder.Code != http.StatusUnauthorized {
			t.Errorf("victim status = %d, want 401", victimRecorder.Code)
		}
		for _, cookie := range victimRecorder.Result().Cookies() {
			if cookie.Name == SessionCookieNameHTTPS && cookie.Value != "" && cookie.MaxAge >= 0 {
				t.Error("victim received a session for the attacker's identity (login CSRF)")
			}
		}
		var sessionRows int
		if err := attacker.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM sessions").Scan(&sessionRows); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if sessionRows != 0 {
			t.Errorf("sessions table holds %d rows; the replayed callback must issue none", sessionRows)
		}
	})
}

// TestOIDCCallbackRateLimited proves the callback charges the shared login
// per-IP bucket before any other work (P1-004 review F2): an anonymous
// caller cannot burn a database transaction per request without being
// throttled, and the charge happens before the Idempotency-Key rejection so
// the ordering matches handleLogin (P1-003 F11).
func TestOIDCCallbackRateLimited(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		limitFixtureBuckets(t, f, 1, 100)

		// First callback (missing params) is charged and answered 400.
		first := f.callback(t, url.Values{})
		if first.Code != http.StatusBadRequest {
			t.Fatalf("first callback status = %d, want 400", first.Code)
		}
		// Second callback from the same IP is throttled before any lookup.
		second := f.callback(t, url.Values{})
		if second.Code != http.StatusTooManyRequests {
			t.Fatalf("throttled callback status = %d, want 429", second.Code)
		}
		if _, code := decodeErrorCode(t, second); code != "rate_limited" {
			t.Errorf("throttled code = %q, want rate_limited", code)
		}
		if second.Header().Get("Retry-After") == "" {
			t.Error("429 callback carries no Retry-After header")
		}

		// Charge-before-reject ordering on the callback: with a fresh bucket
		// of burst 1, an Idempotency-Key request is rejected 400 but still
		// consumes the token, so the next request is 429.
		g := newOIDCFixture(t, backend, ModeHTTPS)
		limitFixtureBuckets(t, g, 1, 100)
		keyed := doJSON(t, g.handler.Routes(), http.MethodGet, "/v1/auth/oidc/callback?state=x&code=y", "",
			map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		if keyed.Code != http.StatusBadRequest {
			t.Fatalf("Idempotency-Key callback status = %d, want 400", keyed.Code)
		}
		if _, code := decodeErrorCode(t, keyed); code != "validation_failed" {
			t.Errorf("Idempotency-Key code = %q, want validation_failed", code)
		}
		after := g.callback(t, url.Values{"state": {"x"}, "code": {"y"}})
		if after.Code != http.StatusTooManyRequests {
			t.Errorf("post-rejection callback status = %d, want 429 (the rejection must be charged first)", after.Code)
		}

		// The same ordering holds on the start route's dedicated bucket.
		h := newOIDCFixture(t, backend, ModeHTTPS)
		limitFixtureBuckets(t, h, 100, 1)
		keyedStart := doJSON(t, h.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "",
			map[string]string{"Idempotency-Key": "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
		if keyedStart.Code != http.StatusBadRequest {
			t.Fatalf("Idempotency-Key start status = %d, want 400", keyedStart.Code)
		}
		throttledStart := doJSON(t, h.handler.Routes(), http.MethodPost, "/v1/auth/oidc/start", "", nil)
		if throttledStart.Code != http.StatusTooManyRequests {
			t.Errorf("post-rejection start status = %d, want 429 (the rejection must be charged first)", throttledStart.Code)
		}
	})
}

// TestOIDCCallbackHTMLErrorPage proves browser-facing callback failures render
// a minimal HTML page instead of raw JSON (P1-004 review F4), while API
// clients keep the contract error envelope: Accept negotiation, strict CSP,
// no-store, nosniff, a fixed message, and no echo of request material.
func TestOIDCCallbackHTMLErrorPage(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		routes := f.handler.Routes()

		newRequest := func(accept string) *http.Request {
			request := httptest.NewRequest(http.MethodGet,
				"https://"+testHost+"/v1/auth/oidc/callback?state=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&code=fake-code", nil)
			request.RemoteAddr = "203.0.113.10:12345"
			if accept != "" {
				request.Header.Set("Accept", accept)
			}
			return request
		}

		// Browser navigation: HTML page.
		browser := httptest.NewRecorder()
		routes.ServeHTTP(browser, newRequest("text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"))
		if browser.Code != http.StatusUnauthorized {
			t.Fatalf("browser status = %d, want 401", browser.Code)
		}
		if got := browser.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("Content-Type = %q, want text/html; charset=utf-8", got)
		}
		if got := browser.Header().Get("Content-Security-Policy"); got != "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" {
			t.Errorf("CSP = %q, want the strict fixed policy", got)
		}
		if got := browser.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := browser.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		body := browser.Body.String()
		if !strings.Contains(body, "OIDC sign-in could not be completed") {
			t.Errorf("HTML page lacks the fixed message; body=%s", body)
		}
		if strings.Contains(body, "authentication_failed") || strings.Contains(body, "AAAAAAAA") {
			t.Errorf("HTML page leaks the machine code or request material; body=%s", body)
		}
		if strings.HasPrefix(strings.TrimSpace(body), "{") {
			t.Errorf("browser received the JSON envelope; body=%s", body)
		}

		// API client without Accept: the contract JSON envelope is preserved.
		api := httptest.NewRecorder()
		routes.ServeHTTP(api, newRequest(""))
		if api.Code != http.StatusUnauthorized {
			t.Fatalf("api status = %d, want 401", api.Code)
		}
		if _, code := decodeErrorCode(t, api); code != "authentication_failed" {
			t.Errorf("api code = %q, want authentication_failed", code)
		}
		if got := api.Header().Get("Content-Type"); got != "application/vnd.i18n.error+json; schema=1" {
			t.Errorf("api Content-Type = %q, want the error envelope media type", got)
		}
	})
}

// TestOIDCDefaultHTTPClientTimeout proves the provider HTTP client carries a
// bounded timeout by default (P1-004 review F6): a hung provider cannot hold
// callback goroutines indefinitely.
func TestOIDCDefaultHTTPClientTimeout(t *testing.T) {
	t.Parallel()
	if defaultOIDCHTTPClient.Timeout != 15*time.Second {
		t.Errorf("default OIDC HTTP client timeout = %v, want 15s", defaultOIDCHTTPClient.Timeout)
	}
	provider := newFakeOIDCProvider(t)
	client, err := NewOIDCClient(context.Background(), OIDCConfig{
		Issuer:       provider.issuer,
		ClientID:     provider.clientID,
		ClientSecret: provider.clientSecret,
		RedirectURI:  provider.redirectURI,
	}, WithOIDCPKCEKey(testOIDCPKCEKey))
	if err != nil {
		t.Fatalf("NewOIDCClient with the default HTTP client: %v", err)
	}
	if client.httpClient != defaultOIDCHTTPClient {
		t.Error("client built without WithOIDCHTTPClient does not use the default bounded client")
	}
	if client.httpClient.Timeout != 15*time.Second {
		t.Errorf("client HTTP timeout = %v, want 15s", client.httpClient.Timeout)
	}
}

// TestOIDCCallbackParameterBounds proves the callback parameter validation
// messages (P1-004 review, coherence minor 1): over-long values are reported
// as invalid parameters, not as missing ones, and an over-long code is
// rejected before any lookup.
func TestOIDCCallbackParameterBounds(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		query, _ := f.startFlow(t, "")
		state := query.Get("state")

		recorder := f.callback(t, url.Values{"state": {state}, "code": {strings.Repeat("x", maxOIDCCodeBytes+1)}})
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("over-long code status = %d, want 400", recorder.Code)
		}
		body := decodeError(t, recorder)
		if body.Code != "validation_failed" {
			t.Errorf("over-long code error code = %q, want validation_failed", body.Code)
		}
		if body.Message != "the callback parameters are not valid" {
			t.Errorf("over-long code message = %q, want %q", body.Message, "the callback parameters are not valid")
		}

		recorder = f.callback(t, url.Values{"state": {strings.Repeat("A", maxOIDCStateBytes+1)}, "code": {"x"}})
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("over-long state status = %d, want 400", recorder.Code)
		}
		body = decodeError(t, recorder)
		if body.Message != "the callback parameters are not valid" {
			t.Errorf("over-long state message = %q, want %q", body.Message, "the callback parameters are not valid")
		}

		// Genuinely missing parameters keep the required message.
		recorder = f.callback(t, url.Values{"state": {state}})
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("missing code status = %d, want 400", recorder.Code)
		}
		body = decodeError(t, recorder)
		if body.Message != "state and code are required" {
			t.Errorf("missing code message = %q, want %q", body.Message, "state and code are required")
		}
	})
}

// TestOIDCPKCEKeyValidation proves the derivation-key contract (P1-004
// review, quality minor 6): keys shorter than 32 bytes are refused at
// construction, and WithOIDCPKCEKey takes a defensive copy so caller mutation
// after construction cannot change the derived verifiers.
func TestOIDCPKCEKeyValidation(t *testing.T) {
	t.Parallel()
	provider := newFakeOIDCProvider(t)
	cfg := OIDCConfig{
		Issuer:       provider.issuer,
		ClientID:     provider.clientID,
		ClientSecret: provider.clientSecret,
		RedirectURI:  provider.redirectURI,
	}
	if _, err := NewOIDCClient(context.Background(), cfg,
		WithOIDCPKCEKey(make([]byte, oidcPKCEKeyMinBytes-1)),
		WithOIDCHTTPClient(provider.server.Client())); err == nil {
		t.Error("NewOIDCClient accepted a 31-byte PKCE key, want error")
	}
	if _, err := NewOIDCClient(context.Background(), cfg,
		WithOIDCPKCEKey(nil),
		WithOIDCHTTPClient(provider.server.Client())); err == nil {
		t.Error("NewOIDCClient accepted a nil PKCE key, want error")
	}

	key := make([]byte, oidcPKCEKeyMinBytes)
	for i := range key {
		key[i] = byte(i + 1)
	}
	client, err := NewOIDCClient(context.Background(), cfg,
		WithOIDCPKCEKey(key), WithOIDCHTTPClient(provider.server.Client()))
	if err != nil {
		t.Fatalf("NewOIDCClient: %v", err)
	}
	before := client.VerifierForState("state-value")
	// Mutating the caller's slice after construction must not change the
	// derivation: the option took a defensive copy.
	for i := range key {
		key[i] = 0xff
	}
	if after := client.VerifierForState("state-value"); after != before {
		t.Error("verifier changed after the caller mutated the key slice; WithOIDCPKCEKey must copy")
	}
}

// TestOIDCDeleteExpiredFlowStates proves the store-level janitor primitive
// (P1-004 review F3) on both backends: expired rows are deleted, live rows
// survive, and the deleted count is exact.
func TestOIDCDeleteExpiredFlowStates(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		store := NewOIDCStore(db, backend, WithOIDCStoreClock(clock.Now))
		ctx := context.Background()

		liveExpiry := clock.Now().Add(OIDCStateTTL)
		if err := store.CreateFlowState(ctx, hashToken("live-state"), hashToken("live-nonce"), hashToken("live-binding"), "", liveExpiry); err != nil {
			t.Fatalf("CreateFlowState(live): %v", err)
		}
		if err := store.CreateFlowState(ctx, hashToken("expired-state"), hashToken("expired-nonce"), hashToken("expired-binding"), "", clock.Now().Add(-time.Second)); err != nil {
			t.Fatalf("CreateFlowState(expired): %v", err)
		}

		deleted, err := store.DeleteExpiredFlowStates(ctx, clock.Now())
		if err != nil {
			t.Fatalf("DeleteExpiredFlowStates: %v", err)
		}
		if deleted != 1 {
			t.Errorf("deleted = %d, want 1", deleted)
		}
		// The live row still consumes; the expired row is gone.
		if _, err := store.ConsumeFlowState(ctx, hashToken("live-state")); err != nil {
			t.Errorf("live row consume error = %v, want nil", err)
		}
		if _, err := store.ConsumeFlowState(ctx, hashToken("expired-state")); !errors.Is(err, ErrOIDCStateNotFound) {
			t.Errorf("expired row consume error = %v, want ErrOIDCStateNotFound", err)
		}
		// A second pass deletes nothing.
		if deleted, err := store.DeleteExpiredFlowStates(ctx, clock.Now()); err != nil || deleted != 0 {
			t.Errorf("second pass = %d, %v; want 0, nil", deleted, err)
		}
	})
}

// TestOIDCFlowStateJanitor proves the periodic janitor loop (P1-004 review
// F3): it runs a boot-time cleanup and then cleans on every interval tick
// until the context is canceled, evaluating expiry with the service clock
// while ticking on the real clock.
func TestOIDCFlowStateJanitor(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		ctx := context.Background()

		// One already-expired row and one live row, written directly through
		// the store with the service clock.
		if err := f.service.oidcStore.CreateFlowState(ctx, hashToken("janitor-expired"), hashToken("n1"), hashToken("b1"), "", f.clock.Now().Add(-time.Minute)); err != nil {
			t.Fatalf("CreateFlowState(expired): %v", err)
		}
		if err := f.service.oidcStore.CreateFlowState(ctx, hashToken("janitor-live"), hashToken("n2"), hashToken("b2"), "", f.clock.Now().Add(time.Hour)); err != nil {
			t.Fatalf("CreateFlowState(live): %v", err)
		}

		janitorCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		errs := make(chan error, 8)
		go f.service.RunOIDCFlowStateJanitor(janitorCtx, 10*time.Millisecond, func(err error) { errs <- err })

		// The boot-time run deletes the expired row; poll with a real
		// deadline because the janitor ticks on the real clock.
		deadline := time.Now().Add(10 * time.Second)
		for {
			var remaining int
			if err := f.db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM oidc_flow_states WHERE state_hash = ?"), hashToken("janitor-expired")).Scan(&remaining); err != nil {
				t.Fatalf("count expired row: %v", err)
			}
			if remaining == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("janitor did not delete the expired row within 10s")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The live row survives every tick.
		var live int
		if err := f.db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM oidc_flow_states WHERE state_hash = ?"), hashToken("janitor-live")).Scan(&live); err != nil {
			t.Fatalf("count live row: %v", err)
		}
		if live != 1 {
			t.Errorf("live rows = %d, want 1 (janitor must not delete unexpired flows)", live)
		}

		// Expiry follows the service clock: advancing the manual clock past
		// the live row's expiry lets the next tick delete it.
		f.clock.Set(f.clock.Now().Add(2 * time.Hour))
		deadline = time.Now().Add(10 * time.Second)
		for {
			if countFlowRows(t, f) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("janitor did not delete the newly-expired row within 10s")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		select {
		case err := <-errs:
			t.Errorf("janitor reported an error: %v", err)
		default:
		}
	})
}

// failTokenTransport delegates every request except the token endpoint, which
// fails with a connection error — the network-failure path of the exchange
// (P1-004 review F7).
type failTokenTransport struct {
	base http.RoundTripper
}

func (t *failTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/token" {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	return t.base.RoundTrip(req)
}

// TestOIDCTokenExchangeNetworkFailure proves a provider network failure
// (connection refused, not an HTTP 5xx) maps to the retryable 503
// provider_unavailable with the provider_unavailable audit reason, both at
// the client boundary and through the full callback flow (P1-004 review F7).
func TestOIDCTokenExchangeNetworkFailure(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		handle := openTestDB(t, backend)
		provider := newFakeOIDCProvider(t)
		clock := newManualClock()
		provider.now = clock.Now
		httpClient := &http.Client{Transport: &failTokenTransport{base: provider.server.Client().Transport}}
		client, err := NewOIDCClient(context.Background(), OIDCConfig{
			Issuer:       provider.issuer,
			ClientID:     provider.clientID,
			ClientSecret: provider.clientSecret,
			RedirectURI:  provider.redirectURI,
		}, WithOIDCPKCEKey(testOIDCPKCEKey), WithOIDCHTTPClient(httpClient))
		if err != nil {
			t.Fatalf("NewOIDCClient: %v", err)
		}

		// Client boundary: the transport error is ErrOIDCProviderUnavailable.
		if _, err := client.Exchange(context.Background(), "fake-code-1", "verifier"); !errors.Is(err, ErrOIDCProviderUnavailable) {
			t.Errorf("Exchange error = %v, want ErrOIDCProviderUnavailable", err)
		}

		// Full flow: the callback maps it to 503 provider_unavailable with
		// Retry-After and records the provider_unavailable audit reason.
		events := &[]AuditEvent{}
		recorder := AuditRecorderFunc(func(_ context.Context, event AuditEvent) { *events = append(*events, event) })
		service, err := NewService(handle, handle.Backend, newTestHasher(t), fastSessionConfig(),
			WithServiceClock(clock.Now), WithAuditRecorder(recorder), WithOIDCClient(client))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		user := createTestUser(t, service, "network@example.test", "correct-horse-42")
		if err := service.LinkOIDCIdentity(context.Background(), provider.issuer, "subject-network", user.ID); err != nil {
			t.Fatalf("LinkOIDCIdentity: %v", err)
		}
		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		handler, err := NewHandler(service, policy, nil, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		f := &oidcFixture{handler: handler, service: service, provider: provider, clock: clock, events: events, db: handle.DB, backend: handle.Backend}

		query, _ := f.startFlow(t, "")
		code := provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-network")
		resp := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		if resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("network-failure callback status = %d, want 503; body=%s", resp.Code, resp.Body.String())
		}
		body := decodeError(t, resp)
		if body.Code != "provider_unavailable" {
			t.Errorf("code = %q, want provider_unavailable", body.Code)
		}
		if !body.Retryable {
			t.Error("provider_unavailable must be retryable")
		}
		if resp.Header().Get("Retry-After") == "" {
			t.Error("503 response carries no Retry-After header")
		}
		if !strings.Contains(body.Message, "restart the sign-in flow") {
			t.Errorf("message = %q, want restart guidance (the state is already consumed)", body.Message)
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "provider_unavailable" {
			t.Errorf("audit reasons = %v, want [provider_unavailable]", reasons)
		}
		if cookies := f.sessionCookies(resp); len(cookies) != 0 {
			t.Error("network-failure callback issued a session cookie")
		}
	})
}

// TestOIDCConcurrentLinkRace proves the concurrent link contract (P1-004
// review F8): racing links for one (issuer, subject) tuple against two
// different users produce exactly one created link, every other racer either
// sees the idempotent re-link for the winning user or an
// ErrOIDCIdentityConflict, and the stored mapping is never silently
// re-pointed. SQLite may additionally answer racers with transient busy
// errors, which are tolerated there only.
//
// The test deliberately does not run in parallel: the racing goroutines each
// hold a database connection, and the shared PostgreSQL conformance container
// rejects connections beyond its small limit when the whole parallel suite
// holds pools at once.
func TestOIDCConcurrentLinkRace(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		store := NewOIDCStore(db, backend)
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig())
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		userA := createTestUser(t, service, "race-a@example.test", "correct-horse-42")
		userB := createTestUser(t, service, "race-b@example.test", "correct-horse-42")

		const racers = 8
		start := make(chan struct{})
		type result struct {
			userID  string
			created bool
			err     error
		}
		results := make([]result, racers)
		var wg sync.WaitGroup
		for i := 0; i < racers; i++ {
			userID := userA.ID
			if i%2 == 1 {
				userID = userB.ID
			}
			wg.Add(1)
			go func(i int, userID string) {
				defer wg.Done()
				<-start
				created, err := store.LinkIdentity(ctx, "https://issuer.example", "race-subject", userID)
				results[i] = result{userID: userID, created: created, err: err}
			}(i, userID)
		}
		close(start)
		wg.Wait()

		var createdCount, idempotentCount, conflictCount, busyCount int
		var winner string
		for _, r := range results {
			switch {
			case r.err == nil && r.created:
				createdCount++
				winner = r.userID
			case r.err == nil:
				idempotentCount++
				if r.userID != winner && winner != "" {
					// Checked again below once the winner is known.
				}
			case errors.Is(r.err, ErrOIDCIdentityConflict):
				conflictCount++
			default:
				busyCount++
				if backend != contract.BackendSQLite {
					t.Errorf("unexpected link error on %s: %v", backend, r.err)
				}
			}
		}
		if createdCount > 1 {
			t.Errorf("created count = %d, want at most 1", createdCount)
		}
		if busyCount > 0 && backend != contract.BackendSQLite {
			t.Errorf("busy errors on %s: %d", backend, busyCount)
		}

		// The stored mapping points at exactly one user, and every nil-error
		// result belongs to that user: no silent re-pointing.
		linked, err := store.UserByIdentity(ctx, "https://issuer.example", "race-subject")
		if err != nil {
			t.Fatalf("UserByIdentity: %v (created=%d idempotent=%d conflicts=%d busy=%d)",
				err, createdCount, idempotentCount, conflictCount, busyCount)
		}
		if linked.ID != userA.ID && linked.ID != userB.ID {
			t.Errorf("linked user = %q, want one of the racing users", linked.ID)
		}
		if winner != "" && winner != linked.ID {
			t.Errorf("creator user = %q but stored mapping = %q; the mapping moved after creation", winner, linked.ID)
		}
		for _, r := range results {
			if r.err == nil && r.userID != linked.ID {
				t.Errorf("racer for user %q saw success but the mapping points at %q", r.userID, linked.ID)
			}
		}
		// A late link attempt for the losing user conflicts; it never
		// re-points the tuple.
		loser := userA.ID
		if linked.ID == userA.ID {
			loser = userB.ID
		}
		if _, err := store.LinkIdentity(ctx, "https://issuer.example", "race-subject", loser); !errors.Is(err, ErrOIDCIdentityConflict) {
			t.Errorf("late link for the losing user error = %v, want ErrOIDCIdentityConflict", err)
		}
		again, err := store.UserByIdentity(ctx, "https://issuer.example", "race-subject")
		if err != nil || again.ID != linked.ID {
			t.Errorf("mapping after late conflict = %q, %v; want unchanged %q", again.ID, err, linked.ID)
		}
	})
}

// TestOIDCConcurrentFlowStateConsume proves single-use consumption under
// concurrency (P1-004 review, quality minor 9): racing consumes of one state
// yield exactly one success and leave no row behind. Like the link race test
// it runs sequentially to stay within the shared PostgreSQL connection limit.
func TestOIDCConcurrentFlowStateConsume(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		store := NewOIDCStore(db, backend, WithOIDCStoreClock(clock.Now))
		ctx := context.Background()
		if err := store.CreateFlowState(ctx, hashToken("race-state"), hashToken("race-nonce"), hashToken("race-binding"), "", clock.Now().Add(OIDCStateTTL)); err != nil {
			t.Fatalf("CreateFlowState: %v", err)
		}

		const racers = 8
		start := make(chan struct{})
		errs := make([]error, racers)
		var wg sync.WaitGroup
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = store.ConsumeFlowState(ctx, hashToken("race-state"))
			}(i)
		}
		close(start)
		wg.Wait()

		var successes, notFound, busy int
		for _, err := range errs {
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrOIDCStateNotFound):
				notFound++
			default:
				busy++
				if backend != contract.BackendSQLite {
					t.Errorf("unexpected consume error on %s: %v", backend, err)
				}
			}
		}
		if successes != 1 {
			t.Errorf("successful consumes = %d, want exactly 1 (notFound=%d busy=%d)", successes, notFound, busy)
		}
		var remaining int
		if err := db.QueryRowContext(ctx, backend.Rebind("SELECT COUNT(*) FROM oidc_flow_states WHERE state_hash = ?"), hashToken("race-state")).Scan(&remaining); err != nil {
			t.Fatalf("count rows: %v", err)
		}
		if remaining != 0 {
			t.Errorf("flow rows remaining = %d, want 0", remaining)
		}
	})
}

// TestOIDCMalformedTokenSuccessBody proves the audit classification fix
// (P1-004 review, quality minor 5): a token endpoint that answers 200 with a
// body that is not a usable token response (undecodable JSON, or JSON without
// an id_token) is an ID-token validation failure — audit reason
// id_token_invalid — not a code rejection (token_exchange_rejected). The HTTP
// response stays the indistinguishable 401 either way.
func TestOIDCMalformedTokenSuccessBody(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		for name, body := range map[string]string{
			"undecodable JSON": "this is not json",
			"missing id_token": `{"access_token":"fake-access-token","token_type":"Bearer"}`,
		} {
			t.Run(name, func(t *testing.T) {
				f := newOIDCFixture(t, backend, ModeHTTPS)
				f.linkUser(t, "malformed@example.test", "subject-malformed")
				query, _ := f.startFlow(t, "")
				code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-malformed")
				f.provider.mu.Lock()
				f.provider.tokenBodyOverride = body
				f.provider.mu.Unlock()

				recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
				if recorder.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
				}
				if _, code := decodeErrorCode(t, recorder); code != "authentication_failed" {
					t.Errorf("code = %q, want authentication_failed", code)
				}
				if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "id_token_invalid" {
					t.Errorf("audit reasons = %v, want [id_token_invalid]", reasons)
				}
				if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
					t.Error("malformed-body callback issued a session cookie")
				}
			})
		}
	})
}

// TestOIDCCallbackOriginExemption proves the OIDC callback is exempt from the
// same-origin Origin check (P1-004 review round 3, F1): the callback is a
// cross-site top-level GET navigation by definition, so browsers may send
// Origin: null or the provider's origin, and rejecting those would break every
// sign-in. The exemption is narrow — the start route and every other identity
// route keep the check.
func TestOIDCCallbackOriginExemption(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "origin@example.test", "subject-origin")
		routes := f.handler.Routes()

		callbackWithOrigin := func(t *testing.T, query url.Values, origin string) *httptest.ResponseRecorder {
			t.Helper()
			request := httptest.NewRequest(http.MethodGet, "https://"+testHost+"/v1/auth/oidc/callback?"+query.Encode(), nil)
			request.RemoteAddr = "203.0.113.10:12345"
			if origin != "" {
				request.Header.Set("Origin", origin)
			}
			if f.binding != nil {
				request.AddCookie(&http.Cookie{Name: f.binding.Name, Value: f.binding.Value})
			}
			recorder := httptest.NewRecorder()
			routes.ServeHTTP(recorder, request)
			return recorder
		}

		// Unknown state with Origin: null — must reach the handler (401),
		// not be rejected by the CORS wrapper (403).
		recorder := callbackWithOrigin(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"x"}}, "null")
		if recorder.Code == http.StatusForbidden {
			t.Fatalf("Origin: null callback was rejected by the Origin check (403); body=%s", recorder.Body.String())
		}
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("Origin: null callback status = %d, want 401 (unknown state)", recorder.Code)
		}

		// The provider's own origin on the navigation — same expectation.
		recorder = callbackWithOrigin(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"x"}}, "https://provider.example")
		if recorder.Code == http.StatusForbidden {
			t.Fatalf("provider-origin callback was rejected by the Origin check (403); body=%s", recorder.Body.String())
		}
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("provider-origin callback status = %d, want 401 (unknown state)", recorder.Code)
		}

		// The full success flow with Origin: null on the callback — the
		// real-browser navigation case — must issue the session.
		query, _ := f.startFlow(t, "")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-origin")
		recorder = callbackWithOrigin(t, url.Values{"state": {query.Get("state")}, "code": {code}}, "null")
		if recorder.Code != http.StatusFound {
			t.Fatalf("Origin: null success callback status = %d, want 302; body=%s", recorder.Code, recorder.Body.String())
		}
		if cookies := f.sessionCookies(recorder); len(cookies) != 1 {
			t.Errorf("Origin: null success callback issued %d session cookies, want 1", len(cookies))
		}

		// The exemption is narrow: the start route still rejects
		// cross-origin requests, and so does the local login route.
		start := doJSON(t, routes, http.MethodPost, "/v1/auth/oidc/start", "", map[string]string{"Origin": "https://evil.example"})
		if start.Code != http.StatusForbidden {
			t.Errorf("cross-origin start status = %d, want 403 (the exemption must not widen)", start.Code)
		}
		login := doJSON(t, routes, http.MethodPost, "/v1/auth/login", `{"email":"a@example.test","password":"correct-horse-42"}`,
			map[string]string{"Origin": "https://evil.example"})
		if login.Code != http.StatusForbidden {
			t.Errorf("cross-origin login status = %d, want 403 (the exemption must not widen)", login.Code)
		}
	})
}

// TestOIDCDeleteExpiredFlowStatesFractionalSeconds proves the janitor compares
// expiry chronologically, not lexicographically (P1-004 review round 3, F2).
// RFC3339Nano trims trailing zeros, so within one second TEXT order differs
// from time order: a row stored without a fraction ("...00Z") sorts AFTER a
// fractional bound ("...00.5Z"), and a fractional row ("...02.5Z") sorts
// BEFORE a fraction-less bound ("...02Z"). The old SQL delete missed the
// first case and deleted the second (a live row up to a second early); the
// Go-side comparison must get both right.
func TestOIDCDeleteExpiredFlowStatesFractionalSeconds(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		store := NewOIDCStore(db, backend, WithOIDCStoreClock(clock.Now))
		ctx := context.Background()
		at := func(second int, nanos int) time.Time {
			return time.Date(2026, 12, 22, 11, 0, second, nanos, time.UTC)
		}
		create := func(state string, expiresAt time.Time) {
			t.Helper()
			if err := store.CreateFlowState(ctx, hashToken(state), hashToken("n-"+state), hashToken("b-"+state), "", expiresAt); err != nil {
				t.Fatalf("CreateFlowState(%s): %v", state, err)
			}
		}
		rawExpiry := func(state string) string {
			t.Helper()
			var raw string
			if err := db.QueryRowContext(ctx, backend.Rebind(
				"SELECT expires_at FROM oidc_flow_states WHERE state_hash = ?"), hashToken(state)).Scan(&raw); err != nil {
				t.Fatalf("read raw expires_at(%s): %v", state, err)
			}
			return raw
		}
		count := func() int {
			t.Helper()
			var n int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM oidc_flow_states").Scan(&n); err != nil {
				t.Fatalf("count rows: %v", err)
			}
			return n
		}

		// Phase 1: now carries a fractional second (11:00:00.5).
		now := at(0, 500_000_000)
		create("expired-exact-second", at(0, 0))       // stored "...00Z"; old SQL misses it ('Z' > '.')
		create("expired-earlier", at(-1, 999_000_000)) // stored "...59.999Z"
		create("expired-at-now", now)                  // boundary: now >= expiresAt means expired
		create("live-fraction", at(0, 750_000_000))    // stored "...00.75Z"; live
		create("live-next-second", at(1, 0))           // stored "...01Z"; live

		// The stored formats are the variable-width RFC3339Nano forms that
		// break lexicographic comparison — pin that precondition.
		if raw := rawExpiry("expired-exact-second"); raw != "2026-12-22T11:00:00Z" {
			t.Fatalf("raw expires_at = %q, want the fraction-less form 2026-12-22T11:00:00Z", raw)
		}
		if raw := rawExpiry("live-fraction"); raw != "2026-12-22T11:00:00.75Z" {
			t.Fatalf("raw expires_at = %q, want 2026-12-22T11:00:00.75Z", raw)
		}

		deleted, err := store.DeleteExpiredFlowStates(ctx, now)
		if err != nil {
			t.Fatalf("DeleteExpiredFlowStates: %v", err)
		}
		if deleted != 3 {
			t.Errorf("phase 1 deleted = %d, want 3 (expired-exact-second, expired-earlier, expired-at-now)", deleted)
		}
		if n := count(); n != 2 {
			t.Errorf("phase 1 remaining rows = %d, want 2 (the two live rows)", n)
		}

		// Phase 2: now falls exactly on a second boundary (11:00:02.000), so
		// the bound formats without a fraction. A live row expiring inside
		// the same second ("...02.5Z") sorts BEFORE that bound
		// lexicographically — the old SQL delete removed it up to a second
		// early. The two phase-1 survivors are long expired by now.
		now2 := at(2, 0)
		create("live-same-second", at(2, 500_000_000)) // stored "...02.5Z"; live
		if raw := rawExpiry("live-same-second"); raw != "2026-12-22T11:00:02.5Z" {
			t.Fatalf("raw expires_at = %q, want 2026-12-22T11:00:02.5Z", raw)
		}

		deleted, err = store.DeleteExpiredFlowStates(ctx, now2)
		if err != nil {
			t.Fatalf("DeleteExpiredFlowStates(phase 2): %v", err)
		}
		if deleted != 2 {
			t.Errorf("phase 2 deleted = %d, want 2 (the two phase-1 survivors; the live same-second row must survive)", deleted)
		}
		if n := count(); n != 1 {
			t.Errorf("phase 2 remaining rows = %d, want 1 (only the live same-second row)", n)
		}
		// rawExpiry fatals when the row is gone, so reaching this read at
		// all proves the live same-second row was not deleted early.
		rawExpiry("live-same-second")
	})
}
