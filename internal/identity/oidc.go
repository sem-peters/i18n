package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// OIDC relying-party implementation (implementation plan P1-004; requirements
// AUTH-001, SEC-001; ADR-0018 section 5.1; contract operationIds oidcStart and
// oidcCallback).
//
// # Flow
//
// The browser authorization-code flow runs in two legs:
//
//  1. Service.BeginOIDCLogin generates 256-bit state and nonce values, derives
//     the PKCE verifier, stores only the SHA-256 hashes of state and nonce in
//     oidc_flow_states, and returns the provider authorization URL carrying
//     state, nonce, and the S256 code challenge.
//  2. Service.CompleteOIDCLogin consumes the flow state (single-use), exchanges
//     the authorization code at the token endpoint with the recomputed PKCE
//     verifier, verifies the ID token (signature, issuer, audience, expiry,
//     authorized party), compares the nonce hash, maps the (issuer, subject)
//     tuple to an existing user, and creates an opaque SPA session.
//
// # PKCE verifier derivation
//
// ADR-0018 section 5.1 requires state, nonce, and PKCE verifier values to be
// hashed at rest and never logged, and requires a 64-byte random verifier
// encoded as unpadded base64url. A stored hash cannot be reversed for the
// token request, so the verifier is never stored at all: it is derived
// deterministically as
//
//	verifier = base64url-nopad(HMAC-SHA512(pkceKey, label || state))
//
// where state is the fresh 256-bit random value and pkceKey is a server-held
// key injected at construction. The derivation output is 64 bytes (86
// unpadded base64url characters), indistinguishable from a random verifier.
// The callback leg recomputes the verifier from the presented state; an
// attacker who intercepts the redirect (code + state) cannot derive the
// verifier without the server key, which is exactly the interception PKCE
// exists to defeat. Only hash(state), hash(nonce), and the S256 challenge
// (which is safe to expose) ever persist or leave the server.
//
// # Identity mapping
//
// Identity is mapped by the (issuer, subject) tuple, never by email alone
// (ADR-0018 section 5.1). There is deliberately NO auto-provisioning: an
// unknown tuple fails closed with ErrOIDCIdentityNotLinked; links are created
// only through Service.LinkOIDCIdentity (bootstrap wiring is P1-005).
// Disabled users fail closed at login.
//
// # Scope boundaries
//
// This file deliberately does NOT implement CLI device/token/refresh/
// revocation endpoints (P2-001/P2-011), durable audit emission (P1-005), or
// user auto-provisioning (P1-005). The OIDC audit actions are contract-only:
// they fire through the AuditRecorder hook and the audit tables stay empty.

// OIDC flow constants fixed by ADR-0018 section 5.1. They are deliberately
// not configurable, mirroring the fixed receipt-validity convention.
const (
	// OIDCStateTTL is the lifetime of a pending authorization flow: state and
	// nonce are single-use and expire after 10 minutes.
	OIDCStateTTL = 10 * time.Minute
	// OIDCClockSkew is the maximum accepted clock skew when validating ID
	// token time claims (expiry, not-before): at most 60 seconds.
	OIDCClockSkew = 60 * time.Second
	// oidcVerifierBytes is the PKCE verifier size: 64 bytes, encoded as 86
	// unpadded base64url characters (ADR-0018 section 5.1).
	oidcVerifierBytes = 64
	// pkceDerivationLabel domains the HMAC derivation so the verifier key can
	// never be confused with another use of the same key material.
	pkceDerivationLabel = "i18n/oidc-pkce-verifier-v1\x00"

	// maxOIDCTokenResponseBytes bounds the token endpoint response body.
	maxOIDCTokenResponseBytes = 1 << 20
	// maxOIDCLoginHintBytes bounds the optional login_hint pass-through.
	maxOIDCLoginHintBytes = 256
	// maxOIDCReturnToBytes bounds the optional post-login redirect target.
	maxOIDCReturnToBytes = 2048
	// maxOIDCStateBytes and maxOIDCCodeBytes bound callback query values
	// before any hash or provider call.
	maxOIDCStateBytes = 128
	maxOIDCCodeBytes  = 1024

	// oidcPKCEKeyMinBytes is the minimum PKCE derivation key size: 256 bits,
	// matching the session-token entropy convention.
	oidcPKCEKeyMinBytes = 32

	// defaultOIDCHTTPClientTimeout bounds every provider HTTP call
	// (discovery, JWKS refetch, token exchange). go-oidc refetches JWKS with
	// a background context, so the http.Client Timeout is the bound that
	// actually applies there; without it a hung provider would hold callback
	// goroutines indefinitely.
	defaultOIDCHTTPClientTimeout = 15 * time.Second
)

// DefaultOIDCFlowStateJanitorInterval is the fixed interval between expired
// flow-state cleanups (F3). It is deliberately not configurable, mirroring
// the other fixed internal intervals; abandoned rows live at most
// OIDCStateTTL plus one interval.
const DefaultOIDCFlowStateJanitorInterval = 5 * time.Minute

// defaultOIDCHTTPClient is the provider HTTP client used when none is
// injected. The Timeout bounds the entire exchange including body reads.
var defaultOIDCHTTPClient = &http.Client{Timeout: defaultOIDCHTTPClientTimeout}

