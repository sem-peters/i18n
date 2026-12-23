package identity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestOIDCPKCEVerifierDerivation proves the deterministic verifier derivation
// contract: 64 bytes as 86 unpadded base64url characters, deterministic per
// state, distinct across states and keys, and an S256 challenge computed per
// RFC 7636 (validated against the RFC 7636 appendix B test vector).
func TestOIDCPKCEVerifierDerivation(t *testing.T) {
	t.Parallel()
	provider := newFakeOIDCProvider(t)
	newClient := func(t *testing.T, key []byte) *OIDCClient {
		client, err := NewOIDCClient(context.Background(), OIDCConfig{
			Issuer:       provider.issuer,
			ClientID:     provider.clientID,
			ClientSecret: provider.clientSecret,
			RedirectURI:  provider.redirectURI,
		}, WithOIDCPKCEKey(key), WithOIDCHTTPClient(provider.server.Client()))
		if err != nil {
			t.Fatalf("NewOIDCClient: %v", err)
		}
		return client
	}
	client := newClient(t, testOIDCPKCEKey)

	verifier := client.VerifierForState("state-value-1")
	if len(verifier) != 86 {
		t.Errorf("verifier length = %d, want 86", len(verifier))
	}
	raw, err := base64.RawURLEncoding.DecodeString(verifier)
	if err != nil || len(raw) != oidcVerifierBytes {
		t.Errorf("verifier decodes to %d bytes (err=%v), want %d", len(raw), err, oidcVerifierBytes)
	}
	if again := client.VerifierForState("state-value-1"); again != verifier {
		t.Error("verifier derivation is not deterministic for the same state")
	}
	if other := client.VerifierForState("state-value-2"); other == verifier {
		t.Error("different states derived the same verifier")
	}
	otherKeyClient := newClient(t, []byte("fedcba9876543210fedcba9876543210"))
	if other := otherKeyClient.VerifierForState("state-value-1"); other == verifier {
		t.Error("different keys derived the same verifier")
	}

	// RFC 7636 appendix B: the S256 challenge of the RFC's example verifier
	// is the published value. This pins the challenge encoding the flow uses.
	const rfcVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const rfcChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	sum := sha256.Sum256([]byte(rfcVerifier))
	if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != rfcChallenge {
		t.Errorf("RFC 7636 challenge = %q, want %q", got, rfcChallenge)
	}

	// NewFlowParameters binds the challenge to the derived verifier and
	// returns an independent flow-binding value for the browser cookie.
	state, nonce, binding, challenge, err := client.NewFlowParameters()
	if err != nil {
		t.Fatalf("NewFlowParameters: %v", err)
	}
	sum = sha256.Sum256([]byte(client.VerifierForState(state)))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		t.Error("NewFlowParameters challenge does not match the derived verifier")
	}
	if len(state) != 43 || len(nonce) != 43 || len(binding) != 43 {
		t.Errorf("state/nonce/binding lengths = %d/%d/%d, want 43/43/43", len(state), len(nonce), len(binding))
	}
	if binding == state || binding == nonce {
		t.Error("flow binding is not independent of state and nonce")
	}
}

