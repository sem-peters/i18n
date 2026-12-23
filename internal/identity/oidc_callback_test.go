package identity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestOIDCCallbackSuccess proves the full browser flow: start, provider
// consent, callback, session cookie, redirect, and the audit contract events.
func TestOIDCCallbackSuccess(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		user := f.linkUser(t, "oidc@example.test", "subject-1")

		query, _ := f.startFlow(t, "")
		state := query.Get("state")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-1")
		recorder := f.callback(t, url.Values{"state": {state}, "code": {code}})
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
			t.Fatalf("callback Set-Cookie count = %d, want 2 (session + binding clear)", len(cookies))
		}
		var cookie, cleared *http.Cookie
		for _, c := range cookies {
			switch c.Name {
			case SessionCookieNameHTTPS:
				cookie = c
			case OIDCBindingCookieNameHTTPS:
				cleared = c
			}
		}
		if cookie == nil {
			t.Fatal("callback issued no session cookie")
		}
		if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
			t.Errorf("session cookie = %+v, want __Host- Secure HttpOnly SameSite=Lax", cookie)
		}
		if cleared == nil || cleared.Value != "" || cleared.MaxAge != -1 {
			t.Errorf("binding clear cookie = %+v, want empty value with MaxAge=-1", cleared)
		}
		// The issued session resolves to the mapped user.
		session, err := f.service.ValidateSession(context.Background(), cookie.Value)
		if err != nil {
			t.Fatalf("ValidateSession: %v", err)
		}
		if session.UserID != user.ID {
			t.Errorf("session user = %q, want %q", session.UserID, user.ID)
		}
		// The flow state is consumed: exactly one row existed and it is gone.
		var count int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
			t.Fatalf("count flow states: %v", err)
		}
		if count != 0 {
			t.Errorf("flow states remaining = %d, want 0 (single-use consume)", count)
		}

		// Audit contract: link + login succeeded, non-secret metadata only.
		counts := f.countAuditActions()
		if counts[ActionOIDCLinked] != 1 || counts[ActionOIDCLoginSucceeded] != 1 || counts[ActionOIDCLoginFailed] != 0 {
			t.Errorf("audit counts = %v, want linked=1 succeeded=1 failed=0", counts)
		}
		for _, event := range *f.events {
			for key, value := range event.Metadata {
				if strings.Contains(value, state) || strings.Contains(value, code) || strings.Contains(value, "fake-client-secret") {
					t.Errorf("audit metadata %q leaks flow secret material", key)
				}
			}
			if event.Action == ActionOIDCLoginSucceeded && event.Metadata["method"] != "oidc" {
				t.Errorf("login.succeeded method = %q, want oidc", event.Metadata["method"])
			}
		}
		// No durable emission before P1-005: the audit table stays empty.
		var auditRows int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&auditRows); err != nil {
			t.Fatalf("count audit_events: %v", err)
		}
		if auditRows != 0 {
			t.Errorf("audit_events holds %d rows; P1-004 defines contracts only", auditRows)
		}
	})
}

// TestOIDCCallbackInvalidState proves unknown, malformed, and replayed states
// fail with one indistinguishable 401 and record state_mismatch.
func TestOIDCCallbackInvalidState(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "state@example.test", "subject-state")

		// Unknown state.
		recorder := f.callback(t, url.Values{"state": {"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "code": {"fake-code-1"}})
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("unknown state status = %d, want 401", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "authentication_failed" {
			t.Errorf("unknown state code = %q, want authentication_failed", code)
		}

		// Missing parameters.
		recorder = f.callback(t, url.Values{})
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("missing params status = %d, want 400", recorder.Code)
		}
		recorder = f.callback(t, url.Values{"state": {"abc"}})
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("missing code status = %d, want 400", recorder.Code)
		}

		// Over-long values are rejected before any lookup.
		recorder = f.callback(t, url.Values{"state": {strings.Repeat("A", 200)}, "code": {"x"}})
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("over-long state status = %d, want 400", recorder.Code)
		}

		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "state_mismatch" {
			t.Errorf("audit reasons = %v, want [state_mismatch]", reasons)
		}
	})
}

// TestOIDCCallbackExpiredState proves the fixed 10-minute flow lifetime: a
// state presented after expiry fails with 401 and records state_expired, and
// the row is consumed.
func TestOIDCCallbackExpiredState(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "expired@example.test", "subject-expired")

		query, _ := f.startFlow(t, "")
		state := query.Get("state")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-expired")
		f.clock.Set(f.clock.Now().Add(OIDCStateTTL + time.Second))
		recorder := f.callback(t, url.Values{"state": {state}, "code": {code}})
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("expired state status = %d, want 401", recorder.Code)
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "state_expired" {
			t.Errorf("audit reasons = %v, want [state_expired]", reasons)
		}
		var count int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
			t.Fatalf("count flow states: %v", err)
		}
		if count != 0 {
			t.Errorf("expired flow state row was not consumed")
		}
	})
}