// OIDC sentinel errors. The HTTP layer maps them to stable contract codes;
// callers must be able to distinguish them with errors.Is.
var (
	// ErrOIDCNotConfigured reports an OIDC operation on a service built
	// without an OIDC client.
	ErrOIDCNotConfigured = errors.New("identity: oidc is not configured")
	// ErrOIDCInvalidRequest reports a malformed OIDC flow input (an
	// over-long login hint or an unsafe return target).
	ErrOIDCInvalidRequest = errors.New("identity: invalid oidc request")
	// ErrOIDCStateNotFound reports a callback state whose hash matches no
	// pending flow. Unknown, already-consumed, and malformed states collapse
	// into this error so the callback oracle reveals nothing.
	ErrOIDCStateNotFound = errors.New("identity: oidc state not found")
	// ErrOIDCStateExpired reports a callback state past the 10-minute flow
	// lifetime. The row is consumed when the expiry is detected.
	ErrOIDCStateExpired = errors.New("identity: oidc state expired")
	// ErrOIDCNonceMismatch reports an ID token whose nonce does not match the
	// flow-bound nonce hash (replay protection, ADR-0018 section 5.1).
	ErrOIDCNonceMismatch = errors.New("identity: oidc nonce mismatch")
	// ErrOIDCBindingMismatch reports a callback whose flow-binding cookie is
	// missing or does not match the hash stored with the flow row. This is
	// the login-CSRF defense (ADR-0027): a callback URL captured by an
	// attacker and replayed in another browser presents no valid binding.
	ErrOIDCBindingMismatch = errors.New("identity: oidc flow binding mismatch")
	// ErrOIDCTokenExchange reports a token endpoint rejection of the
	// authorization code (invalid_grant and other OAuth 4xx errors): the code
	// was expired, already used, or bound to a different client or verifier.
	ErrOIDCTokenExchange = errors.New("identity: oidc token exchange rejected")
	// ErrOIDCProviderUnavailable reports a network failure or 5xx from the
	// OIDC provider during the token exchange. It maps to a retryable 503
	// provider_unavailable, never to a credential failure.
	ErrOIDCProviderUnavailable = errors.New("identity: oidc provider unavailable")
	// ErrOIDCInvalidIDToken reports an ID token that fails validation:
	// signature, issuer, audience, expiry, not-before, or authorized party.
	ErrOIDCInvalidIDToken = errors.New("identity: oidc id token invalid")
	// ErrOIDCIdentityNotLinked reports an external identity with no link row.
	// No auto-provisioning exists: bootstrap and linking are P1-005 scope.
	ErrOIDCIdentityNotLinked = errors.New("identity: oidc identity is not linked to a user")
	// ErrOIDCIdentityConflict reports a link attempt for an (issuer, subject)
	// tuple already linked to a different user. Identities are never silently
	// re-pointed.
	ErrOIDCIdentityConflict = errors.New("identity: oidc identity is linked to a different user")
)

// OIDCConfig is the relying-party configuration for one provider
// (ADR-0018 section 5.1). ClientSecret is the confidential-client credential;
// it is never placed in the authorization URL, logs, or error messages.
type OIDCConfig struct {
	// Issuer is the provider issuer URL; discovery runs against
	// <issuer>/.well-known/openid-configuration and the discovered issuer
	// must match exactly.
	Issuer string
	// ClientID is the relying-party client ID registered at the provider.
	ClientID string
	// ClientSecret is the confidential-client secret used for token endpoint
	// authentication (RFC 6749 section 2.3.1 HTTP Basic).
	ClientSecret string
	// RedirectURI is the exact allowlisted callback URL registered at the
	// provider; it is sent verbatim in both the authorization request and the
	// token exchange.
	RedirectURI string
}

// VerifiedIdentity is the validated external identity extracted from an ID
// token. Only the mapping tuple (Issuer, Subject) and the nonce are consumed
// by the login flow; email and profile claims are deliberately not read
// because they are mutable provider metadata (ADR-0018 section 5.1).
type VerifiedIdentity struct {
	Issuer  string
	Subject string
	Nonce   string
	Expiry  time.Time
}

// OIDCClient is the OIDC relying party: discovery, authorization URL
// generation, token exchange, and ID token verification. Discovery runs once
// at construction (NewOIDCClient), so a misconfigured or unreachable provider
// fails before the listener opens. The zero value is not usable.
//
// The client is safe for concurrent use after construction: the go-oidc
// provider caches the remote key set, and every other field is immutable.
type OIDCClient struct {
	cfg        OIDCConfig
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier
	authURL    string
	tokenURL   string
	httpClient *http.Client
	pkceKey    []byte
	newToken   func() (string, error)
}

// OIDCClientOption customizes an OIDCClient.
type OIDCClientOption func(*OIDCClient)