// TestOIDCStoreFlowStates proves the store-level flow state contract on both
// backends: create, consume (single-use), expiry, and unknown states.
func TestOIDCStoreFlowStates(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		store := NewOIDCStore(db, backend, WithOIDCStoreClock(clock.Now))
		ctx := context.Background()

		expiresAt := clock.Now().Add(OIDCStateTTL)
		if err := store.CreateFlowState(ctx, hashToken("state-a"), hashToken("nonce-a"), hashToken("binding-a"), "/applications", expiresAt); err != nil {
			t.Fatalf("CreateFlowState: %v", err)
		}
		flow, err := store.ConsumeFlowState(ctx, hashToken("state-a"))
		if err != nil {
			t.Fatalf("ConsumeFlowState: %v", err)
		}
		if flow.NonceHash != hashToken("nonce-a") || flow.BindingHash != hashToken("binding-a") ||
			flow.ReturnTo != "/applications" || !flow.ExpiresAt.Equal(expiresAt) {
			t.Errorf("flow = %+v, want nonce/binding hashes, returnTo, expiry", flow)
		}
		// Single-use: a second consume finds nothing.
		if _, err := store.ConsumeFlowState(ctx, hashToken("state-a")); !errors.Is(err, ErrOIDCStateNotFound) {
			t.Errorf("second consume error = %v, want ErrOIDCStateNotFound", err)
		}
		// Unknown state.
		if _, err := store.ConsumeFlowState(ctx, hashToken("state-unknown")); !errors.Is(err, ErrOIDCStateNotFound) {
			t.Errorf("unknown consume error = %v, want ErrOIDCStateNotFound", err)
		}
		// Expiry: now >= expires_at consumes and reports expired.
		if err := store.CreateFlowState(ctx, hashToken("state-b"), hashToken("nonce-b"), hashToken("binding-b"), "", clock.Now().Add(time.Minute)); err != nil {
			t.Fatalf("CreateFlowState(b): %v", err)
		}
		clock.Set(clock.Now().Add(time.Minute))
		if _, err := store.ConsumeFlowState(ctx, hashToken("state-b")); !errors.Is(err, ErrOIDCStateExpired) {
			t.Errorf("expired consume error = %v, want ErrOIDCStateExpired", err)
		}
		if _, err := store.ConsumeFlowState(ctx, hashToken("state-b")); !errors.Is(err, ErrOIDCStateNotFound) {
			t.Errorf("consumed expired state error = %v, want ErrOIDCStateNotFound", err)
		}
	})
}

// TestOIDCStoreIdentityLinks proves the store-level link contract: create,
// idempotent re-link, conflict, and lookup.
func TestOIDCStoreIdentityLinks(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		store := NewOIDCStore(db, backend)
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig())
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		userA := createTestUser(t, service, "a@example.test", "correct-horse-42")
		userB := createTestUser(t, service, "b@example.test", "correct-horse-42")

		created, err := store.LinkIdentity(ctx, "https://issuer.example", "subject-1", userA.ID)
		if err != nil || !created {
			t.Fatalf("LinkIdentity(create) = %t, %v; want true, nil", created, err)
		}
		created, err = store.LinkIdentity(ctx, "https://issuer.example", "subject-1", userA.ID)
		if err != nil || created {
			t.Errorf("LinkIdentity(re-link) = %t, %v; want false, nil", created, err)
		}
		if _, err := store.LinkIdentity(ctx, "https://issuer.example", "subject-1", userB.ID); !errors.Is(err, ErrOIDCIdentityConflict) {
			t.Errorf("LinkIdentity(conflict) error = %v, want ErrOIDCIdentityConflict", err)
		}
		user, err := store.UserByIdentity(ctx, "https://issuer.example", "subject-1")
		if err != nil || user.ID != userA.ID {
			t.Errorf("UserByIdentity = %q, %v; want %q", user.ID, err, userA.ID)
		}
		if _, err := store.UserByIdentity(ctx, "https://issuer.example", "subject-unknown"); !errors.Is(err, ErrOIDCIdentityNotLinked) {
			t.Errorf("UserByIdentity(unknown) error = %v, want ErrOIDCIdentityNotLinked", err)
		}
		// Empty inputs are rejected.
		if _, err := store.LinkIdentity(ctx, "", "subject", userA.ID); err == nil {
			t.Error("LinkIdentity(empty issuer) succeeded, want error")
		}
	})
}

