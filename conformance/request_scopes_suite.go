package conformance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/storage"
)

// RequestScopesSuite is the executable mapping for
// `make security SUITE=request_scopes` (implementation plan P2-005, REQ
// AUTH-009, API-001). It runs the P2-005 fail-closed request-scope
// middleware — the reqscope Authenticator (subject construction from the
// P1-003 session cookie and the P2-004 API-key bearer credential, with the
// SEC-003 transport-mode table) and the reqscope Enforcer (fail-closed
// direct requests, compound diff/copy/auto-translate gates, instance-scoped
// gates, filtered collection listings, single-resource lookups under the
// consistent optional 404 anti-enumeration policy, and uniform
// application-existence shaping) — over a demo HTTP API mounted the way the
// P2-009/P2-014 handlers will mount it (ADR-0035 sections 4-5), against the
// real production migrations, real credentials, real grants, and the real
// P2-001 engine on every selected backend leg.
//
// The suite proves the P2-005 done-when criteria:
//   - mixed-scope direct requests fail WHOLLY (403 when any requested
//     resource exceeds the caller's grants; nothing is narrowed or partially
//     applied);
//   - collection listings contain only authorized items;
//   - the optional 404 anti-enumeration behavior is consistent (unauthorized
//     single-resource lookups and application existence return one
//     indistinguishable 404 resource_not_found).
//
// It also establishes the ADR-0033 authn-gating invariant for API-key
// subjects (an api-key subject is constructed only after domain
// authentication, which enforces the key lifecycle) and resolves the ADR-0030
// round-1 quality-m2 deferral (application-existence disclosure before
// authorization). Round-1 review findings F1-F4 added the per-route-shape
// anti-enumeration boundary cases, the compound/instance/collection gate
// cases, the real-stack session-failure cases, and the cached/uncached
// engine variants (see request_scopes_round1_suite.go).
func RequestScopesSuite() Suite {
	return Suite{
		Name:           "request_scopes",
		MigrationTable: "request_scopes_migrations",
		Migrations: []storage.Migration{
			{
				Version: 1,
				Name:    "create_request_scopes_write_markers",
				Statements: []string{`CREATE TABLE request_scopes_write_markers (
					id TEXT PRIMARY KEY,
					application_id TEXT NOT NULL,
					environment TEXT NOT NULL,
					namespace TEXT NOT NULL
				)`},
			},
		},
		Cases: []Case{
			{Name: "session_subject_construction", Requirements: []string{"AUTH-009", "API-001"}, Run: requestScopesSessionSubject},
			{Name: "api_key_subject_construction", Requirements: []string{"AUTH-009", "AUTH-008"}, Run: requestScopesAPIKeySubject},
			{Name: "api_key_credential_failures_indistinguishable", Requirements: []string{"AUTH-008", "AUTH-009"}, Run: requestScopesAPIKeyFailuresIndistinguishable},
			{Name: "api_key_authn_gating_and_state_enforcement", Requirements: []string{"AUTH-008", "AUTH-009"}, Run: requestScopesAPIKeyAuthnGating},
			{Name: "mixed_scope_direct_read_fails_wholly", Requirements: []string{"AUTH-009"}, Run: requestScopesMixedDirectRead},
			{Name: "mixed_scope_direct_write_not_partially_applied", Requirements: []string{"AUTH-009"}, Run: requestScopesMixedDirectWrite},
			{Name: "list_filters_authorized_items", Requirements: []string{"AUTH-009"}, Run: requestScopesListFilters},
			{Name: "single_lookup_anti_enumeration_consistent", Requirements: []string{"AUTH-009"}, Run: requestScopesSingleAntiEnumeration},
			{Name: "application_existence_shaping", Requirements: []string{"AUTH-009"}, Run: requestScopesApplicationExistenceShaping},
			{Name: "api_key_cross_application_denied", Requirements: []string{"AUTH-009", "AUTH-007"}, Run: requestScopesAPIKeyCrossApplication},
			{Name: "transport_mode_matrix", Requirements: []string{"SEC-003", "AUTH-009"}, Run: requestScopesTransportModeMatrix},
			{Name: "instance_administrator_full_access", Requirements: []string{"AUTH-010", "AUTH-009"}, Run: requestScopesInstanceAdministrator},
			// Round-1 review additions (F1-F4 and test minors).
			{Name: "list_route_anti_enumeration_uniform", Requirements: []string{"AUTH-009"}, Run: requestScopesListRouteAntiEnumeration},
			{Name: "direct_route_residual_pinned", Requirements: []string{"AUTH-009"}, Run: requestScopesDirectRouteResidual},
			{Name: "compound_action_gates", Requirements: []string{"AUTH-009", "AUTH-003"}, Run: requestScopesCompoundActionGates},
			{Name: "instance_and_collection_gates", Requirements: []string{"AUTH-009", "AUTH-010"}, Run: requestScopesInstanceAndCollectionGates},
			{Name: "session_credential_failures_indistinguishable", Requirements: []string{"AUTH-009", "AUTH-001"}, Run: requestScopesSessionFailuresIndistinguishable},
			{Name: "cached_engine_warm_invalidation_enforced", Requirements: []string{"AUTH-009", "AUTH-008"}, Run: requestScopesCachedWarmInvalidation},
			{Name: "cached_uncached_decision_consistency", Requirements: []string{"AUTH-009"}, Run: requestScopesCachedUncachedConsistency},
		},
	}
}