// WithOIDCHTTPClient overrides the HTTP client used for discovery, JWKS
// fetches, and the token exchange. The default client carries a 15-second
// timeout; production wiring (cmd/server) injects an equivalent explicit
// client so the timeout is visible at the composition root (P1-004 review,
// F6).
func WithOIDCHTTPClient(client *http.Client) OIDCClientOption {
	return func(c *OIDCClient) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithOIDCPKCEKey sets the server-held key for the deterministic PKCE
// verifier derivation. It is required: without it no verifier can be derived
// and the flow cannot run. Production wiring generates an ephemeral random
// key per boot (durable key management arrives with P1-005); tests inject a
// fixed key.
func WithOIDCPKCEKey(key []byte) OIDCClientOption {
	return func(c *OIDCClient) {
		// Defensive copy: the caller must not be able to mutate the derivation
		// key after construction.
		c.pkceKey = append([]byte(nil), key...)
	}
}

// WithOIDCTokenGenerator overrides the state/nonce generator (tests). The
// default produces 256 CSPRNG bits as 43 unpadded base64url characters.
func WithOIDCTokenGenerator(newToken func() (string, error)) OIDCClientOption {
	return func(c *OIDCClient) {
		if newToken != nil {
			c.newToken = newToken
		}
	}
}

// NewOIDCClient validates cfg, runs provider discovery, and builds the ID
// token verifier. The pkceKey option is required. Discovery and verifier
// construction use the injected HTTP client when present.
func NewOIDCClient(ctx context.Context, cfg OIDCConfig, options ...OIDCClientOption) (*OIDCClient, error) {
	if strings.TrimSpace(cfg.Issuer) == "" {
		return nil, fmt.Errorf("identity: oidc issuer is required")
	}
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("identity: oidc client ID is required")
	}
	if cfg.ClientSecret == "" {
		return nil, fmt.Errorf("identity: oidc client secret is required (confidential client)")
	}
	if strings.TrimSpace(cfg.RedirectURI) == "" {
		return nil, fmt.Errorf("identity: oidc redirect URI is required")
	}
	c := &OIDCClient{cfg: cfg, httpClient: defaultOIDCHTTPClient, newToken: newRandomToken}
	for _, option := range options {
		option(c)
	}
	if len(c.pkceKey) < oidcPKCEKeyMinBytes {
		return nil, fmt.Errorf("identity: oidc PKCE derivation key must be at least %d bytes", oidcPKCEKeyMinBytes)
	}
	discoveryCtx := oidc.ClientContext(ctx, c.httpClient)
	provider, err := oidc.NewProvider(discoveryCtx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("identity: oidc discovery against %q: %w", cfg.Issuer, err)
	}
	// Expiry and not-before are validated by VerifyIDToken with the exact
	// ADR-0018 60-second skew, so the library's own expiry check (which has no
	// configurable leeway) is disabled here; signature, issuer, and audience
	// checks stay fully enabled.
	verifier := provider.Verifier(&oidc.Config{
		ClientID:        cfg.ClientID,
		SkipExpiryCheck: true,
	})
	endpoint := provider.Endpoint()
	c.provider = provider
	c.verifier = verifier
	c.authURL = endpoint.AuthURL
	c.tokenURL = endpoint.TokenURL
	if c.authURL == "" || c.tokenURL == "" {
		return nil, fmt.Errorf("identity: oidc provider %q advertises no authorization or token endpoint", cfg.Issuer)
	}
	return c, nil
}

// Issuer returns the configured issuer URL.
func (c *OIDCClient) Issuer() string { return c.cfg.Issuer }

// NewFlowParameters generates fresh state, nonce, and browser-binding values
// (256 CSPRNG bits each) plus the S256 PKCE challenge bound to the state. The
// raw verifier is not returned: the callback leg recomputes it with
// VerifierForState, so it never needs to be stored or logged. The binding
// value travels only in the flow-binding cookie set by the start leg; only
// its hash is stored with the flow row (ADR-0027).
func (c *OIDCClient) NewFlowParameters() (state, nonce, binding, challenge string, err error) {
	state, err = c.newToken()
	if err != nil {
		return "", "", "", "", fmt.Errorf("identity: generate oidc state: %w", err)
	}
	nonce, err = c.newToken()
	if err != nil {
		return "", "", "", "", fmt.Errorf("identity: generate oidc nonce: %w", err)
	}
	binding, err = c.newToken()
	if err != nil {
		return "", "", "", "", fmt.Errorf("identity: generate oidc flow binding: %w", err)
	}
	verifier := c.deriveVerifier(state)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return state, nonce, binding, challenge, nil
}

// VerifierForState recomputes the PKCE verifier for a presented callback
// state. It is deterministic: the same state always derives the same
// verifier, which is what lets the flow store only hashes at rest.
func (c *OIDCClient) VerifierForState(state string) string {
	return c.deriveVerifier(state)
}

