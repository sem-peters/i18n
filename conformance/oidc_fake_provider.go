package conformance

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
	"sync"
	"testing"
	"time"
)

// fakeConformanceOIDCProvider is the fake OIDC provider the oidc security
// suite runs against (P1-004 Verify: "make security SUITE=oidc with a fake
// provider"). It serves discovery, JWKS, and a token endpoint that enforces
// the authorization-code + PKCE (S256) contract with confidential-client
// Basic authentication. The consent screen is simulated by authorizeCode,
// which records the challenge and nonce a real provider would bind at
// consent and returns a code for the callback leg.
//
// The provider clock is injectable (now) so token lifetimes agree with the
// leg's manual clock; negative cases mutate claims or swap the token signing
// key through the knobs.
type fakeConformanceOIDCProvider struct {
	t *testing.T

	server       *httptest.Server
	key          *rsa.PrivateKey
	kid          string
	issuer       string
	clientID     string
	clientSecret string
	redirectURI  string

	mu    sync.Mutex
	codes map[string]*conformanceFakeCode
	seq   int
	now   func() time.Time
	// knobs for negative cases
	tokenSigningKey *rsa.PrivateKey
	claimsMutator   func(claims map[string]any)
	tokenStatus     int
}

// conformanceFakeCode is one authorization code recorded at the simulated
// consent screen.
type conformanceFakeCode struct {
	challenge string
	nonce     string
	subject   string
	expiresAt time.Time
	used      bool
}

// newFakeConformanceOIDCProvider starts the fake provider; the issuer is the
// httptest server URL so discovery, JWKS, and token endpoints resolve against
// it.
func newFakeConformanceOIDCProvider(t *testing.T) *fakeConformanceOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate provider key: %v", err)
	}
	p := &fakeConformanceOIDCProvider{
		t:            t,
		key:          key,
		kid:          "conformance-key-1",
		clientID:     "i18n-server",
		clientSecret: "fake-client-secret",
		codes:        map[string]*conformanceFakeCode{},
		now:          time.Now,
	}
	p.redirectURI = "https://example.test/v1/auth/oidc/callback"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("GET /keys", p.handleJWKS)
	mux.HandleFunc("POST /token", p.handleToken)
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	p.issuer = p.server.URL
	return p
}

// otherKey returns a fresh RSA key for bad-signature cases: tokens signed
// with it do not verify against the published JWKS.
func (p *fakeConformanceOIDCProvider) otherKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	return key
}

// setTokenStatus forces the token endpoint to answer the given status (0
// restores normal behavior).
func (p *fakeConformanceOIDCProvider) setTokenStatus(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenStatus = status
}

func (p *fakeConformanceOIDCProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                p.issuer,
		"authorization_endpoint":                p.issuer + "/authorize",
		"token_endpoint":                        p.issuer + "/token",
		"jwks_uri":                              p.issuer + "/keys",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (p *fakeConformanceOIDCProvider) handleJWKS(w http.ResponseWriter, r *http.Request) {
	// The published key is always p.key; tokenSigningKey only affects what
	// signs tokens, which is how bad-signature cases are constructed.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []any{conformanceRSAJWK(&p.key.PublicKey, p.kid)},
	})
}

// conformanceRSAJWK renders an RSA public key as a JWK.
func conformanceRSAJWK(publicKey *rsa.PublicKey, kid string) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"kid": kid,
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(publicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(publicKey.E)).Bytes()),
	}
}

func (p *fakeConformanceOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.tokenStatus != 0 {
		status := p.tokenStatus
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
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
	raw, err := signConformanceRS256JWT(signingKey, p.kid, claims)
	if err != nil {
		p.t.Errorf("sign id token: %v", err)
		p.writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "fake-access-token",
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     raw,
	})
}

func (p *fakeConformanceOIDCProvider) writeOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": "fake provider rejection",
	})
}

// authorizeCode simulates the provider consent screen: it records a code
// bound to the presented challenge and nonce with a five-minute lifetime and
// returns the code.
func (p *fakeConformanceOIDCProvider) authorizeCode(challenge, nonce, subject string) string {
	p.t.Helper()
	return p.authorizeCodeWithExpiry(challenge, nonce, subject, p.now().Add(5*time.Minute))
}

// authorizeCodeWithExpiry records a code bound to an explicit challenge and
// expiry, which lets cases simulate intercepted or expired codes.
func (p *fakeConformanceOIDCProvider) authorizeCodeWithExpiry(challenge, nonce, subject string, expiresAt time.Time) string {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	code := fmt.Sprintf("conformance-code-%d", p.seq)
	p.codes[code] = &conformanceFakeCode{challenge: challenge, nonce: nonce, subject: subject, expiresAt: expiresAt}
	return code
}

// signConformanceRS256JWT renders and signs a compact RS256 JWT.
func signConformanceRS256JWT(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	headerJSON, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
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
