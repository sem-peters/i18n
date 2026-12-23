package identity

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOIDCProvider is a minimal in-process OpenID Connect provider for
// tests: discovery, JWKS, and a token endpoint that enforces the
// authorization-code + PKCE (S256) contract. The authorization endpoint is
// simulated by authorizeCode, which records the challenge and nonce the way
// a real provider would at the consent screen and returns a code the test
// passes to the callback leg.
//
// The provider signs ID tokens with RS256 using a generated key; negative
// tests mutate claims or swap the signing key through the exported knobs.
type fakeOIDCProvider struct {
	t *testing.T

	server       *httptest.Server
	key          *rsa.PrivateKey
	kid          string
	issuer       string
	clientID     string
	clientSecret string
	redirectURI  string

	mu    sync.Mutex
	codes map[string]*fakeCode
	seq   int
	// now is the provider clock; tests bind it to the manual clock so token
	// lifetimes and the service clock agree. Defaults to time.Now.
	now func() time.Time
	// knobs for negative tests
	tokenSigningKey *rsa.PrivateKey // signs tokens when non-nil; the JWKS keeps serving key
	claimsMutator   func(claims map[string]any)
	tokenStatus     int            // when non-zero, the token endpoint answers this status
	discoveryDoc    map[string]any // overrides the discovery document when non-nil
	// tokenRequests counts token-endpoint hits; tests assert the flow-binding
	// check runs before any code exchange (ADR-0027).
	tokenRequests int
	// tokenBodyOverride, when non-empty, is written verbatim as the token
	// endpoint's 200 response body instead of the normal token JSON
	// (malformed-success-body tests).
	tokenBodyOverride string
}

// fakeCode is one authorization code recorded at the simulated consent
// screen.
type fakeCode struct {
	challenge string
	nonce     string
	subject   string
	expiresAt time.Time
	used      bool
}

// newFakeOIDCProvider starts the fake provider and returns it. The issuer is
// the httptest server URL, so discovery, JWKS, and token endpoints all resolve
// against it.
func newFakeOIDCProvider(t *testing.T) *fakeOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate provider key: %v", err)
	}
	p := &fakeOIDCProvider{
		t:            t,
		key:          key,
		kid:          "fake-key-1",
		clientID:     "i18n-server",
		clientSecret: "fake-client-secret",
		codes:        map[string]*fakeCode{},
		now:          time.Now,
	}
	p.redirectURI = "https://" + testHost + "/v1/auth/oidc/callback"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("GET /keys", p.handleJWKS)
	mux.HandleFunc("POST /token", p.handleToken)
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	p.issuer = p.server.URL
	return p
}

// handleDiscovery serves the provider metadata. The issuer matches the
// server URL exactly, as go-oidc requires.
func (p *fakeOIDCProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	doc := map[string]any{
		"issuer":                                p.issuer,
		"authorization_endpoint":                p.issuer + "/authorize",
		"token_endpoint":                        p.issuer + "/token",
		"jwks_uri":                              p.issuer + "/keys",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	}
	p.mu.Lock()
	if p.discoveryDoc != nil {
		doc = p.discoveryDoc
	}
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

// handleJWKS serves the public RSA key as a JWK set.
func (p *fakeOIDCProvider) handleJWKS(w http.ResponseWriter, r *http.Request) {
	// The published key is always p.key; tokenSigningKey only affects what
	// signs tokens, which is how a bad-signature test is constructed.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []any{rsaJWK(&p.key.PublicKey, p.kid)},
	})
}

// rsaJWK renders an RSA public key as a JWK (base64url modulus and exponent).
func rsaJWK(publicKey *rsa.PublicKey, kid string) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"kid": kid,
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(publicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(publicKey.E)).Bytes()),
	}
}