// deriveVerifier computes the 64-byte PKCE verifier for state as unpadded
// base64url (86 characters): HMAC-SHA512 over the domain label and the state
// under the server-held key.
func (c *OIDCClient) deriveVerifier(state string) string {
	mac := hmac.New(sha512.New, c.pkceKey)
	mac.Write([]byte(pkceDerivationLabel))
	mac.Write([]byte(state))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// AuthorizationURL builds the provider authorization endpoint URL for one
// flow: response_type=code, the exact allowlisted client ID and redirect URI,
// scope=openid, the state and nonce, and the S256 PKCE challenge. loginHint,
// when non-empty, is passed through as the OIDC login_hint parameter.
func (c *OIDCClient) AuthorizationURL(state, nonce, challenge, loginHint string) (string, error) {
	u, err := url.Parse(c.authURL)
	if err != nil {
		return "", fmt.Errorf("identity: parse oidc authorization endpoint: %w", err)
	}
	query := u.Query()
	query.Set("response_type", "code")
	query.Set("client_id", c.cfg.ClientID)
	query.Set("redirect_uri", c.cfg.RedirectURI)
	query.Set("scope", "openid")
	query.Set("state", state)
	query.Set("nonce", nonce)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", "S256")
	if loginHint != "" {
		query.Set("login_hint", loginHint)
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// oidcTokenResponse is the token endpoint success shape. Only id_token is
// consumed; the access token is deliberately discarded (the SPA session is
// the only credential this flow issues, and no provider token is stored).
type oidcTokenResponse struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

// oidcTokenError is the OAuth token endpoint error shape (RFC 6749 section
// 5.2). The error code word is used for audit classification only; provider
// descriptions are never echoed to clients or logs.
type oidcTokenError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// Exchange performs the authorization-code token exchange at the provider's
// token endpoint: a form POST authenticated with the confidential-client
// HTTP Basic credentials (RFC 6749 section 2.3.1) carrying the code, the
// exact redirect URI, and the PKCE verifier. It returns the raw ID token.
//
// Outcomes: a provider 4xx (including invalid_grant for an expired, used, or
// verifier-mismatched code) returns ErrOIDCTokenExchange; a network failure
// or provider 5xx returns ErrOIDCProviderUnavailable; a malformed success
// response returns ErrOIDCInvalidIDToken.
func (c *OIDCClient) Exchange(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.cfg.RedirectURI},
		"client_id":     {c.cfg.ClientID},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("identity: build oidc token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// RFC 6749 section 2.3.1: the client ID and secret are form-encoded
	// before being placed in the Basic credentials.
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(c.cfg.ClientSecret))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrOIDCProviderUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCTokenResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("%w: read token response: %v", ErrOIDCProviderUnavailable, err)
	}
	if len(body) > maxOIDCTokenResponseBytes {
		return "", fmt.Errorf("%w: token response exceeds the size bound", ErrOIDCProviderUnavailable)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 500 {
			return "", fmt.Errorf("%w: token endpoint status %d", ErrOIDCProviderUnavailable, resp.StatusCode)
		}
		var oauthErr oidcTokenError
		_ = json.Unmarshal(body, &oauthErr)
		if oauthErr.Error != "" {
			return "", fmt.Errorf("%w: %s", ErrOIDCTokenExchange, oauthErr.Error)
		}
		return "", fmt.Errorf("%w: token endpoint status %d", ErrOIDCTokenExchange, resp.StatusCode)
	}
	var tokenResp oidcTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("%w: decode token response: %v", ErrOIDCInvalidIDToken, err)
	}
	if tokenResp.IDToken == "" {
		return "", fmt.Errorf("%w: token response carries no id_token", ErrOIDCInvalidIDToken)
	}
	return tokenResp.IDToken, nil
}

// idTokenTimeClaims carries the time and authorized-party claims VerifyIDToken
// validates itself with the exact ADR-0018 skew.
type idTokenTimeClaims struct {
	NotBefore       *int64 `json:"nbf"`
	AuthorizedParty string `json:"azp"`
}

// VerifyIDToken validates a raw ID token and returns the external identity.
// The go-oidc verifier checks the signature against the provider's JWKS, the
// exact issuer, and the audience (client ID); this method additionally
// enforces, with at most OIDCClockSkew (60 seconds) of accepted skew:
//
//   - expiry: now must not be after expiry + skew;
//   - not-before (when present): nbf must not be after now + skew;
//   - authorized party: an azp claim must equal the client ID, and a token
//     with multiple audiences must carry one (OIDC Core section 3.1.3.7).
//
// Any failure returns an ErrOIDCInvalidIDToken-wrapped error; the distinct
// causes stay visible to errors.Is only at this boundary and collapse into
// one 401 at the HTTP layer.
func (c *OIDCClient) VerifyIDToken(ctx context.Context, rawIDToken string, now time.Time) (VerifiedIdentity, error) {
	token, err := c.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%w: %v", ErrOIDCInvalidIDToken, err)
	}
	if token.Subject == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: empty subject", ErrOIDCInvalidIDToken)
	}
	if now.After(token.Expiry.Add(OIDCClockSkew)) {
		return VerifiedIdentity{}, fmt.Errorf("%w: expired at %s", ErrOIDCInvalidIDToken, token.Expiry.UTC().Format(time.RFC3339))
	}
	var claims idTokenTimeClaims
	if err := token.Claims(&claims); err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%w: decode claims: %v", ErrOIDCInvalidIDToken, err)
	}
	if claims.NotBefore != nil {
		nbf := time.Unix(*claims.NotBefore, 0)
		if nbf.After(now.Add(OIDCClockSkew)) {
			return VerifiedIdentity{}, fmt.Errorf("%w: not-before %s is in the future", ErrOIDCInvalidIDToken, nbf.UTC().Format(time.RFC3339))
		}
	}
	if claims.AuthorizedParty != "" && claims.AuthorizedParty != c.cfg.ClientID {
		return VerifiedIdentity{}, fmt.Errorf("%w: authorized party mismatch", ErrOIDCInvalidIDToken)
	}
	if len(token.Audience) > 1 && claims.AuthorizedParty == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: multiple audiences without an authorized party", ErrOIDCInvalidIDToken)
	}
	return VerifiedIdentity{
		Issuer:  token.Issuer,
		Subject: token.Subject,
		Nonce:   token.Nonce,
		Expiry:  token.Expiry,
	}, nil
}

// oidcFlowState is one consumed pending-authorization row. Only hashes were
// stored; the raw state, nonce, and binding value never persist.
type oidcFlowState struct {
	NonceHash   string
	BindingHash string
	ReturnTo    string
	ExpiresAt   time.Time
}

// OIDCStore persists OIDC relying-party state over the oidc_flow_states and
// oidc_identities tables. The zero value is not usable; construct one with
// NewOIDCStore.
type OIDCStore struct {
	db      DB
	backend contract.Backend
	now     func() time.Time
}

// OIDCStoreOption customizes an OIDCStore.
type OIDCStoreOption func(*OIDCStore)