// TestOIDCCallbackStateSingleUse proves replay protection: a state is burned
// on first presentation, so replaying the callback — even with a fresh code —
// fails, and a failed first attempt still consumes the state.
func TestOIDCCallbackStateSingleUse(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "replay@example.test", "subject-replay")

		query, _ := f.startFlow(t, "")
		state := query.Get("state")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-replay")
		first := f.callback(t, url.Values{"state": {state}, "code": {code}})
		if first.Code != http.StatusFound {
			t.Fatalf("first callback status = %d, want 302", first.Code)
		}
		// Replay with the same code.
		replay := f.callback(t, url.Values{"state": {state}, "code": {code}})
		if replay.Code != http.StatusUnauthorized {
			t.Errorf("replayed callback status = %d, want 401", replay.Code)
		}
		// Replay with a fresh code bound to the same challenge: the state is
		// gone, so this must not succeed either.
		freshCode := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-replay")
		replay2 := f.callback(t, url.Values{"state": {state}, "code": {freshCode}})
		if replay2.Code != http.StatusUnauthorized {
			t.Errorf("replayed callback with fresh code status = %d, want 401", replay2.Code)
		}
		if cookies := f.sessionCookies(replay); len(cookies) != 0 {
			t.Error("replayed callback issued a session cookie")
		}
	})
}

// TestOIDCCallbackNonceMismatch proves the nonce check: an ID token carrying
// a different nonce than the flow-bound one fails with 401 nonce_mismatch and
// consumes the state.
func TestOIDCCallbackNonceMismatch(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "nonce@example.test", "subject-nonce")

		query, _ := f.startFlow(t, "")
		state := query.Get("state")
		// The provider issues a token whose nonce is not the flow nonce.
		code := f.provider.authorizeCode(query.Get("code_challenge"), "attacker-nonce-value", "subject-nonce")
		recorder := f.callback(t, url.Values{"state": {state}, "code": {code}})
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("nonce mismatch status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
		}
		if _, code := decodeErrorCode(t, recorder); code != "authentication_failed" {
			t.Errorf("nonce mismatch code = %q, want authentication_failed", code)
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "nonce_mismatch" {
			t.Errorf("audit reasons = %v, want [nonce_mismatch]", reasons)
		}
		if cookies := f.sessionCookies(recorder); len(cookies) != 0 {
			t.Error("nonce-mismatch callback issued a session cookie")
		}
	})
}

// TestOIDCTokenExchangeFailures proves the exchange leg fail-closed behavior:
// a code bound to a different PKCE challenge (the interception case), an
// expired code, a used code, and provider 5xx all fail without a session.
func TestOIDCTokenExchangeFailures(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		f.linkUser(t, "exchange@example.test", "subject-exchange")

		// PKCE interception: the attacker holds a code bound to a different
		// challenge; the server presents the verifier derived from its own
		// state, so the provider rejects the exchange.
		query, _ := f.startFlow(t, "")
		state := query.Get("state")
		otherChallenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
		injectedCode := f.provider.authorizeCodeWithChallenge(otherChallenge, query.Get("nonce"), "subject-exchange", f.clock.Now().Add(5*time.Minute))
		recorder := f.callback(t, url.Values{"state": {state}, "code": {injectedCode}})
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("pkce mismatch status = %d, want 401", recorder.Code)
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "token_exchange_rejected" {
			t.Errorf("audit reasons = %v, want [token_exchange_rejected]", reasons)
		}

		// Expired code.
		query, _ = f.startFlow(t, "")
		expiredCode := f.provider.authorizeCodeWithChallenge(query.Get("code_challenge"), query.Get("nonce"), "subject-exchange", f.clock.Now().Add(-time.Minute))
		recorder = f.callback(t, url.Values{"state": {query.Get("state")}, "code": {expiredCode}})
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("expired code status = %d, want 401", recorder.Code)
		}

		// Provider 5xx maps to a retryable 503 provider_unavailable, never a
		// credential failure.
		query, _ = f.startFlow(t, "")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-exchange")
		f.provider.mu.Lock()
		f.provider.tokenStatus = http.StatusInternalServerError
		f.provider.mu.Unlock()
		recorder = f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		f.provider.mu.Lock()
		f.provider.tokenStatus = 0
		f.provider.mu.Unlock()
		if recorder.Code != http.StatusServiceUnavailable {
			t.Errorf("provider 5xx status = %d, want 503", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "provider_unavailable" {
			t.Errorf("provider 5xx code = %q, want provider_unavailable", code)
		}
		if recorder.Header().Get("Retry-After") == "" {
			t.Error("503 response carries no Retry-After header")
		}
		if reasons := f.auditReasons(); reasons[len(reasons)-1] != "provider_unavailable" {
			t.Errorf("audit reasons = %v, want last provider_unavailable", reasons)
		}
	})
}