// sessionCookie builds the loopback-mode session cookie for one raw session
// ID.
func sessionCookie(rawID string) *http.Cookie {
	return &http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawID}
}

// bearerHeader builds the Authorization header value for one raw API-key
// secret.
func bearerHeader(rawSecret string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + rawSecret}
}

// requestScopesSessionSubject proves subject construction from the P1-003
// session cookie: a valid session reaches the handler as a user subject, a
// missing credential is 401 authentication_required, and an unknown session
// is 401 authentication_failed.
func requestScopesSessionSubject(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	// Valid session: the list route runs and returns the authorized item.
	recorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(rawSession))
	if recorder.Code != http.StatusOK {
		t.Fatalf("authenticated list status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var listing struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(listing.Namespaces) != 1 || listing.Namespaces[0] != "ns1" {
		t.Fatalf("listing = %v, want [ns1]", listing.Namespaces)
	}

	// No credential: 401 authentication_required.
	recorder = doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil)
	requireScopeError(t, recorder, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired)

	// Unknown session cookie: 401 authentication_failed.
	recorder = doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil,
		sessionCookie("not-a-real-session"))
	requireScopeError(t, recorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)
}

// requestScopesAPIKeySubject proves subject construction from the API-key
// bearer credential: a valid key reaches the handler as an api-key subject
// and an unknown secret is 401 authentication_failed.
func requestScopesAPIKeySubject(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	keyID, secret := fixture.createAPIKey(t, application.ID, "deploy")
	fixture.grantAPIKey(t, application.ID, keyID, domain.Scope("ns:env1:ns1:content.read"))
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	recorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(secret))
	if recorder.Code != http.StatusOK {
		t.Fatalf("api-key list status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var listing struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(listing.Namespaces) != 1 || listing.Namespaces[0] != "ns1" {
		t.Fatalf("listing = %v, want [ns1]", listing.Namespaces)
	}

	// Unknown secret: 401 authentication_failed.
	recorder = doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "",
		bearerHeader(domain.APIKeySecretPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"))
	requireScopeError(t, recorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)
}

// requestScopesAPIKeyFailuresIndistinguishable proves the anti-enumeration
// credential contract: an unknown secret, a revoked key, a disabled key, and
// an expired key all produce one indistinguishable 401 authentication_failed
// response (same status, code, and message).
func requestScopesAPIKeyFailuresIndistinguishable(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	bg := context.Background()

	// Unknown secret.
	unknownRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "",
		bearerHeader(domain.APIKeySecretPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"))
	unknownMessage := requireScopeError(t, unknownRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Revoked key.
	revokedID, revokedSecret := fixture.createAPIKey(t, application.ID, "revoked")
	if err := fixture.apiKeys.Revoke(bg, application.ID, revokedID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	revokedRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(revokedSecret))
	revokedMessage := requireScopeError(t, revokedRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Disabled key.
	disabledID, disabledSecret := fixture.createAPIKey(t, application.ID, "disabled")
	if err := fixture.apiKeys.Disable(bg, application.ID, disabledID); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	disabledRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(disabledSecret))
	disabledMessage := requireScopeError(t, disabledRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Expired key: expiry lies one hour before the leg's manual clock.
	expiredID, expiredSecret := fixture.createAPIKey(t, application.ID, "expired")
	if _, err := ctx.DB.ExecContext(bg, ctx.Rebind(
		"UPDATE application_api_keys SET expires_at = ? WHERE application_id = ? AND id = ?"),
		ctx.Clock.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), application.ID, expiredID); err != nil {
		t.Fatalf("set expiry: %v", err)
	}
	expiredRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(expiredSecret))
	expiredMessage := requireScopeError(t, expiredRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	for name, message := range map[string]string{
		"revoked": revokedMessage, "disabled": disabledMessage, "expired": expiredMessage,
	} {
		if message != unknownMessage {
			t.Errorf("%s key message %q differs from the unknown-secret message %q; credential failures must be indistinguishable",
				name, message, unknownMessage)
		}
	}
}

// requestScopesAPIKeyAuthnGating proves the ADR-0033 authn-gating invariant
// and the P2-004 R2 state enforcement at both layers: a revoked key that
// still holds grant rows never reaches the handler (the middleware refuses
// it at authentication), and even a manually constructed api-key subject for
// that key is default-denied by the engine's state-filtering effective-scopes
// read (defense in depth).
func requestScopesAPIKeyAuthnGating(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	keyID, secret := fixture.createAPIKey(t, application.ID, "deploy")
	// The grant SURVIVES revocation: only the key state changes.
	fixture.grantAPIKey(t, application.ID, keyID, domain.Scope("content.read"))
	bg := context.Background()
	if err := fixture.apiKeys.Revoke(bg, application.ID, keyID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	// Layer 1 (middleware): the revoked key is refused at authentication;
	// the handler never runs.
	recorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(secret))
	requireScopeError(t, recorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Layer 2 (engine, defense in depth): even if an api-key subject for the
	// revoked key were constructed manually, the P2-004 state-filtering read
	// returns zero effective scopes and the engine default-denies.
	decision, err := fixture.engine.Authorize(bg, authz.Request{
		Subject:       authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID},
		Action:        authz.ActionContentRead,
		ApplicationID: application.ID,
		Environment:   "env1",
		Namespace:     "ns1",
	})
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if decision.Allowed {
		t.Fatal("engine allowed a revoked API-key subject; the state-filtering read must default-deny")
	}
}

// requestScopesMixedDirectRead proves AUTH-009 for direct fetches: a
// mixed-scope direct read fails WHOLLY with 403 scope_exceeded (never
// silently narrowed to the covered subset), a fully covered read succeeds,
// and a wholly uncovered read is 403 permission_denied.
func requestScopesMixedDirectRead(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	cookie := sessionCookie(rawSession)

	// Mixed scope: ns1 covered, ns2 not — the WHOLE request fails with
	// 403 scope_exceeded.
	recorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1","ns2"]}`, nil, cookie)
	requireScopeError(t, recorder, http.StatusForbidden, reqscope.CodeScopeExceeded)

	// Fully covered: the same caller reads ns1 alone.
	recorder = doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("covered direct read status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Wholly uncovered: ns2 alone is 403 permission_denied.
	recorder = doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns2"]}`, nil, cookie)
	requireScopeError(t, recorder, http.StatusForbidden, reqscope.CodePermissionDenied)
}

// requestScopesMixedDirectWrite proves AUTH-009 for direct writes: a
// mixed-scope atomic write fails wholly and NOTHING is partially applied
// (the marker table stays empty), while a fully covered write applies
// completely.
func requestScopesMixedDirectWrite(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.write"))
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	cookie := sessionCookie(rawSession)

	// Mixed-scope write: ns1 covered, ns2 not — 403 scope_exceeded and the
	// marker table MUST stay empty (no partial application).
	recorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-write",
		`{"environment":"env1","namespaces":["ns1","ns2"]}`, nil, cookie)
	requireScopeError(t, recorder, http.StatusForbidden, reqscope.CodeScopeExceeded)
	if rows := fixture.markerRows(t, ctx); rows != 0 {
		t.Fatalf("mixed-scope write left %d marker rows; a denied direct write must apply nothing", rows)
	}

	// Fully covered write: applies completely.
	recorder = doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-write",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("covered direct write status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if rows := fixture.markerRows(t, ctx); rows != 1 {
		t.Fatalf("covered direct write left %d marker rows, want 1", rows)
	}
}

// requestScopesListFilters proves AUTH-009 for collection listings (policy
// OFF): the listing contains only the authorized items — unauthorized
// namespaces are absent (not an error), a caller with no grants receives an
// empty list, and an application-scope grant receives every item.
func requestScopesListFilters(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	fixture.addNamespace(t, application.ID, "ns3")
	viewer := fixture.createUser(t, "viewer@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, viewer.ID, domain.Scope("ns:env1:ns1:content.read"))
	fixture.grant(t, application.ID, viewer.ID, domain.Scope("ns:env1:ns3:content.read"))
	fixture.createUser(t, "stranger@example.test", "correct-horse-battery-staple")
	owner := fixture.createUser(t, "owner@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, owner.ID, domain.ScopeContentRead)
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	list := func(rawSession string) []string {
		t.Helper()
		recorder := doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(rawSession))
		if recorder.Code != http.StatusOK {
			t.Fatalf("list status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		var listing struct {
			Namespaces []string `json:"namespaces"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
			t.Fatalf("decode listing: %v", err)
		}
		return listing.Namespaces
	}

	// Partial grants: exactly the authorized subset, in store order.
	viewerSession := fixture.login(t, "viewer@example.test", "correct-horse-battery-staple")
	if got := list(viewerSession); len(got) != 2 || got[0] != "ns1" || got[1] != "ns3" {
		t.Fatalf("viewer listing = %v, want [ns1 ns3]", got)
	}
	// No grants: an empty (non-null) list, still 200 — listings filter, they
	// do not fail (policy OFF; the policy-ON behavior is pinned by
	// list_route_anti_enumeration_uniform).
	strangerSession := fixture.login(t, "stranger@example.test", "correct-horse-battery-staple")
	if got := list(strangerSession); len(got) != 0 {
		t.Fatalf("stranger listing = %v, want empty", got)
	}
	// Application-scope grant: every item.
	ownerSession := fixture.login(t, "owner@example.test", "correct-horse-battery-staple")
	if got := list(ownerSession); len(got) != 3 {
		t.Fatalf("owner listing = %v, want all three namespaces", got)
	}
}

// requestScopesSingleAntiEnumeration proves the consistent optional 404
// anti-enumeration behavior for single-resource lookups: with the policy
// enabled, an unauthorized lookup returns 404 resource_not_found whether the
// namespace exists or not (identical status, code, and message), an
// authorized lookup of a missing namespace returns the same 404 envelope
// after the gate, and an authorized lookup of an existing namespace
// succeeds; with the policy disabled, a denial is a plain 403
// permission_denied.
func requestScopesSingleAntiEnumeration(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	cookie := sessionCookie(rawSession)

	// Policy ENABLED.
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true)

	// The grant covers ns1 only; ns2 exists but is not granted.
	fixture.addNamespace(t, application.ID, "ns2")

	// Unauthorized lookup of an EXISTING namespace.
	deniedExisting := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces/ns2", "", nil, cookie)
	deniedExistingMessage := requireScopeError(t, deniedExisting, http.StatusNotFound, reqscope.CodeResourceNotFound)

	// Unauthorized lookup of a MISSING namespace: identical response.
	deniedMissing := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces/ns-missing", "", nil, cookie)
	deniedMissingMessage := requireScopeError(t, deniedMissing, http.StatusNotFound, reqscope.CodeResourceNotFound)
	if deniedExistingMessage != deniedMissingMessage {
		t.Fatalf("unauthorized-existing message %q differs from unauthorized-missing message %q; the anti-enumeration responses must be indistinguishable",
			deniedExistingMessage, deniedMissingMessage)
	}

	// Authorized lookup of an existing namespace: 200.
	authorizedExisting := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces/ns1", "", nil, cookie)
	if authorizedExisting.Code != http.StatusOK {
		t.Fatalf("authorized existing lookup status = %d, want 200 (body %s)", authorizedExisting.Code, authorizedExisting.Body.String())
	}

	// Authorized lookup of a MISSING namespace: an application-scope grant
	// covers the name, the gate passes, and the post-gate existence miss uses
	// the same fixed 404 envelope.
	owner := fixture.createUser(t, "owner@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, owner.ID, domain.ScopeContentRead)
	ownerSession := fixture.login(t, "owner@example.test", "correct-horse-battery-staple")
	postGateMiss := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces/ns-missing", "", nil, sessionCookie(ownerSession))
	postGateMessage := requireScopeError(t, postGateMiss, http.StatusNotFound, reqscope.CodeResourceNotFound)
	if postGateMessage != deniedExistingMessage {
		t.Fatalf("post-gate existence miss message %q differs from the gate denial message %q", postGateMessage, deniedExistingMessage)
	}

	// Policy DISABLED: the same denial is a plain 403 permission_denied.
	plainHandler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	plain := doScopeRequest(t, plainHandler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces/ns2", "", nil, cookie)
	requireScopeError(t, plain, http.StatusForbidden, reqscope.CodePermissionDenied)
}

// requestScopesApplicationExistenceShaping proves the ADR-0030 round-1
// quality-m2 resolution: with the anti-enumeration policy enabled, an
// unknown application slug and an existing-but-unauthorized application
// produce one indistinguishable 404 resource_not_found from the
// application-level gate; with the policy disabled they remain distinct
// (404 versus 403) — the status quo the deferral flagged.
func requestScopesApplicationExistenceShaping(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	// No application.manage grant: the user is unauthorized for the settings
	// route on the EXISTING application.
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	cookie := sessionCookie(rawSession)

	// Policy ENABLED: unknown slug and existing-but-unauthorized slug are
	// indistinguishable.
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true)
	unknown := doScopeRequest(t, handler, http.MethodGet, "/v1/applications/no-such-app/settings", "", nil, cookie)
	unknownMessage := requireScopeError(t, unknown, http.StatusNotFound, reqscope.CodeResourceNotFound)
	existing := doScopeRequest(t, handler, http.MethodGet, "/v1/applications/acme/settings", "", nil, cookie)
	existingMessage := requireScopeError(t, existing, http.StatusNotFound, reqscope.CodeResourceNotFound)
	if unknownMessage != existingMessage {
		t.Fatalf("unknown-application message %q differs from unauthorized-application message %q; the existence disclosure is not closed",
			unknownMessage, existingMessage)
	}

	// Policy DISABLED: the status quo ante — unknown is 404, unauthorized is
	// 403 (the disclosure ADR-0030 quality-m2 flagged).
	plainHandler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	plainUnknown := doScopeRequest(t, plainHandler, http.MethodGet, "/v1/applications/no-such-app/settings", "", nil, cookie)
	requireScopeError(t, plainUnknown, http.StatusNotFound, reqscope.CodeResourceNotFound)
	plainExisting := doScopeRequest(t, plainHandler, http.MethodGet, "/v1/applications/acme/settings", "", nil, cookie)
	requireScopeError(t, plainExisting, http.StatusForbidden, reqscope.CodePermissionDenied)

	// An authorized application manager reaches the settings route in both
	// modes.
	manager := fixture.createUser(t, "manager@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, manager.ID, domain.ScopeApplicationManage)
	managerSession := fixture.login(t, "manager@example.test", "correct-horse-battery-staple")
	for name, h := range map[string]http.Handler{"enabled": handler, "disabled": plainHandler} {
		recorder := doScopeRequest(t, h, http.MethodGet, "/v1/applications/acme/settings", "", nil, sessionCookie(managerSession))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s policy: manager settings status = %d, want 200 (body %s)", name, recorder.Code, recorder.Body.String())
		}
	}
}

// requestScopesAPIKeyCrossApplication proves the AUTH-007 single-application
// binding for machine credentials at the middleware layer, including AT
// RESOLUTION TIME (round-1 F1): an API key owned by application A is denied
// on application B's routes before any application record reaches the
// handler — 403 without the policy, the fixed 404 with it — on every route
// shape, while its home application keeps working.
func requestScopesAPIKeyCrossApplication(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	home := fixture.createApplication(t, "home-app")
	fixture.addEnvironment(t, home.ID, "env1")
	fixture.addNamespace(t, home.ID, "ns1")
	foreign := fixture.createApplication(t, "foreign-app")
	fixture.addEnvironment(t, foreign.ID, "env1")
	fixture.addNamespace(t, foreign.ID, "ns1")
	keyID, secret := fixture.createAPIKey(t, home.ID, "deploy")
	fixture.grantAPIKey(t, home.ID, keyID, domain.ScopeContentRead)
	fixture.grantAPIKey(t, home.ID, keyID, domain.ScopeContentWrite)

	// Policy OFF: every foreign route shape is refused at resolution with
	// 403 permission_denied — direct, single, and LIST (an earlier version
	// returned an empty 200 listing for the list shape because the bind was
	// not applied at resolution time; round-1 F1).
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	direct := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/foreign-app/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, bearerHeader(secret))
	requireScopeError(t, direct, http.StatusForbidden, reqscope.CodePermissionDenied)
	single := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/foreign-app/environments/env1/namespaces/ns1", "", bearerHeader(secret))
	requireScopeError(t, single, http.StatusForbidden, reqscope.CodePermissionDenied)
	listing := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/foreign-app/environments/env1/namespaces", "", bearerHeader(secret))
	requireScopeError(t, listing, http.StatusForbidden, reqscope.CodePermissionDenied)

	// Policy ON: every foreign route shape answers the fixed 404
	// resource_not_found, indistinguishable from a missing application.
	enumHandler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true)
	missingMessage := requireScopeError(t, doScopeRequest(t, enumHandler, http.MethodGet,
		"/v1/applications/no-such-app/environments/env1/namespaces", "", bearerHeader(secret)),
		http.StatusNotFound, reqscope.CodeResourceNotFound)
	for name, recorder := range map[string]*httptest.ResponseRecorder{
		"direct": doScopeRequest(t, enumHandler, http.MethodPost, "/v1/applications/foreign-app/direct-read",
			`{"environment":"env1","namespaces":["ns1"]}`, bearerHeader(secret)),
		"single": doScopeRequest(t, enumHandler, http.MethodGet,
			"/v1/applications/foreign-app/environments/env1/namespaces/ns1", "", bearerHeader(secret)),
		"list": doScopeRequest(t, enumHandler, http.MethodGet,
			"/v1/applications/foreign-app/environments/env1/namespaces", "", bearerHeader(secret)),
	} {
		message := requireScopeError(t, recorder, http.StatusNotFound, reqscope.CodeResourceNotFound)
		if message != missingMessage {
			t.Fatalf("%s shape message %q differs from the missing-app message %q; the cross-application 404s must be indistinguishable",
				name, message, missingMessage)
		}
	}

	// Control: the same key works on its HOME application.
	homeListing := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/home-app/environments/env1/namespaces", "", bearerHeader(secret))
	if homeListing.Code != http.StatusOK {
		t.Fatalf("home-application list status = %d, want 200 (body %s)", homeListing.Code, homeListing.Body.String())
	}
}

// requestScopesTransportModeMatrix proves the SEC-003 mode table at the
// middleware: non-loopback plain HTTP disables interactive cookie
// authentication and permits API-key access only by the explicit insecure
// opt-in; an ANONYMOUS request is 401 authentication_required in every mode
// (round-1 quality minor 4 / perf minor 5: credential presence is determined
// before the mode check, so anonymous responses leak no deployment mode).
func requestScopesTransportModeMatrix(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.ScopeContentRead)
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	keyID, secret := fixture.createAPIKey(t, application.ID, "deploy")
	fixture.grantAPIKey(t, application.ID, keyID, domain.ScopeContentRead)

	// Non-loopback mode WITHOUT the opt-in: presented credentials are
	// refused with 403 insecure_transport.
	handler := fixture.demoAPI(t, ctx, identity.ModeNonLoopbackHTTP, false)
	cookieAttempt := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(rawSession))
	requireScopeError(t, cookieAttempt, http.StatusForbidden, reqscope.CodeInsecureTransport)
	bearerAttempt := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(secret))
	requireScopeError(t, bearerAttempt, http.StatusForbidden, reqscope.CodeInsecureTransport)
	// Anonymous: 401 authentication_required — the same response as in any
	// other mode (no mode leak).
	anonymous := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil)
	requireScopeError(t, anonymous, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired)

	// Non-loopback mode WITH the explicit opt-in: the API-key flow works.
	optInHandler := fixture.demoAPI(t, ctx, identity.ModeNonLoopbackHTTP, false,
		reqscope.WithAPIKeyNonLoopbackOptIn())
	allowed := doScopeRequest(t, optInHandler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(secret))
	if allowed.Code != http.StatusOK {
		t.Fatalf("opt-in API-key status = %d, want 200 (body %s)", allowed.Code, allowed.Body.String())
	}
	// The cookie flow stays disabled even with the opt-in (the opt-in covers
	// API-key access only).
	cookieStillDisabled := doScopeRequest(t, optInHandler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(rawSession))
	requireScopeError(t, cookieStillDisabled, http.StatusForbidden, reqscope.CodeInsecureTransport)
}

// requestScopesInstanceAdministrator proves the AUTH-010 boundary through
// the middleware: an instance administrator (P1-005 marker) receives full
// application access for support and recovery — a direct request covering
// scopes the administrator holds no grants for succeeds — while an API-key
// subject never receives the marker shortcut.
func requestScopesInstanceAdministrator(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	admin := fixture.createUser(t, "admin@example.test", "correct-horse-battery-staple")
	fixture.setInstanceAdministrator(t, ctx, admin.ID)
	rawSession := fixture.login(t, "admin@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	// No grants at all, but the marker grants full application access.
	recorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1","ns2"]}`, nil, sessionCookie(rawSession))
	if recorder.Code != http.StatusOK {
		t.Fatalf("instance-administrator direct read status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// An API-key subject never receives the instance-administrator shortcut:
	// the engine applies the marker only to user subjects, and the key holds
	// no grants, so the same direct request is denied.
	_, secret := fixture.createAPIKey(t, application.ID, "deploy")
	keyAttempt := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1","ns2"]}`, bearerHeader(secret))
	requireScopeError(t, keyAttempt, http.StatusForbidden, reqscope.CodePermissionDenied)
}