// WithOIDCStoreClock overrides the time source (tests).
func WithOIDCStoreClock(now func() time.Time) OIDCStoreOption {
	return func(s *OIDCStore) { s.now = now }
}

// NewOIDCStore builds the OIDC store over db for backend.
func NewOIDCStore(db DB, backend contract.Backend, options ...OIDCStoreOption) *OIDCStore {
	s := &OIDCStore{db: db, backend: backend, now: realClock}
	for _, option := range options {
		option(s)
	}
	return s
}

// CreateFlowState stores one pending authorization flow. Only the SHA-256
// hashes of the raw state, nonce, and browser-binding value are persisted
// (ADR-0018 section 5.1, ADR-0027); returnTo is a validated same-origin
// relative path or empty.
func (s *OIDCStore) CreateFlowState(ctx context.Context, stateHash, nonceHash, bindingHash, returnTo string, expiresAt time.Time) error {
	now := s.now()
	insert := s.backend.Rebind(
		"INSERT INTO oidc_flow_states (state_hash, nonce_hash, browser_binding_hash, return_to, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)")
	var returnToValue any
	if returnTo != "" {
		returnToValue = returnTo
	}
	if _, err := s.db.ExecContext(ctx, insert, stateHash, nonceHash, bindingHash, returnToValue,
		formatTimestamp(now), formatTimestamp(expiresAt)); err != nil {
		return storageError("insert oidc flow state", err)
	}
	return nil
}

// ConsumeFlowState resolves and deletes one pending flow by state hash,
// enforcing single-use semantics: the row is deleted on every resolution, so
// a replayed callback state finds nothing. Outcomes:
//
//   - unknown or already-consumed state: ErrOIDCStateNotFound.
//   - expired state (now >= expires_at): the row is deleted and
//     ErrOIDCStateExpired is returned.
//
// The delete runs in the same transaction as the read; on PostgreSQL the row
// is locked FOR UPDATE so two concurrent callbacks cannot both consume one
// state (SQLite serializes writers at the database level). The expiry error
// is returned only after the transaction commits: returning it from inside
// the callback would roll back the delete and leave the expired state
// replayable.
func (s *OIDCStore) ConsumeFlowState(ctx context.Context, stateHash string) (oidcFlowState, error) {
	var flow oidcFlowState
	var expired bool
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		query := "SELECT nonce_hash, browser_binding_hash, return_to, expires_at FROM oidc_flow_states WHERE state_hash = ?"
		if s.backend == contract.BackendPostgreSQL {
			query += " FOR UPDATE"
		}
		var (
			nonceHash   string
			bindingHash string
			returnTo    sql.NullString
			expiresAt   string
		)
		err := tx.QueryRowContext(txCtx, s.backend.Rebind(query), stateHash).Scan(&nonceHash, &bindingHash, &returnTo, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOIDCStateNotFound
		}
		if err != nil {
			return err
		}
		expires, err := parseTimestamp(expiresAt)
		if err != nil {
			return fmt.Errorf("identity: parse oidc flow expires_at: %w", err)
		}
		// Consume unconditionally: single-use means the first presentation
		// burns the state, whether it succeeds or fails from here on.
		if _, err := tx.ExecContext(txCtx, s.backend.Rebind(
			"DELETE FROM oidc_flow_states WHERE state_hash = ?"), stateHash); err != nil {
			return err
		}
		if !s.now().Before(expires) {
			// Commit the delete and report the expiry after the transaction
			// (see the method comment): the callback must not return an error
			// here or the consume would roll back.
			expired = true
			return nil
		}
		flow = oidcFlowState{NonceHash: nonceHash, BindingHash: bindingHash, ReturnTo: returnTo.String, ExpiresAt: expires}
		return nil
	})
	if err != nil {
		return oidcFlowState{}, markStorage("consume oidc flow state", err)
	}
	if expired {
		return oidcFlowState{}, ErrOIDCStateExpired
	}
	return flow, nil
}

// LinkIdentity links an external (issuer, subject) tuple to an existing user.
// It reports whether this call created the link: re-linking the same tuple to
// the same user is an idempotent no-op (false, nil), and a tuple already
// linked to a different user fails closed with ErrOIDCIdentityConflict —
// identities are never silently re-pointed. The caller (Service) records the
// identity.oidc.linked contract event only when a link was actually created.
func (s *OIDCStore) LinkIdentity(ctx context.Context, issuer, subject, userID string) (bool, error) {
	if issuer == "" || subject == "" || userID == "" {
		return false, fmt.Errorf("identity: oidc link requires issuer, subject, and user ID")
	}
	// At most two attempts: the second covers the rare case where the racing
	// winner rolled back, freeing the tuple again.
	for attempt := 0; attempt < 2; attempt++ {
		created, race, err := s.linkIdentityOnce(ctx, issuer, subject, userID)
		if !race {
			return created, err
		}
		// The INSERT lost a unique-index race. Postgres aborts the whole
		// transaction on a unique violation (SQLSTATE 25P02 poisons every
		// later command), so the classification re-read cannot run inside
		// it; linkIdentityOnce rolled back and signaled the race instead.
		// The winner has committed by the time the violation surfaces
		// (Postgres blocks the loser on the index until the winner
		// commits), so a fresh read outside any transaction sees the row.
		var existingUserID string
		query := s.backend.Rebind("SELECT user_id FROM oidc_identities WHERE issuer = ? AND subject = ?")
		err = s.db.QueryRowContext(ctx, query, issuer, subject).Scan(&existingUserID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The winner rolled back; the tuple is free. Retry the link.
			continue
		case err != nil:
			return false, markStorage("link oidc identity", err)
		case existingUserID != userID:
			return false, ErrOIDCIdentityConflict
		default:
			// The winner linked the same user: an idempotent re-link.
			return false, nil
		}
	}
	return false, markStorage("link oidc identity", errOIDCLinkRace)
}