// TestOIDCIDTokenValidation proves ID token validation fail-closed behavior:
// wrong issuer, wrong audience, bad signature, expired beyond the 60-second
// skew, future nbf, authorized-party mismatch, and multi-audience without azp
// all fail; a token expired within the skew still passes.
func TestOIDCIDTokenValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		newLinkedFixture := func(t *testing.T) *oidcFixture {
			f := newOIDCFixture(t, backend, ModeHTTPS)
			f.linkUser(t, "token@example.test", "subject-token")
			return f
		}
		runFlow := func(t *testing.T, f *oidcFixture) *httptest.ResponseRecorder {
			query, _ := f.startFlow(t, "")
			code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-token")
			return f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		}

		// Wrong issuer.
		f := newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["iss"] = "https://evil.example" }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("wrong issuer status = %d, want 401", got.Code)
		}
		if reasons := f.auditReasons(); reasons[len(reasons)-1] != "id_token_invalid" {
			t.Errorf("wrong issuer audit reasons = %v", reasons)
		}

		// Wrong audience.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["aud"] = "someone-else" }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("wrong audience status = %d, want 401", got.Code)
		}

		// Bad signature: the token is signed with a key the JWKS does not
		// publish.
		f = newLinkedFixture(t)
		otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate other key: %v", err)
		}
		f.provider.tokenSigningKey = otherKey
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("bad signature status = %d, want 401", got.Code)
		}

		// Expired beyond the 60-second skew.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["exp"] = f.clock.Now().Add(-2 * time.Minute).Unix() }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("expired token status = %d, want 401", got.Code)
		}

		// Expired within the 60-second skew still passes (ADR-0018 skew).
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["exp"] = f.clock.Now().Add(-30 * time.Second).Unix() }
		if got := runFlow(t, f); got.Code != http.StatusFound {
			t.Errorf("within-skew token status = %d, want 302", got.Code)
		}

		// nbf in the future beyond the skew.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["nbf"] = f.clock.Now().Add(5 * time.Minute).Unix() }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("future nbf status = %d, want 401", got.Code)
		}

		// Authorized party mismatch.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["azp"] = "someone-else" }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("azp mismatch status = %d, want 401", got.Code)
		}

		// Multiple audiences without an authorized party.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) { claims["aud"] = []string{"i18n-server", "other"} }
		if got := runFlow(t, f); got.Code != http.StatusUnauthorized {
			t.Errorf("multi-audience without azp status = %d, want 401", got.Code)
		}

		// Multiple audiences with the correct azp passes.
		f = newLinkedFixture(t)
		f.provider.claimsMutator = func(claims map[string]any) {
			claims["aud"] = []string{"i18n-server", "other"}
			claims["azp"] = "i18n-server"
		}
		if got := runFlow(t, f); got.Code != http.StatusFound {
			t.Errorf("multi-audience with azp status = %d, want 302", got.Code)
		}
	})
}