// TestNewOIDCClientValidation proves constructor validation: required fields,
// the PKCE key, discovery failures, and issuer mismatch all fail before any
// flow can run.
func TestNewOIDCClientValidation(t *testing.T) {
	t.Parallel()
	provider := newFakeOIDCProvider(t)
	valid := OIDCConfig{
		Issuer:       provider.issuer,
		ClientID:     provider.clientID,
		ClientSecret: provider.clientSecret,
		RedirectURI:  provider.redirectURI,
	}
	ctx := context.Background()

	if _, err := NewOIDCClient(ctx, valid); err == nil {
		t.Error("NewOIDCClient without PKCE key succeeded, want error")
	}
	for name, mutate := range map[string]func(*OIDCConfig){
		"issuer":       func(c *OIDCConfig) { c.Issuer = "" },
		"clientID":     func(c *OIDCConfig) { c.ClientID = "" },
		"clientSecret": func(c *OIDCConfig) { c.ClientSecret = "" },
		"redirectURI":  func(c *OIDCConfig) { c.RedirectURI = "" },
	} {
		cfg := valid
		mutate(&cfg)
		if _, err := NewOIDCClient(ctx, cfg, WithOIDCPKCEKey(testOIDCPKCEKey), WithOIDCHTTPClient(provider.server.Client())); err == nil {
			t.Errorf("NewOIDCClient with empty %s succeeded, want error", name)
		}
	}
	// Unreachable provider: discovery fails at construction.
	if _, err := NewOIDCClient(ctx, OIDCConfig{
		Issuer:       "http://127.0.0.1:1",
		ClientID:     "x",
		ClientSecret: "y",
		RedirectURI:  "https://example.test/callback",
	}, WithOIDCPKCEKey(testOIDCPKCEKey)); err == nil {
		t.Error("NewOIDCClient against an unreachable provider succeeded, want error")
	}
	// Issuer mismatch: the discovery document names a different issuer.
	provider.mu.Lock()
	provider.discoveryDoc = map[string]any{
		"issuer":                 "https://someone-else.example",
		"authorization_endpoint": provider.issuer + "/authorize",
		"token_endpoint":         provider.issuer + "/token",
		"jwks_uri":               provider.issuer + "/keys",
	}
	provider.mu.Unlock()
	if _, err := NewOIDCClient(ctx, valid, WithOIDCPKCEKey(testOIDCPKCEKey), WithOIDCHTTPClient(provider.server.Client())); err == nil {
		t.Error("NewOIDCClient with mismatched discovery issuer succeeded, want error")
	}
	provider.mu.Lock()
	provider.discoveryDoc = nil
	provider.mu.Unlock()
}

// TestOIDCDisabledService proves a service built without an OIDC client
// fails every OIDC operation with ErrOIDCNotConfigured and mounts no OIDC
// routes.
func TestOIDCDisabledService(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		clock := newManualClock()
		service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if service.OIDCEnabled() {
			t.Error("OIDCEnabled() = true without a client")
		}
		ctx := context.Background()
		if _, err := service.BeginOIDCLogin(ctx, "", ""); !errors.Is(err, ErrOIDCNotConfigured) {
			t.Errorf("BeginOIDCLogin error = %v, want ErrOIDCNotConfigured", err)
		}
		if _, err := service.CompleteOIDCLogin(ctx, "state", "code", ""); !errors.Is(err, ErrOIDCNotConfigured) {
			t.Errorf("CompleteOIDCLogin error = %v, want ErrOIDCNotConfigured", err)
		}
		if err := service.LinkOIDCIdentity(ctx, "https://issuer.example", "subject", "user"); !errors.Is(err, ErrOIDCNotConfigured) {
			t.Errorf("LinkOIDCIdentity error = %v, want ErrOIDCNotConfigured", err)
		}

		policy, err := NewTransportPolicy(ModeHTTPS)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		handler, err := NewHandler(service, policy, nil, WithHandlerClock(clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		routes := handler.Routes()
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/v1/auth/oidc/start"},
			{http.MethodGet, "/v1/auth/oidc/callback"},
		} {
			recorder := doJSON(t, routes, route.method, route.path, "", nil)
			if recorder.Code != http.StatusNotFound {
				t.Errorf("%s %s status = %d, want 404 when OIDC is disabled", route.method, route.path, recorder.Code)
			}
		}
	})
}