// errOIDCLinkRace signals from inside the link transaction that the INSERT
// lost a unique-index race and the classification re-read must run after
// rollback, outside the (Postgres-aborted) transaction.
var errOIDCLinkRace = errors.New("identity: oidc link unique-index race")

// linkIdentityOnce runs one link attempt in a single transaction. The
// race return reports that the INSERT hit a unique violation; the caller
// classifies it outside the transaction.
func (s *OIDCStore) linkIdentityOnce(ctx context.Context, issuer, subject, userID string) (created, race bool, err error) {
	now := s.now()
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		query := "SELECT user_id FROM oidc_identities WHERE issuer = ? AND subject = ?"
		if s.backend == contract.BackendPostgreSQL {
			query += " FOR UPDATE"
		}
		var existingUserID string
		err := tx.QueryRowContext(txCtx, s.backend.Rebind(query), issuer, subject).Scan(&existingUserID)
		switch {
		case err == nil:
			if existingUserID != userID {
				return ErrOIDCIdentityConflict
			}
			return nil // idempotent re-link
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		insert := s.backend.Rebind(
			"INSERT INTO oidc_identities (issuer, subject, user_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insert, issuer, subject, userID,
			formatTimestamp(now), formatTimestamp(now)); err != nil {
			if isUniqueViolation(err) {
				// A concurrent link won the race for this tuple; signal the
				// caller to re-read and classify after this transaction rolls
				// back (Postgres aborts it on the violation).
				race = true
				return errOIDCLinkRace
			}
			return err
		}
		created = true
		return nil
	})
	if errors.Is(err, errOIDCLinkRace) {
		return false, true, nil
	}
	if err != nil {
		return false, false, markStorage("link oidc identity", err)
	}
	return created, false, nil
}

// UserByIdentity returns the user linked to the (issuer, subject) tuple. An
// unlinked tuple returns ErrOIDCIdentityNotLinked; the login flow fails closed
// on it because no auto-provisioning exists (P1-005 owns bootstrap).
func (s *OIDCStore) UserByIdentity(ctx context.Context, issuer, subject string) (User, error) {
	query := s.backend.Rebind(`SELECT u.id, u.email, u.display_name, u.is_instance_administrator, u.disabled, u.created_at, u.updated_at
		FROM oidc_identities i JOIN users u ON u.id = i.user_id
		WHERE i.issuer = ? AND i.subject = ?`)
	row := s.db.QueryRowContext(ctx, query, issuer, subject)
	user, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrOIDCIdentityNotLinked
	}
	if err != nil {
		return User{}, storageError("read user by oidc identity", err)
	}
	return user, nil
}

// OIDCLoginResult is a successful OIDC login: the mapped user, the fresh
// session, the raw session ID for the cookie, and the validated post-login
// redirect target (empty selects the default).
type OIDCLoginResult struct {
	User         User
	Session      Session
	RawSessionID string
	ReturnTo     string
}

// OIDCBeginResult is the output of one started flow: the provider
// authorization URL for the redirect and the raw browser-binding value the
// HTTP layer places in the short-lived flow-binding cookie. The binding
// value is returned exactly once; only its hash is stored (ADR-0027).
type OIDCBeginResult struct {
	AuthorizationURL string
	BindingValue     string
	// BindingMaxAge is the cookie lifetime in seconds, matching OIDCStateTTL.
	BindingMaxAge int
}

// BeginOIDCLogin starts one browser authorization-code flow: it generates
// fresh state, nonce, browser-binding, and PKCE material, stores only their
// hashes with the 10-minute flow expiry, and returns the provider
// authorization URL plus the raw binding value for the flow cookie.
// loginHint and returnTo are optional validated inputs (empty selects the
// defaults).
//
// Contract audit points: none on start (no identity is known yet); failures
// surface at the callback as identity.oidc.login.failed.
func (s *Service) BeginOIDCLogin(ctx context.Context, loginHint, returnTo string) (OIDCBeginResult, error) {
	if s.oidc == nil {
		return OIDCBeginResult{}, ErrOIDCNotConfigured
	}
	if len(loginHint) > maxOIDCLoginHintBytes {
		return OIDCBeginResult{}, fmt.Errorf("%w: login hint exceeds %d bytes", ErrOIDCInvalidRequest, maxOIDCLoginHintBytes)
	}
	if !validOIDCReturnTo(returnTo) {
		return OIDCBeginResult{}, fmt.Errorf("%w: invalid return target", ErrOIDCInvalidRequest)
	}
	state, nonce, binding, challenge, err := s.oidc.NewFlowParameters()
	if err != nil {
		return OIDCBeginResult{}, err
	}
	expiresAt := s.now().Add(OIDCStateTTL)
	if err := s.oidcStore.CreateFlowState(ctx, hashToken(state), hashToken(nonce), hashToken(binding), returnTo, expiresAt); err != nil {
		return OIDCBeginResult{}, err
	}
	authorizationURL, err := s.oidc.AuthorizationURL(state, nonce, challenge, loginHint)
	if err != nil {
		return OIDCBeginResult{}, err
	}
	return OIDCBeginResult{
		AuthorizationURL: authorizationURL,
		BindingValue:     binding,
		BindingMaxAge:    int(OIDCStateTTL / time.Second),
	}, nil
}