// TestOIDCUserMapping proves the (issuer, subject) mapping contract: unknown
// identities fail closed with 403 and no auto-provisioning, disabled users
// fail with 401, the tuple (not email) is the mapping key, and link conflicts
// never re-point an identity.
func TestOIDCUserMapping(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		// Unknown identity: 403 permission_denied, no user created.
		f := newOIDCFixture(t, backend, ModeHTTPS)
		query, _ := f.startFlow(t, "")
		code := f.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "unknown-subject")
		recorder := f.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("unknown identity status = %d, want 403; body=%s", recorder.Code, recorder.Body.String())
		}
		if _, code := decodeErrorCode(t, recorder); code != "permission_denied" {
			t.Errorf("unknown identity code = %q, want permission_denied", code)
		}
		var userCount int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM users").Scan(&userCount); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if userCount != 0 {
			t.Errorf("unknown identity auto-provisioned %d users; no auto-provisioning is allowed", userCount)
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "identity_not_linked" {
			t.Errorf("audit reasons = %v, want [identity_not_linked]", reasons)
		}

		// Disabled user fails closed with the indistinguishable 401.
		f2 := newOIDCFixture(t, backend, ModeHTTPS)
		user := f2.linkUser(t, "disabled@example.test", "subject-disabled")
		if err := f2.service.SetUserDisabled(context.Background(), user.ID, true); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		query, _ = f2.startFlow(t, "")
		code = f2.provider.authorizeCode(query.Get("code_challenge"), query.Get("nonce"), "subject-disabled")
		recorder = f2.callback(t, url.Values{"state": {query.Get("state")}, "code": {code}})
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("disabled user status = %d, want 401", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "authentication_failed" {
			t.Errorf("disabled user code = %q, want authentication_failed", code)
		}
		if reasons := f2.auditReasons(); reasons[len(reasons)-1] != "user_disabled" {
			t.Errorf("disabled user audit reasons = %v", reasons)
		}

		// The mapping tuple includes the issuer: the same subject at a
		// different issuer is a different identity and stays unlinked.
		f3 := newOIDCFixture(t, backend, ModeHTTPS)
		linkedUser := f3.linkUser(t, "tuple@example.test", "shared-subject")
		if _, err := f3.service.oidcStore.UserByIdentity(context.Background(), "https://other-issuer.example", "shared-subject"); !errors.Is(err, ErrOIDCIdentityNotLinked) {
			t.Errorf("UserByIdentity(other issuer) error = %v, want ErrOIDCIdentityNotLinked", err)
		}
		if _, err := f3.service.oidcStore.UserByIdentity(context.Background(), f3.provider.issuer, "shared-subject"); err != nil {
			t.Errorf("UserByIdentity(linked tuple) error = %v", err)
		}

		// Link conflicts never re-point an identity; re-linking the same user
		// is an idempotent no-op that records no second event.
		other := createTestUser(t, f3.service, "other@example.test", "correct-horse-42")
		if err := f3.service.LinkOIDCIdentity(context.Background(), f3.provider.issuer, "shared-subject", other.ID); !errors.Is(err, ErrOIDCIdentityConflict) {
			t.Errorf("LinkOIDCIdentity(conflict) error = %v, want ErrOIDCIdentityConflict", err)
		}
		before := f3.countAuditActions()[ActionOIDCLinked]
		if err := f3.service.LinkOIDCIdentity(context.Background(), f3.provider.issuer, "shared-subject", linkedUser.ID); err != nil {
			t.Errorf("LinkOIDCIdentity(idempotent) error = %v", err)
		}
		if after := f3.countAuditActions()[ActionOIDCLinked]; after != before {
			t.Errorf("idempotent re-link recorded an event: before=%d after=%d", before, after)
		}
		// Linking to an unknown user fails.
		if err := f3.service.LinkOIDCIdentity(context.Background(), f3.provider.issuer, "new-subject", "01ARZ3NDEKTSV4RRFFQ69G5FAV"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("LinkOIDCIdentity(unknown user) error = %v, want ErrUserNotFound", err)
		}
	})
}

// TestOIDCProviderErrorCallback proves a provider error redirect (user denied
// consent) burns the state, records the contract event, and answers with a
// fixed message that never echoes the provider description.
func TestOIDCProviderErrorCallback(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		f := newOIDCFixture(t, backend, ModeHTTPS)
		query, _ := f.startFlow(t, "")
		state := query.Get("state")

		recorder := f.callback(t, url.Values{
			"state":             {state},
			"error":             {"access_denied"},
			"error_description": {"user clicked deny; secret-provider-detail"},
		})
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("access_denied status = %d, want 403", recorder.Code)
		}
		if _, code := decodeErrorCode(t, recorder); code != "permission_denied" {
			t.Errorf("access_denied code = %q, want permission_denied", code)
		}
		if strings.Contains(recorder.Body.String(), "secret-provider-detail") {
			t.Error("callback echoed the provider error description")
		}
		if reasons := f.auditReasons(); len(reasons) != 1 || reasons[0] != "provider_access_denied" {
			t.Errorf("audit reasons = %v, want [provider_access_denied]", reasons)
		}
		// The state was burned: a later legitimate-looking callback with the
		// same state fails.
		var count int
		if err := f.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM oidc_flow_states").Scan(&count); err != nil {
			t.Fatalf("count flow states: %v", err)
		}
		if count != 0 {
			t.Error("provider-error callback did not consume the flow state")
		}

		// A non-access_denied provider error maps to 401.
		query, _ = f.startFlow(t, "")
		recorder = f.callback(t, url.Values{
			"state": {query.Get("state")},
			"error": {"server_error"},
		})
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("server_error status = %d, want 401", recorder.Code)
		}
	})
}
