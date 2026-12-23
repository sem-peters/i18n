package conformance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/structure"
)

// StructureAuthorizationSuite is the executable mapping for
// `make security SUITE=structure_authorization` (implementation plan P2-014,
// REQ AUTH-003, DOM-001, API-001). It proves the application-structure
// endpoints enforce the AUTH-003 scope matrix and the AUTH-005 separation of
// powers, the instance-administrator boundary (AUTH-010), cross-application
// isolation (DOM-001), the cross-application API-key bind (AUTH-007), and the
// read-side any-access rule with its anti-enumeration 404 (AUTH-009) — over
// real HTTP requests, real credentials, real grants, and the real P2-001
// engine on every selected backend leg.
func StructureAuthorizationSuite() Suite {
	return Suite{
		Name: "structure_authorization",
		Cases: []Case{
			{Name: "structure_manage_vs_application_manage_separation", Requirements: []string{"AUTH-003", "AUTH-005"}, Run: authzStructureVsApplicationManage},
			{Name: "content_read_cannot_mutate_structure", Requirements: []string{"AUTH-003", "AUTH-005"}, Run: authzContentReadCannotMutate},
			{Name: "cross_application_isolation", Requirements: []string{"DOM-001", "AUTH-003"}, Run: authzCrossApplicationIsolation},
			{Name: "instance_admin_full_access", Requirements: []string{"AUTH-010", "DOM-001"}, Run: authzInstanceAdminFullAccess},
			{Name: "api_key_cross_application_bind", Requirements: []string{"AUTH-007", "DOM-001"}, Run: authzAPIKeyCrossApplicationBind},
			{Name: "read_requires_any_access", Requirements: []string{"AUTH-009", "DOM-001"}, Run: authzReadRequiresAnyAccess},
			{Name: "no_grants_denied_mutation", Requirements: []string{"AUTH-003", "AUTH-009"}, Run: authzNoGrantsDeniedMutation},
			{Name: "revoked_grant_denies_replay", Requirements: []string{"AUTH-003", "API-008"}, Run: authzRevokedGrantDeniesReplay},
		},
	}
}

// structureBearerRequest executes one structure-endpoint request with an
// API-key bearer credential and an optional idempotency key.
func structureBearerRequest(t *testing.T, handler http.Handler, method, path, body, idemKey, rawSecret string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{"Authorization": "Bearer " + rawSecret}
	if idemKey != "" {
		headers["Idempotency-Key"] = idemKey
	}
	return doRequest(t, handler, method, path, body, headers)
}

// authzStructureVsApplicationManage proves the AUTH-005 separation of powers:
// a structure.manage holder manages namespaces/languages but NOT environments;
// an application.manage holder manages environments but NOT namespaces.
func authzStructureVsApplicationManage(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, "separation-app", owner.ID)

	structureManager := fixture.createUser(t, "structure@example.com", "password1234")
	fixture.grant(t, application.ID, structureManager.ID, domain.ScopeStructureManage)
	structureSession := fixture.login(t, "structure@example.com", "password1234")

	applicationManager := fixture.createUser(t, "appmgr@example.com", "password1234")
	fixture.grant(t, application.ID, applicationManager.ID, domain.ScopeApplicationManage)
	applicationSession := fixture.login(t, "appmgr@example.com", "password1234")

	// structure.manage holder: namespace create allowed, environment create denied.
	ns := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), structureSession)
	requireStatus(t, ns, http.StatusCreated)
	env := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/environments",
		`{"environmentSlug":"prod","displayName":"Production"}`, fixture.nextKey(t, ctx), structureSession)
	requireAPIError(t, env, http.StatusForbidden, "permission_denied")

	// application.manage holder: environment create allowed, namespace create denied.
	env2 := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/environments",
		`{"environmentSlug":"prod","displayName":"Production"}`, fixture.nextKey(t, ctx), applicationSession)
	requireStatus(t, env2, http.StatusCreated)
	ns2 := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/namespaces",
		`{"namespaceSlug":"frontend","displayName":"Frontend"}`, fixture.nextKey(t, ctx), applicationSession)
	requireAPIError(t, ns2, http.StatusForbidden, "permission_denied")

	// structure.manage holder: language add allowed; application.manage holder: denied.
	lang := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/languages",
		`{"locale":"de","custom":false}`, fixture.nextKey(t, ctx), structureSession)
	requireStatus(t, lang, http.StatusCreated)
	langDenied := structureRequest(t, handler, http.MethodPost, "/v1/applications/separation-app/languages",
		`{"locale":"fr","custom":false}`, fixture.nextKey(t, ctx), applicationSession)
	requireAPIError(t, langDenied, http.StatusForbidden, "permission_denied")
}