// CompleteOIDCLogin finishes one browser authorization-code flow from the
// callback parameters. It consumes the single-use flow state, verifies the
// browser-binding value in constant time (the login-CSRF defense, ADR-0027),
// exchanges the code with the recomputed PKCE verifier, verifies the ID
// token, checks the nonce hash in constant time, maps the (issuer, subject)
// tuple to an existing user, and creates an opaque SPA session.
//
// Every credential-facing failure path records the identity.oidc.login.failed
// contract event with a distinct non-secret reason; the HTTP boundary
// collapses those failures into one indistinguishable 401. Infrastructure
// failures (storage, session creation) propagate marked with
// ErrStorageUnavailable and are NOT recorded as login failures — they are not
// credential outcomes. Success records identity.oidc.login.succeeded. Durable
// emission is P1-005 scope.
func (s *Service) CompleteOIDCLogin(ctx context.Context, state, code, bindingValue string) (OIDCLoginResult, error) {
	if s.oidc == nil {
		return OIDCLoginResult{}, ErrOIDCNotConfigured
	}
	// failUserID and failIssuer carry the identity knowledge gathered so far
	// into the failure audit event; they stay empty until the corresponding
	// leg succeeds.
	var failUserID, failIssuer string
	fail := func(reason string, err error) (OIDCLoginResult, error) {
		s.recordOIDCLogin(ctx, false, failUserID, "", reason, failIssuer)
		return OIDCLoginResult{}, err
	}
	flow, err := s.oidcStore.ConsumeFlowState(ctx, hashToken(state))
	if errors.Is(err, ErrOIDCStateNotFound) {
		return fail("state_mismatch", err)
	}
	if errors.Is(err, ErrOIDCStateExpired) {
		return fail("state_expired", err)
	}
	if err != nil {
		return OIDCLoginResult{}, err
	}
	// Login-CSRF defense (ADR-0027): the callback must present the same
	// browser-binding value the start leg set in the flow cookie. The check
	// runs before any provider call so a replayed callback URL costs nothing
	// upstream. A missing cookie hashes to the empty-string hash, which never
	// matches a stored binding hash.
	if subtle.ConstantTimeCompare([]byte(hashToken(bindingValue)), []byte(flow.BindingHash)) != 1 {
		return fail("binding_mismatch", ErrOIDCBindingMismatch)
	}
	rawIDToken, err := s.oidc.Exchange(ctx, code, s.oidc.VerifierForState(state))
	if errors.Is(err, ErrOIDCTokenExchange) {
		return fail("token_exchange_rejected", err)
	}
	if errors.Is(err, ErrOIDCProviderUnavailable) {
		return fail("provider_unavailable", err)
	}
	if errors.Is(err, ErrOIDCInvalidIDToken) {
		// A malformed token-endpoint success body (undecodable JSON or a
		// missing id_token) is an ID-token validation failure, not a code
		// rejection.
		return fail("id_token_invalid", err)
	}
	if err != nil {
		return fail("token_exchange_rejected", err)
	}
	verified, err := s.oidc.VerifyIDToken(ctx, rawIDToken, s.now())
	if err != nil {
		return fail("id_token_invalid", err)
	}
	failIssuer = verified.Issuer
	if subtle.ConstantTimeCompare([]byte(hashToken(verified.Nonce)), []byte(flow.NonceHash)) != 1 {
		return fail("nonce_mismatch", ErrOIDCNonceMismatch)
	}
	user, err := s.oidcStore.UserByIdentity(ctx, verified.Issuer, verified.Subject)
	if errors.Is(err, ErrOIDCIdentityNotLinked) {
		return fail("identity_not_linked", err)
	}
	if err != nil {
		return OIDCLoginResult{}, err
	}
	failUserID = user.ID
	if user.Disabled {
		return fail("user_disabled", ErrUserDisabled)
	}
	session, rawID, err := s.sessions.Create(ctx, user.ID)
	if err != nil {
		return OIDCLoginResult{}, err
	}
	s.recordOIDCLogin(ctx, true, user.ID, session.FamilyID, "", verified.Issuer)
	return OIDCLoginResult{
		User:         user,
		Session:      session,
		RawSessionID: rawID,
		ReturnTo:     flow.ReturnTo,
	}, nil
}

// LinkOIDCIdentity links an external (issuer, subject) tuple to an existing
// user and records the identity.oidc.linked contract event when a link was
// actually created. It is the primitive P1-005 bootstrap uses to attach the
// bootstrapped administrator's external identity; no public route exposes it
// in P1-004. An unknown user returns ErrUserNotFound; a tuple already linked
// to a different user returns ErrOIDCIdentityConflict.
func (s *Service) LinkOIDCIdentity(ctx context.Context, issuer, subject, userID string) error {
	if s.oidc == nil {
		return ErrOIDCNotConfigured
	}
	if _, err := s.users.ByID(ctx, userID); err != nil {
		return err
	}
	created, err := s.oidcStore.LinkIdentity(ctx, issuer, subject, userID)
	if err != nil {
		return err
	}
	if created {
		s.audit.RecordAudit(ctx, AuditEvent{
			Action:      ActionOIDCLinked,
			ActorUserID: userID,
			Metadata:    map[string]string{"issuer": issuer, "subject": subject},
		})
	}
	return nil
}