// handleToken enforces the token endpoint contract: confidential-client Basic
// authentication, an known unexpired unused code, and the S256 PKCE verifier
// check. It answers with a signed ID token carrying the code-bound nonce.
func (p *fakeOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.tokenRequests++
	if p.tokenStatus != 0 {
		status := p.tokenStatus
		p.mu.Unlock()
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "server_error"})
		return
	}
	p.mu.Unlock()

	if err := r.ParseForm(); err != nil {
		p.writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	clientID, clientSecret, ok := r.BasicAuth()
	if !ok || clientID != p.clientID || clientSecret != p.clientSecret {
		p.writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if r.Form.Get("grant_type") != "authorization_code" {
		p.writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	if r.Form.Get("redirect_uri") != p.redirectURI {
		p.writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	code := r.Form.Get("code")
	p.mu.Lock()
	record, found := p.codes[code]
	now := p.now()
	p.mu.Unlock()
	if !found || record.used || now.After(record.expiresAt) {
		p.writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	// RFC 7636 section 4.6: BASE64URL(SHA256(ASCII(code_verifier))) must equal
	// the stored challenge.
	sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != record.challenge {
		p.writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.mu.Lock()
	record.used = true
	p.mu.Unlock()

	claims := map[string]any{
		"iss":   p.issuer,
		"sub":   record.subject,
		"aud":   p.clientID,
		"exp":   now.Add(5 * time.Minute).Unix(),
		"iat":   now.Unix(),
		"nonce": record.nonce,
	}
	p.mu.Lock()
	mutator := p.claimsMutator
	signingKey := p.key
	if p.tokenSigningKey != nil {
		signingKey = p.tokenSigningKey
	}
	p.mu.Unlock()
	if mutator != nil {
		mutator(claims)
	}
	raw, err := signRS256JWT(signingKey, p.kid, claims)
	if err != nil {
		p.t.Errorf("sign id token: %v", err)
		p.writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	p.mu.Lock()
	override := p.tokenBodyOverride
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if override != "" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(override))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "fake-access-token",
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     raw,
	})
}

// writeOAuthError answers with the RFC 6749 section 5.2 error shape.
func (p *fakeOIDCProvider) writeOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": "fake provider rejection",
	})
}

// tokenRequestCount returns how many times the token endpoint was hit.
func (p *fakeOIDCProvider) tokenRequestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tokenRequests
}

// authorizeCode simulates the provider consent screen: it records a code bound
// to the presented challenge and nonce and returns the code. subject is the
// external identity the provider authenticated.
func (p *fakeOIDCProvider) authorizeCode(challenge, nonce, subject string) string {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	code := fmt.Sprintf("fake-code-%d", p.seq)
	p.codes[code] = &fakeCode{
		challenge: challenge,
		nonce:     nonce,
		subject:   subject,
		expiresAt: p.now().Add(5 * time.Minute),
	}
	return code
}

// authorizeCodeWithChallenge records a code bound to an explicit challenge,
// which lets tests simulate a code injected against a different flow (the
// PKCE interception case).
func (p *fakeOIDCProvider) authorizeCodeWithChallenge(challenge, nonce, subject string, expiresAt time.Time) string {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	code := fmt.Sprintf("fake-code-%d", p.seq)
	p.codes[code] = &fakeCode{challenge: challenge, nonce: nonce, subject: subject, expiresAt: expiresAt}
	return code
}

// signRS256JWT renders and signs a compact RS256 JWT with the given claims.
func signRS256JWT(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// parseAuthorizationURL extracts the query parameters of a 302 Location.
func parseAuthorizationURL(t *testing.T, location string) url.Values {
	t.Helper()
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location %q: %v", location, err)
	}
	return parsed.Query()
}

// requireStringQuery fails the test when the query parameter is absent.
func requireStringQuery(t *testing.T, query url.Values, name string) string {
	t.Helper()
	value := query.Get(name)
	if value == "" {
		t.Fatalf("authorization URL query missing %q: %v", name, query)
	}
	return value
}

// stripSchemeHost returns the path+query of an absolute URL for assertions.
func stripSchemeHost(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse URL %q: %v", raw, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		t.Fatalf("URL %q is not absolute", raw)
	}
	return strings.TrimPrefix(raw, parsed.Scheme+"://"+parsed.Host)
}