// authzContentReadCannotMutate proves a content.read grant — the smallest
// read scope — confers no structure-management power (AUTH-003, AUTH-005:
// read and write grants are independent).
func authzContentReadCannotMutate(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, "readers-app", owner.ID)

	viewer := fixture.createUser(t, "viewer@example.com", "password1234")
	fixture.grant(t, application.ID, viewer.ID, domain.ScopeContentRead)
	viewerSession := fixture.login(t, "viewer@example.com", "password1234")

	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/applications/readers-app/namespaces", `{"namespaceSlug":"backend","displayName":"Backend"}`},
		{http.MethodPost, "/v1/applications/readers-app/environments", `{"environmentSlug":"prod","displayName":"Production"}`},
		{http.MethodPost, "/v1/applications/readers-app/languages", `{"locale":"de","custom":false}`},
		{http.MethodPatch, "/v1/applications/readers-app", `{"displayName":"X"}`},
		{http.MethodPut, "/v1/applications/readers-app/source-locale", `{"locale":"en"}`},
	} {
		recorder := structureRequest(t, handler, request.method, request.path, request.body, fixture.nextKey(t, ctx), viewerSession)
		requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	}
}

// authzCrossApplicationIsolation proves a user holding grants in one
// application is denied in another (DOM-001): reads answer the anti-enumeration
// 404 and mutations answer 403, and no cross-application state is readable or
// writable.
func authzCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	ownerA := fixture.createUser(t, "owner-a@example.com", "password1234")
	appA := fixture.createApplication(t, ctx, "app-a", ownerA.ID)
	ownerB := fixture.createUser(t, "owner-b@example.com", "password1234")
	fixture.createApplication(t, ctx, "app-b", ownerB.ID)

	// A user holding full grants in app A only.
	userA := fixture.createUser(t, "user-a@example.com", "password1234")
	for _, scope := range domain.FullApplicationGrantScopes() {
		fixture.grant(t, appA.ID, userA.ID, scope)
	}
	sessionA := fixture.login(t, "user-a@example.com", "password1234")

	// App A is accessible.
	requireStatus(t, structureRequest(t, handler, http.MethodGet, "/v1/applications/app-a/environments", "", "", sessionA), http.StatusOK)

	// App B reads answer the fixed 404 (no access relationship).
	for _, path := range []string{
		"/v1/applications/app-b",
		"/v1/applications/app-b/environments",
		"/v1/applications/app-b/namespaces",
		"/v1/applications/app-b/languages",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", sessionA)
		requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")
	}

	// App B mutations are denied.
	denied := structureRequest(t, handler, http.MethodPost, "/v1/applications/app-b/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), sessionA)
	requireAPIError(t, denied, http.StatusForbidden, "permission_denied")
}

