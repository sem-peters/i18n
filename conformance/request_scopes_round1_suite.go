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
)

// Round-1 review additions to the request_scopes suite (P2-005 round 1,
// findings F1-F4 and the test minors). These cases pin the per-route-shape
// anti-enumeration boundary (F1), the extended gate surface (F2), real-stack
// session credential failures (tests minor 5), and the cached/uncached engine
// variants with warm-cache invalidation (F4). ADR-0035 sections 5-6 record
// the normative boundaries these cases pin.

// requestScopesListRouteAntiEnumeration pins round-1 F1 for the LIST route
// shape: under the anti-enumeration policy, a caller with NO relationship to
// the application receives the fixed 404 resource_not_found from the
// collection gate — byte-comparable (status, code, message) to the
// missing-application 404 — instead of the distinguishable empty 200 listing.
// A namespace-scoped grant holder keeps the filtered listing (no
// over-denial), and with the policy disabled the historical empty-listing
// behavior is unchanged.
func requestScopesListRouteAntiEnumeration(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	fixture.createUser(t, "stranger@example.test", "correct-horse-battery-staple")
	viewer := fixture.createUser(t, "viewer@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, viewer.ID, domain.Scope("ns:env1:ns1:content.read"))
	strangerSession := fixture.login(t, "stranger@example.test", "correct-horse-battery-staple")
	viewerSession := fixture.login(t, "viewer@example.test", "correct-horse-battery-staple")

	// Policy ENABLED.
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true)

	// Stranger on the EXISTING application: fixed 404 from the collection
	// gate (round-1 F1 — previously a distinguishable empty 200 listing).
	existingRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(strangerSession))
	existingMessage := requireScopeError(t, existingRecorder, http.StatusNotFound, reqscope.CodeResourceNotFound)

	// Stranger on a MISSING application: the same fixed 404 from resolution.
	missingRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/no-such-app/environments/env1/namespaces", "", nil, sessionCookie(strangerSession))
	missingMessage := requireScopeError(t, missingRecorder, http.StatusNotFound, reqscope.CodeResourceNotFound)
	if existingMessage != missingMessage {
		t.Fatalf("existing-app stranger message %q differs from missing-app message %q; the list-route oracle is not closed",
			existingMessage, missingMessage)
	}

	// Namespace-scoped grant holder: ANY access satisfies the policy check
	// and the listing filters to exactly the granted subset (no over-denial).
	viewerRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(viewerSession))
	if viewerRecorder.Code != http.StatusOK {
		t.Fatalf("viewer list status = %d, want 200 (body %s)", viewerRecorder.Code, viewerRecorder.Body.String())
	}
	var listing struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(viewerRecorder.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(listing.Namespaces) != 1 || listing.Namespaces[0] != "ns1" {
		t.Fatalf("viewer listing = %v, want [ns1]", listing.Namespaces)
	}

	// Policy DISABLED: the historical behavior is pinned — a stranger gets
	// the empty 200 listing, a missing application still 404s.
	plainHandler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	plainStranger := doScopeRequest(t, plainHandler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(strangerSession))
	if plainStranger.Code != http.StatusOK {
		t.Fatalf("policy-off stranger list status = %d, want 200 with an empty list (body %s)", plainStranger.Code, plainStranger.Body.String())
	}
	var plainListing struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(plainStranger.Body.Bytes(), &plainListing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(plainListing.Namespaces) != 0 {
		t.Fatalf("policy-off stranger listing = %v, want empty", plainListing.Namespaces)
	}
	plainMissing := doScopeRequest(t, plainHandler, http.MethodGet,
		"/v1/applications/no-such-app/environments/env1/namespaces", "", nil, sessionCookie(strangerSession))
	requireScopeError(t, plainMissing, http.StatusNotFound, reqscope.CodeResourceNotFound)
}

// requestScopesDirectRouteResidual pins the specification-mandated residual
// on the DIRECT route shape (round-1 F1, ADR-0035 section 5 accepted risk):
// AUTH-009 mandates that a direct fetch or write whose resources exceed the
// caller's grants fails with 403, and scopes the 404 option to
// single-resource lookups — so on direct routes an existing application
// answers 403 while a missing application answers 404, in every policy mode.
// The case pins that boundary so it cannot silently change, and proves the
// policy still closes the oracle for callers with NO relationship where the
// specification permits it (list/single/application shapes, pinned by their
// own cases).
func requestScopesDirectRouteResidual(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	fixture.addNamespace(t, application.ID, "ns2")
	fixture.createUser(t, "stranger@example.test", "correct-horse-battery-staple")
	viewer := fixture.createUser(t, "viewer@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, viewer.ID, domain.Scope("ns:env1:ns1:content.read"))
	strangerSession := fixture.login(t, "stranger@example.test", "correct-horse-battery-staple")
	viewerSession := fixture.login(t, "viewer@example.test", "correct-horse-battery-staple")

	// Policy ENABLED — the residual is unchanged by the policy on direct
	// routes: 403 for the existing application, 404 for the missing one.
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true)

	// Stranger direct read on the EXISTING application: 403 permission_denied
	// (AUTH-009 mandates the 403 shape for direct requests).
	existingRecorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, existingRecorder, http.StatusForbidden, reqscope.CodePermissionDenied)

	// Stranger direct read on a MISSING application: 404 resource_not_found.
	missingRecorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/no-such-app/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, missingRecorder, http.StatusNotFound, reqscope.CodeResourceNotFound)

	// Related-but-insufficient caller (holds ns1, requests ns1+ns2): the
	// mixed-scope 403 scope_exceeded on the existing application.
	mixedRecorder := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1","ns2"]}`, nil, sessionCookie(viewerSession))
	requireScopeError(t, mixedRecorder, http.StatusForbidden, reqscope.CodeScopeExceeded)

	// Policy DISABLED: identical boundary (the residual is policy-independent
	// on direct routes by specification).
	plainHandler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	plainExisting := doScopeRequest(t, plainHandler, http.MethodPost, "/v1/applications/acme/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, plainExisting, http.StatusForbidden, reqscope.CodePermissionDenied)
	plainMissing := doScopeRequest(t, plainHandler, http.MethodPost, "/v1/applications/no-such-app/direct-read",
		`{"environment":"env1","namespaces":["ns1"]}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, plainMissing, http.StatusNotFound, reqscope.CodeResourceNotFound)
}

// requestScopesCompoundActionGates proves the round-1 F2 extended gate
// surface over HTTP: the compound diff/copy/auto-translate gates evaluate
// through the engine's full request shape (SourceEnvironment, Namespaces)
// without 500s, invalid shapes map to 400 validation_failed, and denials are
// 403 permission_denied.
func requestScopesCompoundActionGates(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addEnvironment(t, application.ID, "env2")
	fixture.addNamespace(t, application.ID, "ns1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("env:env1:content.read"))
	fixture.grant(t, application.ID, user.ID, domain.Scope("env:env2:content.read"))
	fixture.grant(t, application.ID, user.ID, domain.Scope("env:env2:environment.copy"))
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env2:ns1:content.read"))
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env2:ns1:content.write"))
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env2:ns1:content.auto-translate"))
	fixture.createUser(t, "stranger@example.test", "correct-horse-battery-staple")
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	strangerSession := fixture.login(t, "stranger@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	cookie := sessionCookie(rawSession)

	// Diff with read on source and target: 200 (previously a 500 — the gate
	// surface could not express SourceEnvironment).
	diffOK := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/diff",
		`{"sourceEnvironment":"env1","targetEnvironment":"env2"}`, nil, cookie)
	if diffOK.Code != http.StatusOK {
		t.Fatalf("diff status = %d, want 200 (body %s)", diffOK.Code, diffOK.Body.String())
	}
	// Diff as a stranger: 403 permission_denied, not a 500.
	diffDenied := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/diff",
		`{"sourceEnvironment":"env1","targetEnvironment":"env2"}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, diffDenied, http.StatusForbidden, reqscope.CodePermissionDenied)
	// Diff with identical source and target: invalid shape → 400
	// validation_failed, not a 500 (round-1 F2d).
	diffInvalid := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/diff",
		`{"sourceEnvironment":"env1","targetEnvironment":"env1"}`, nil, cookie)
	requireScopeError(t, diffInvalid, http.StatusBadRequest, reqscope.CodeValidationFailed)

	// Copy with source read + target read + target copy: 200.
	copyOK := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/copy",
		`{"sourceEnvironment":"env1","targetEnvironment":"env2"}`, nil, cookie)
	if copyOK.Code != http.StatusOK {
		t.Fatalf("copy status = %d, want 200 (body %s)", copyOK.Code, copyOK.Body.String())
	}
	// Copy as a stranger: 403.
	copyDenied := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/copy",
		`{"sourceEnvironment":"env1","targetEnvironment":"env2"}`, nil, sessionCookie(strangerSession))
	requireScopeError(t, copyDenied, http.StatusForbidden, reqscope.CodePermissionDenied)

	// Auto-translate on the granted namespace: 200 (previously an over-denied
	// 403 — the engine evaluates Namespaces, which the old surface never
	// mapped).
	autoOK := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/auto-translate",
		`{"environment":"env2","namespaces":["ns1"]}`, nil, cookie)
	if autoOK.Code != http.StatusOK {
		t.Fatalf("auto-translate status = %d, want 200 (body %s)", autoOK.Code, autoOK.Body.String())
	}
	// Auto-translate on an ungranted namespace: 403 from the engine.
	autoDenied := doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/auto-translate",
		`{"environment":"env2","namespaces":["ns9"]}`, nil, cookie)
	requireScopeError(t, autoDenied, http.StatusForbidden, reqscope.CodePermissionDenied)
}