// TestOIDCRouteAbsence proves the P1-004 boundary: with OIDC enabled the only
// OIDC routes are oidcStart and oidcCallback; every CLI device/token/refresh/
// revocation route, the local JWKS route, and logout stay absent (P2-001).
func TestOIDCRouteAbsence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		routes := f.handler.Routes()
		for _, route := range []struct{ method, path string }{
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
			recorder := doJSON(t, routes, route.method, route.path, "{}", nil)
			if recorder.Code != http.StatusNotFound {
				t.Errorf("%s %s status = %d, want 404 (route must be absent)", route.method, route.path, recorder.Code)
			}
			if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
				t.Errorf("%s %s issued cookies; absent routes must not create sessions", route.method, route.path)
			}
		}
		// Method-contract cases, asserted exactly (round-1 Tests minor 9): the
		// start and callback paths ARE registered, but only for their contract
		// methods, so the wrong method must be 405 Method Not Allowed.
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/v1/auth/oidc/start"},
			{http.MethodPost, "/v1/auth/oidc/callback"},
		} {
			recorder := doJSON(t, routes, route.method, route.path, "{}", nil)
			if recorder.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s status = %d, want 405 (path registered for its contract method only)", route.method, route.path, recorder.Code)
			}
			if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
				t.Errorf("%s %s issued cookies; method-rejected routes must not create sessions", route.method, route.path)
			}
		}
		// The two contract routes exist with their contract methods.
		query, _ := f.startFlow(t, "")
		if query.Get("state") == "" {
			t.Error("POST /v1/auth/oidc/start did not produce a flow")
		}
		recorder := f.callback(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"x"}})
		if recorder.Code == http.StatusNotFound || recorder.Code == http.StatusMethodNotAllowed {
			t.Errorf("GET /v1/auth/oidc/callback is absent, want the contract route")
		}
	})
}

// TestOIDCBeginLoginInputValidation proves the service-layer input bounds:
// over-long login hints and unsafe return targets are rejected before any
// flow state is stored.
func TestOIDCBeginLoginInputValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		ctx := context.Background()
		if _, err := f.service.BeginOIDCLogin(ctx, strings.Repeat("x", maxOIDCLoginHintBytes+1), ""); !errors.Is(err, ErrOIDCInvalidRequest) {
			t.Errorf("over-long login hint error = %v, want ErrOIDCInvalidRequest", err)
		}
		for _, returnTo := range []string{"//evil.example", "https://evil.example", "/\\evil", "relative"} {
			if _, err := f.service.BeginOIDCLogin(ctx, "", returnTo); !errors.Is(err, ErrOIDCInvalidRequest) {
				t.Errorf("returnTo %q error = %v, want ErrOIDCInvalidRequest", returnTo, err)
			}
		}
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
			t.Fatalf("count flow states: %v", err)
		}
		if count != 0 {
			t.Errorf("invalid inputs stored %d flow states, want 0", count)
		}
	})
}

// TestValidOIDCReturnTo pins the return-target validator's accept and reject
// sets directly.
func TestValidOIDCReturnTo(t *testing.T) {
	t.Parallel()
	accepted := []string{"", "/", "/applications", "/applications?env=prod", "/a/b/c#frag"}
	for _, value := range accepted {
		if !validOIDCReturnTo(value) {
			t.Errorf("validOIDCReturnTo(%q) = false, want true", value)
		}
	}
	rejected := []string{
		"//evil.example", "///evil.example", "https://evil.example", "http://evil.example",
		"/\\evil.example", "\\evil", "javascript:alert(1)", "relative", "",
		"/" + strings.Repeat("a", maxOIDCReturnToBytes),
	}
	for _, value := range rejected {
		if value == "" {
			continue // empty is accepted (default applies)
		}
		if validOIDCReturnTo(value) {
			t.Errorf("validOIDCReturnTo(%q) = true, want false", value)
		}
	}
}