// authzInstanceAdminFullAccess proves the instance-administrator marker grants
// full application access for support and recovery (AUTH-010): an instance
// administrator manages any application's structure without holding
// application grants.
func authzInstanceAdminFullAccess(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	fixture.createApplication(t, ctx, "admin-app", owner.ID)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// The instance administrator holds NO application grants yet manages the
	// application's structure.
	ns := structureRequest(t, handler, http.MethodPost, "/v1/applications/admin-app/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), adminSession)
	requireStatus(t, ns, http.StatusCreated)
	env := structureRequest(t, handler, http.MethodPost, "/v1/applications/admin-app/environments",
		`{"environmentSlug":"prod","displayName":"Production"}`, fixture.nextKey(t, ctx), adminSession)
	requireStatus(t, env, http.StatusCreated)
	requireStatus(t, structureRequest(t, handler, http.MethodGet, "/v1/applications/admin-app/languages", "", "", adminSession), http.StatusOK)
}

// authzAPIKeyCrossApplicationBind proves an API key is bound to its home
// application (AUTH-007): a key for app A manages app A but is denied app B at
// resolution time, before any engine read for the foreign application.
func authzAPIKeyCrossApplicationBind(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()
	ownerA := fixture.createUser(t, "owner-a@example.com", "password1234")
	appA := fixture.createApplication(t, ctx, "key-app-a", ownerA.ID)
	ownerB := fixture.createUser(t, "owner-b@example.com", "password1234")
	fixture.createApplication(t, ctx, "key-app-b", ownerB.ID)

	// An API key homed in app A with structure.manage there.
	key, rawSecret, err := fixture.apiKeys.Create(bg, appA.ID, "deploy", ownerA.ID, nil)
	if err != nil {
		t.Fatalf("Create api key: %v", err)
	}
	if _, err := fixture.apiKeys.Grant(bg, appA.ID, key.ID, domain.ScopeStructureManage); err != nil {
		t.Fatalf("grant api key: %v", err)
	}
	fixture.engine.InvalidateAll()

	// The key manages its home application.
	home := structureBearerRequest(t, handler, http.MethodPost, "/v1/applications/key-app-a/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), rawSecret)
	requireStatus(t, home, http.StatusCreated)

	// The same key is denied the foreign application (cross-application bind).
	foreign := structureBearerRequest(t, handler, http.MethodPost, "/v1/applications/key-app-b/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), rawSecret)
	if foreign.Code != http.StatusForbidden && foreign.Code != http.StatusNotFound {
		t.Errorf("foreign key mutation status = %d, want 403 or 404 (cross-application bind); body %s",
			foreign.Code, foreign.Body.String())
	}
	foreignRead := structureBearerRequest(t, handler, http.MethodGet, "/v1/applications/key-app-b/namespaces", "", "", rawSecret)
	if foreignRead.Code != http.StatusForbidden && foreignRead.Code != http.StatusNotFound {
		t.Errorf("foreign key read status = %d, want 403 or 404; body %s", foreignRead.Code, foreignRead.Body.String())
	}
}

// authzReadRequiresAnyAccess proves the read-side any-access rule: a caller
// with NO authorization relationship receives the fixed 404 (anti-enumeration,
// indistinguishable from a missing application), while a caller holding any
// grant — even a single namespace-scoped content read — reads the structure
// metadata (the navigation shell), with content access still enforced
// separately on the translation endpoints.
func authzReadRequiresAnyAccess(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, "access-app", owner.ID)

	fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")

	// No relationship → fixed 404 on every structure read.
	for _, path := range []string{
		"/v1/applications/access-app",
		"/v1/applications/access-app/environments",
		"/v1/applications/access-app/namespaces",
		"/v1/applications/access-app/languages",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", strangerSession)
		requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")
	}

	// Any grant → the structure metadata is readable.
	viewer := fixture.createUser(t, "viewer@example.com", "password1234")
	fixture.grant(t, application.ID, viewer.ID, domain.ScopeContentRead)
	viewerSession := fixture.login(t, "viewer@example.com", "password1234")
	for _, path := range []string{
		"/v1/applications/access-app",
		"/v1/applications/access-app/environments",
		"/v1/applications/access-app/namespaces",
		"/v1/applications/access-app/languages",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", viewerSession)
		requireStatus(t, recorder, http.StatusOK)
	}
}

// authzNoGrantsDeniedMutation proves a caller holding no grants is denied every
// structure mutation with 403 permission_denied (default-deny, AUTH-002).
func authzNoGrantsDeniedMutation(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	fixture.createApplication(t, ctx, "denied-app", owner.ID)

	fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")

	for _, request := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/applications/denied-app/namespaces", `{"namespaceSlug":"backend","displayName":"Backend"}`},
		{http.MethodPost, "/v1/applications/denied-app/environments", `{"environmentSlug":"prod","displayName":"Production"}`},
		{http.MethodPost, "/v1/applications/denied-app/languages", `{"locale":"de","custom":false}`},
		{http.MethodPatch, "/v1/applications/denied-app", `{"displayName":"X"}`},
		{http.MethodPut, "/v1/applications/denied-app/environment-order", `{"environmentSlugs":["prod"]}`},
		{http.MethodPut, "/v1/applications/denied-app/language-order", `{"locales":["en"]}`},
		{http.MethodPut, "/v1/applications/denied-app/source-locale", `{"locale":"en"}`},
	} {
		recorder := structureRequest(t, handler, request.method, request.path, request.body, fixture.nextKey(t, ctx), strangerSession)
		requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	}
}

// authzRevokedGrantDeniesReplay pins the ADR-0011 section 3 processing order at
// the SERVICE layer (P2-014 round-1 MAJOR-6 M3): authorization is evaluated
// BEFORE the API-008 idempotency primitive on every mutation, so a grant
// revocation denies a replay immediately and an authorization failure is never
// recorded as an idempotency outcome. The call is made directly on the service
// (not through HTTP) so the reqscope gate cannot mask a missing service-level
// re-authorization — a mutant that deletes the service re-authz, or moves it
// inside the DoTx handler where a completed record short-circuits replay before
// it runs, returns the recorded success here and fails this case.
func authzRevokedGrantDeniesReplay(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	owner := fixture.createUser(t, "revoke-owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, "revoke-app", owner.ID)
	actor := structure.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: owner.ID}}
	bg := context.Background()

	cmd := structure.CreateEnvironmentCommand{
		Application:    application,
		Slug:           "prod",
		DisplayName:    "Production",
		IdempotencyKey: fixture.nextKey(t, ctx),
	}

	// First execution succeeds and records the outcome.
	first, err := fixture.structureService.CreateEnvironment(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first CreateEnvironment: %v", err)
	}
	if first.Replayed || first.Status != http.StatusCreated {
		t.Fatalf("first CreateEnvironment = (status %d, replayed %v), want a recorded 201 first execution", first.Status, first.Replayed)
	}

	// Revoke the owner's application.manage grant and invalidate the engine
	// cache so the revocation is visible to the next authorization decision.
	if err := fixture.grants.Revoke(bg, application.ID, owner.ID, domain.ScopeApplicationManage); err != nil {
		t.Fatalf("revoke application.manage: %v", err)
	}
	fixture.engine.InvalidateAll()

	// Replay with the SAME idempotency key must be DENIED (403
	// permission_denied) by the service re-authorization that runs BEFORE the
	// idempotency primitive — not returned as a replay of the recorded 201.
	second, err := fixture.structureService.CreateEnvironment(bg, actor, cmd)
	if err == nil {
		t.Fatalf("replay after revocation returned (status %d, replayed %v) with no error — want 403 permission_denied; authorization must precede idempotency replay", second.Status, second.Replayed)
	}
	var svcErr *structure.Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("replay after revocation error type = %T, want *structure.Error", err)
	}
	if svcErr.Status != http.StatusForbidden || svcErr.Code != structure.CodePermissionDenied {
		t.Errorf("replay after revocation error = (status %d, code %q), want 403 permission_denied", svcErr.Status, svcErr.Code)
	}
}