// requestScopesInstanceAndCollectionGates proves the round-1 F2 instance and
// cross-application/environment collection gates over HTTP: the
// instance-scoped gate admits only the marker holder, the cross-application
// listing filters per application (admin sees all, users see their grants,
// API keys see only their home application), and the environment listing
// filters through the generic refs gate.
func requestScopesInstanceAndCollectionGates(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	appA := fixture.createApplication(t, "app-a")
	fixture.addEnvironment(t, appA.ID, "env1")
	fixture.addEnvironment(t, appA.ID, "env2")
	appB := fixture.createApplication(t, "app-b")
	fixture.addEnvironment(t, appB.ID, "env1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, appA.ID, user.ID, domain.Scope("env:env1:content.read"))
	admin := fixture.createUser(t, "admin@example.test", "correct-horse-battery-staple")
	fixture.setInstanceAdministrator(t, ctx, admin.ID)
	keyID, secret := fixture.createAPIKey(t, appA.ID, "deploy")
	fixture.grantAPIKey(t, appA.ID, keyID, domain.ScopeContentRead)
	userSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	adminSession := fixture.login(t, "admin@example.test", "correct-horse-battery-staple")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)

	// Instance audit route: admin 200, user 403, API key 403 (API-key
	// subjects never hold instance powers).
	adminAudit := doScopeRequest(t, handler, http.MethodGet, "/v1/instance/audit", "", nil, sessionCookie(adminSession))
	if adminAudit.Code != http.StatusOK {
		t.Fatalf("admin instance audit status = %d, want 200 (body %s)", adminAudit.Code, adminAudit.Body.String())
	}
	userAudit := doScopeRequest(t, handler, http.MethodGet, "/v1/instance/audit", "", nil, sessionCookie(userSession))
	requireScopeError(t, userAudit, http.StatusForbidden, reqscope.CodePermissionDenied)
	keyAudit := doScopeRequest(t, handler, http.MethodGet, "/v1/instance/audit", "", bearerHeader(secret))
	requireScopeError(t, keyAudit, http.StatusForbidden, reqscope.CodePermissionDenied)

	// Cross-application listing: the user sees exactly the application they
	// hold a grant in.
	listFor := func(headers map[string]string, cookies ...*http.Cookie) []string {
		t.Helper()
		recorder := doScopeRequest(t, handler, http.MethodGet, "/v1/applications", "", headers, cookies...)
		if recorder.Code != http.StatusOK {
			t.Fatalf("applications list status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		var body struct {
			Applications []string `json:"applications"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode applications: %v", err)
		}
		return body.Applications
	}
	if got := listFor(nil, sessionCookie(userSession)); len(got) != 1 || got[0] != "app-a" {
		t.Fatalf("user applications = %v, want [app-a]", got)
	}
	// Admin sees every application through the marker shortcut.
	if got := listFor(nil, sessionCookie(adminSession)); len(got) != 2 {
		t.Fatalf("admin applications = %v, want both", got)
	}
	// API key sees only its home application.
	if got := listFor(bearerHeader(secret)); len(got) != 1 || got[0] != "app-a" {
		t.Fatalf("api-key applications = %v, want [app-a]", got)
	}

	// Environment listing through the refs gate: the user holds
	// env:env1:content.read only, so env2 is filtered out.
	envRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/app-a/environments", "", nil, sessionCookie(userSession))
	if envRecorder.Code != http.StatusOK {
		t.Fatalf("environments list status = %d, want 200 (body %s)", envRecorder.Code, envRecorder.Body.String())
	}
	var envBody struct {
		Environments []string `json:"environments"`
	}
	if err := json.Unmarshal(envRecorder.Body.Bytes(), &envBody); err != nil {
		t.Fatalf("decode environments: %v", err)
	}
	if len(envBody.Environments) != 1 || envBody.Environments[0] != "env1" {
		t.Fatalf("user environments = %v, want [env1]", envBody.Environments)
	}
}

// requestScopesSessionFailuresIndistinguishable proves (round-1 tests minor
// 5) that session credential failures are indistinguishable through the REAL
// P1-003 stack, not only fakes: an unknown session, a revoked session, a
// disabled user's session, and an expired session all produce one 401
// authentication_failed response with identical status, code, and message.
func requestScopesSessionFailuresIndistinguishable(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	bg := context.Background()
	const password = "correct-horse-battery-staple"

	messages := map[string]string{}

	// Unknown session.
	unknownRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie("not-a-real-session"))
	messages["unknown"] = requireScopeError(t, unknownRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Revoked session (real P1-003 revocation).
	fixture.createUser(t, "revoked@example.test", password)
	revokedSession := fixture.login(t, "revoked@example.test", password)
	if err := fixture.identity.RevokeSession(bg, revokedSession, identity.ReasonSelfLogout); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	revokedRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(revokedSession))
	messages["revoked"] = requireScopeError(t, revokedRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Disabled user's session (real directory disable).
	disabledUser := fixture.createUser(t, "disabled@example.test", password)
	disabledSession := fixture.login(t, "disabled@example.test", password)
	if err := fixture.users.SetDisabled(bg, disabledUser.ID, true); err != nil {
		t.Fatalf("SetDisabled: %v", err)
	}
	disabledRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(disabledSession))
	messages["disabled"] = requireScopeError(t, disabledRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	// Expired session: advance the manual clock past the absolute timeout
	// (p2SuiteSessionConfig.AbsoluteTimeout = 24h). This runs LAST because the
	// clock advance affects every session in the case.
	fixture.createUser(t, "expired@example.test", password)
	expiredSession := fixture.login(t, "expired@example.test", password)
	ctx.Clock.Advance(25 * time.Hour)
	expiredRecorder := doScopeRequest(t, handler, http.MethodGet,
		"/v1/applications/acme/environments/env1/namespaces", "", nil, sessionCookie(expiredSession))
	messages["expired"] = requireScopeError(t, expiredRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)

	reference := messages["unknown"]
	for name, message := range messages {
		if message != reference {
			t.Errorf("%s session message %q differs from the unknown-session message %q; session failures must be indistinguishable",
				name, message, reference)
		}
	}
}

// requestScopesCachedWarmInvalidation proves (round-1 F4) that the cached
// engine variant enforces revocation through the middleware once the
// mutation path performs its invalidation obligation — and that the
// obligation is real: a warm cache serves the stale decision until
// invalidation, which is exactly why ADR-0035 section 6 makes invalidation
// wiring a MUST for composition roots. The API-key layer additionally refuses
// revoked keys at AUTHENTICATION regardless of any cache.
func requestScopesCachedWarmInvalidation(t *testing.T, ctx *Context) {
	fixture := newP2_005Fixture(t, ctx, true) // cached engine
	application := fixture.createApplication(t, "acme")
	fixture.addEnvironment(t, application.ID, "env1")
	fixture.addNamespace(t, application.ID, "ns1")
	user := fixture.createUser(t, "alice@example.test", "correct-horse-battery-staple")
	fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
	rawSession := fixture.login(t, "alice@example.test", "correct-horse-battery-staple")
	cookie := sessionCookie(rawSession)
	handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, false)
	bg := context.Background()
	subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}

	read := func() *httptest.ResponseRecorder {
		return doScopeRequest(t, handler, http.MethodPost, "/v1/applications/acme/direct-read",
			`{"environment":"env1","namespaces":["ns1"]}`, nil, cookie)
	}

	// Warm the cache: the granted read succeeds.
	if recorder := read(); recorder.Code != http.StatusOK {
		t.Fatalf("warm-up read status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Revoke the grant WITHOUT invalidation: the warm cache still serves the
	// stale allow (the TTL backstop does not advance under the manual clock).
	// This control proves the test has teeth and documents why the
	// invalidation obligation exists.
	fixture.revokeGrant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
	if recorder := read(); recorder.Code != http.StatusOK {
		t.Fatalf("pre-invalidation read status = %d, want the stale 200 from the warm cache (body %s)", recorder.Code, recorder.Body.String())
	}

	// The mutation path's obligation: invalidate the subject's cached inputs
	// (P2-002/P2-003/P2-004 services do exactly this after commit).
	fixture.engine.InvalidateSubject(subject)
	recorder := read()
	requireScopeError(t, recorder, http.StatusForbidden, reqscope.CodePermissionDenied)

	// API-key layer: revocation is enforced at AUTHENTICATION regardless of
	// any engine cache state.
	keyID, secret := fixture.createAPIKey(t, application.ID, "deploy")
	fixture.grantAPIKey(t, application.ID, keyID, domain.ScopeContentRead)
	keyList := func() *httptest.ResponseRecorder {
		return doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/acme/environments/env1/namespaces", "", bearerHeader(secret))
	}
	if recorder := keyList(); recorder.Code != http.StatusOK {
		t.Fatalf("key warm-up status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if err := fixture.apiKeys.Revoke(bg, application.ID, keyID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	// No engine invalidation needed: the authenticator refuses the revoked
	// key before any gate runs.
	keyRecorder := keyList()
	requireScopeError(t, keyRecorder, http.StatusUnauthorized, reqscope.CodeAuthenticationFailed)
}

// requestScopesCachedUncachedConsistency proves (round-1 F4) that the cached
// and uncached engine variants produce identical gate decisions for the same
// scenario — the cache is a performance mechanism, never a semantic one.
func requestScopesCachedUncachedConsistency(t *testing.T, ctx *Context) {
	// Two fixtures share the leg database; distinct slugs and emails avoid
	// uniqueness collisions. Both apply the production migrations
	// (idempotent) and provision the same secrets (LoadOrCreate).
	run := func(cached bool, slug, email string) map[string]int {
		fixture := newP2_005Fixture(t, ctx, cached)
		application := fixture.createApplication(t, slug)
		fixture.addEnvironment(t, application.ID, "env1")
		fixture.addNamespace(t, application.ID, "ns1")
		fixture.addNamespace(t, application.ID, "ns2")
		user := fixture.createUser(t, email, "correct-horse-battery-staple")
		fixture.grant(t, application.ID, user.ID, domain.Scope("ns:env1:ns1:content.read"))
		rawSession := fixture.login(t, email, "correct-horse-battery-staple")
		handler := fixture.demoAPI(t, ctx, identity.ModeLoopbackHTTP, true) // policy ON
		cookie := sessionCookie(rawSession)
		statuses := map[string]int{}
		statuses["direct_mixed"] = doScopeRequest(t, handler, http.MethodPost, "/v1/applications/"+slug+"/direct-read",
			`{"environment":"env1","namespaces":["ns1","ns2"]}`, nil, cookie).Code
		statuses["direct_covered"] = doScopeRequest(t, handler, http.MethodPost, "/v1/applications/"+slug+"/direct-read",
			`{"environment":"env1","namespaces":["ns1"]}`, nil, cookie).Code
		statuses["list"] = doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/"+slug+"/environments/env1/namespaces", "", nil, cookie).Code
		statuses["single_denied"] = doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/"+slug+"/environments/env1/namespaces/ns2", "", nil, cookie).Code
		statuses["single_allowed"] = doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/"+slug+"/environments/env1/namespaces/ns1", "", nil, cookie).Code
		statuses["missing_app"] = doScopeRequest(t, handler, http.MethodGet,
			"/v1/applications/no-such-app/environments/env1/namespaces", "", nil, cookie).Code
		return statuses
	}
	cached := run(true, "acme-cached", "cached@example.test")
	uncached := run(false, "acme-plain", "plain@example.test")
	for name, cachedStatus := range cached {
		if uncached[name] != cachedStatus {
			t.Errorf("%s: cached status %d differs from uncached status %d; the cache must not change decisions",
				name, cachedStatus, uncached[name])
		}
	}
	// Pin the expected statuses so the consistency check cannot pass on two
	// identically-broken variants.
	want := map[string]int{
		"direct_mixed":   http.StatusForbidden,
		"direct_covered": http.StatusOK,
		"list":           http.StatusOK,
		"single_denied":  http.StatusNotFound,
		"single_allowed": http.StatusOK,
		"missing_app":    http.StatusNotFound,
	}
	for name, wantStatus := range want {
		if cached[name] != wantStatus {
			t.Errorf("%s: status = %d, want %d", name, cached[name], wantStatus)
		}
	}
}