// DeleteExpiredFlowStates removes every flow row whose expiry has passed
// (now >= expires_at) and returns the number of rows deleted. It is the
// janitor's work horse (F3): abandoned flows are otherwise deleted only when
// presented, so without periodic cleanup the table grows without bound. The
// expires_at index keeps the delete cheap.
func (s *OIDCStore) DeleteExpiredFlowStates(ctx context.Context, now time.Time) (int64, error) {
	// Expiry is compared in Go, never in SQL. expires_at is TEXT in
	// RFC3339Nano, whose variable-width fractional seconds make
	// lexicographic order differ from chronological order within one
	// second: "...00Z" (no fraction) sorts AFTER "...00.5Z" because 'Z' >
	// '.', so a SQL `expires_at <= ?` delete can remove live rows up to a
	// second early or miss expired ones (P1-004 review round 3, F2). The
	// SQL pre-filter uses a bound one second in the future, a guaranteed
	// superset of the expired rows: any row expiring at or before now
	// falls in an earlier second than the bound, and across different
	// seconds RFC3339Nano UTC strings sort chronologically. The exact
	// comparison then runs on the parsed timestamps and deletes go by
	// primary key, so mixed stored formats compare correctly too.
	rows, err := s.db.QueryContext(ctx, s.backend.Rebind(
		"SELECT state_hash, expires_at FROM oidc_flow_states WHERE expires_at <= ?"),
		formatTimestamp(now.Add(time.Second)))
	if err != nil {
		return 0, storageError("select expired oidc flow states", err)
	}
	defer rows.Close()
	var expired []string
	for rows.Next() {
		var stateHash, expiresAt string
		if err := rows.Scan(&stateHash, &expiresAt); err != nil {
			return 0, storageError("scan oidc flow state", err)
		}
		expires, err := parseTimestamp(expiresAt)
		if err != nil {
			return 0, storageError("parse oidc flow expires_at", err)
		}
		if !now.Before(expires) {
			expired = append(expired, stateHash)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, storageError("read oidc flow states", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}
	var deleted int64
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		for _, stateHash := range expired {
			result, err := tx.ExecContext(txCtx, s.backend.Rebind(
				"DELETE FROM oidc_flow_states WHERE state_hash = ?"), stateHash)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			deleted += n
		}
		return nil
	})
	if err != nil {
		return 0, storageError("delete expired oidc flow states", err)
	}
	return deleted, nil
}

// RunOIDCFlowStateJanitor periodically deletes expired flow rows until ctx is
// canceled. It runs one cleanup immediately (boot time) and then on every
// interval tick. It is a no-op when OIDC is not configured. Cleanup failures
// are reported through onError (nil drops them) and never stop the loop: a
// transient database error must not permanently disable hygiene. The interval
// uses the real clock while expiry is evaluated with the service clock, so
// tests drive expiry with the manual clock and ticks with a short real
// interval.
func (s *Service) RunOIDCFlowStateJanitor(ctx context.Context, interval time.Duration, onError func(error)) {
	if s.oidcStore == nil || interval <= 0 {
		return
	}
	run := func() {
		if _, err := s.oidcStore.DeleteExpiredFlowStates(ctx, s.now()); err != nil && onError != nil {
			onError(err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// RecordOIDCProviderError handles a provider error redirect (the provider
// sent the browser back with an error parameter, for example after the user
// denied consent): it burns the presented flow state so it cannot be
// replayed, records the identity.oidc.login.failed contract event, and
// returns the audit reason. The provider's error description is deliberately
// never accepted here — it is not echoed to clients or logs. The HTTP layer
// maps the returned reason to the response status.
func (s *Service) RecordOIDCProviderError(ctx context.Context, state, providerError string) string {
	reason := "provider_error"
	if providerError == "access_denied" {
		reason = "provider_access_denied"
	}
	if s.oidc != nil && state != "" && len(state) <= maxOIDCStateBytes {
		// Best-effort burn: an unknown state is already harmless.
		_, _ = s.oidcStore.ConsumeFlowState(ctx, hashToken(state))
	}
	s.recordOIDCLogin(ctx, false, "", "", reason, "")
	return reason
}

// recordOIDCLogin emits the OIDC login audit contract event with non-secret
// metadata only: never the code, state, nonce, verifier, or any token. ctx is
// the login call's context; the recorder bounds its work by it.
func (s *Service) recordOIDCLogin(ctx context.Context, succeeded bool, userID, familyID, reason, issuer string) {
	action := ActionOIDCLoginFailed
	if succeeded {
		action = ActionOIDCLoginSucceeded
	}
	metadata := map[string]string{"method": "oidc"}
	if reason != "" {
		metadata["reason"] = reason
	}
	if issuer != "" {
		metadata["issuer"] = issuer
	}
	s.audit.RecordAudit(ctx, AuditEvent{
		Action:        action,
		ActorUserID:   userID,
		SessionFamily: familyID,
		Metadata:      metadata,
	})
}

// validOIDCReturnTo reports whether returnTo is an acceptable post-login
// redirect target: empty (the caller default applies) or a same-origin
// absolute path. Scheme-relative (//host), backslash, scheme, host, and
// userinfo forms are rejected so the callback can never become an open
// redirect.
func validOIDCReturnTo(returnTo string) bool {
	if returnTo == "" {
		return true
	}
	if len(returnTo) > maxOIDCReturnToBytes {
		return false
	}
	if !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		return false
	}
	if strings.Contains(returnTo, "\\") {
		return false
	}
	parsed, err := url.Parse(returnTo)
	if err != nil {
		return false
	}
	return parsed.Scheme == "" && parsed.Host == "" && parsed.User == nil && !parsed.IsAbs()
}
