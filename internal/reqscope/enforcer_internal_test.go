package reqscope

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// Gate-matrix tests for the Enforcer (white-box; helpers live in
// authn_internal_test.go). Covers the AUTH-009 gate shapes, the round-1 F1
// anti-enumeration boundary, the round-1 F2 extended gate surface, fault
// injection on every gate, the O(1) reads-per-gate guarantee (round-1 F4),
// and the package benchmarks (round-1 perf minor 3).

func TestEnforcerConstructorValidation(t *testing.T) {
	grants := &fakeGrantReader{}
	markers := &fakeMarkerReader{}
	applications := &fakeApplicationResolver{}
	engine := authz.NewEngine(grants, markers)
	if _, err := NewEnforcer(nil, applications); err == nil {
		t.Fatal("nil engine accepted")
	}
	if _, err := NewEnforcer(engine, nil); err == nil {
		t.Fatal("nil application resolver accepted")
	}
}

func TestAuthorizeDirectAllCovered(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}): {
			"ns:env1:ns1:content.read",
			"ns:env1:ns2:content.read",
		},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, []ResourceRef{
			{Environment: "env1", Namespace: "ns1"},
			{Environment: "env1", Namespace: "ns2"},
		})
	if !ok {
		t.Fatalf("AuthorizeDirect = false, want true (body %s)", recorder.Body.String())
	}
}

func TestAuthorizeDirectMixedScopeFailsWholly(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}): {
			"ns:env1:ns1:content.read",
		},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, []ResourceRef{
			{Environment: "env1", Namespace: "ns1"},
			{Environment: "env1", Namespace: "ns2"},
		})
	if ok {
		t.Fatal("AuthorizeDirect = true for a mixed-scope request, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodeScopeExceeded)
}

func TestAuthorizeDirectWhollyUnauthorized(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, []ResourceRef{
			{Environment: "env1", Namespace: "ns1"},
			{Environment: "env1", Namespace: "ns2"},
		})
	if ok {
		t.Fatal("AuthorizeDirect = true with no grants, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
}

func TestAuthorizeDirectWriteActionIndependent(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}): {
			"ns:env1:ns1:content.read",
			"ns:env1:ns2:content.read",
		},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentWrite, testAppID, []ResourceRef{
			{Environment: "env1", Namespace: "ns1"},
			{Environment: "env1", Namespace: "ns2"},
		})
	if ok {
		t.Fatal("AuthorizeDirect(write) = true with read-only grants, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
}

func TestAuthorizeDirectEmptyResources(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, nil)
	if ok {
		t.Fatal("AuthorizeDirect = true with zero resources, want false")
	}
	requireError(t, recorder, http.StatusBadRequest, CodeValidationFailed)
}

func TestAuthorizeDirectEngineFailureFailsClosed(t *testing.T) {
	grants := &fakeGrantReader{err: fmt.Errorf("read grants: %w", domain.ErrStorageUnavailable)}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1", Namespace: "ns1"}})
	if ok {
		t.Fatal("AuthorizeDirect = true on an engine failure, want false (fail closed)")
	}
	requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
}

func TestAuthorizeDirectCrossApplicationAPIKey(t *testing.T) {
	keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, keySubject): {"content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")),
		authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1", Namespace: "ns1"}})
	if ok {
		t.Fatal("AuthorizeDirect = true for a cross-application API key, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	if grants.calls != 0 {
		t.Fatal("engine reached for a cross-application API key; the home-application bind must deny earlier")
	}
}

func TestAuthorizeDirectInstanceAdministrator(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{}}
	markers := &fakeMarkerReader{markers: map[string]bool{"user-admin": true}}
	enforcer := newTestEnforcer(t, grants, markers, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-admin")),
		authz.ActionContentRead, testAppID, []ResourceRef{
			{Environment: "env1", Namespace: "ns1"},
			{Environment: "env2", Namespace: "ns9"},
		})
	if !ok {
		t.Fatalf("AuthorizeDirect = false for an instance administrator (body %s)", recorder.Body.String())
	}
}

// --- Round-1 F2: compound and instance gates ---

func TestAuthorizeRequestDiff(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, user): {"env:env1:content.read", "env:env2:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})

	// Allowed: read on both source and target.
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0001")), authz.Request{
		Action:            authz.ActionDiff,
		ApplicationID:     testAppID,
		Environment:       "env2",
		SourceEnvironment: "env1",
	})
	if !ok {
		t.Fatalf("diff = false with read on both environments (body %s)", recorder.Body.String())
	}

	// Denied: no grants — 403, never a 500 (round-1 F2).
	denying := newTestEnforcer(t, &fakeGrantReader{scopes: map[string][]string{}}, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder = httptest.NewRecorder()
	ok = denying.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0002")), authz.Request{
		Action:            authz.ActionDiff,
		ApplicationID:     testAppID,
		Environment:       "env2",
		SourceEnvironment: "env1",
	})
	if ok {
		t.Fatal("diff = true without grants, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)

	// Invalid shape: same source and target — 400 validation_failed, not 500.
	recorder = httptest.NewRecorder()
	ok = enforcer.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0001")), authz.Request{
		Action:            authz.ActionDiff,
		ApplicationID:     testAppID,
		Environment:       "env1",
		SourceEnvironment: "env1",
	})
	if ok {
		t.Fatal("diff = true for an invalid shape, want false")
	}
	requireError(t, recorder, http.StatusBadRequest, CodeValidationFailed)
}

func TestAuthorizeRequestCopyAndAutoTranslate(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, user): {
			"env:env1:content.read",
			"env:env2:content.read",
			"env:env2:environment.copy",
			"ns:env2:ns1:content.read",
			"ns:env2:ns1:content.write",
			"ns:env2:ns1:content.auto-translate",
		},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})

	// Copy: source read + target read + target copy.
	recorder := httptest.NewRecorder()
	if ok := enforcer.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0001")), authz.Request{
		Action:            authz.ActionEnvironmentCopy,
		ApplicationID:     testAppID,
		Environment:       "env2",
		SourceEnvironment: "env1",
	}); !ok {
		t.Fatalf("copy = false with the full grant set (body %s)", recorder.Body.String())
	}

	// Auto-translate on one namespace: per-namespace source-read /
	// target-write / auto-translate requirements evaluate from Namespaces
	// (round-1 F2: the old surface over-denied because Namespace was never
	// mapped into the engine request).
	recorder = httptest.NewRecorder()
	if ok := enforcer.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0001")), authz.Request{
		Action:        authz.ActionAutoTranslate,
		ApplicationID: testAppID,
		Environment:   "env2",
		Namespaces:    []string{"ns1"},
	}); !ok {
		t.Fatalf("auto-translate = false with per-namespace grants (body %s)", recorder.Body.String())
	}

	// Auto-translate on a namespace WITHOUT the grants: 403 from the engine,
	// not a 500.
	recorder = httptest.NewRecorder()
	ok := enforcer.AuthorizeRequest(recorder, authenticatedRequest(userIdentity("user-0001")), authz.Request{
		Action:        authz.ActionAutoTranslate,
		ApplicationID: testAppID,
		Environment:   "env2",
		Namespaces:    []string{"ns9"},
	})
	if ok {
		t.Fatal("auto-translate = true for an ungranted namespace, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
}

// TestAuthorizeRequestMalformedTemplateUniform pins P2-005 round-2 spec M4:
// a malformed template answers 400 validation_failed for EVERY subject kind.
// Template shape validation precedes the cross-application bind, so an
// API-key subject can no longer receive 403 (the bind firing on an empty
// ApplicationID) where a user subject receives 400 for the same template.
func TestAuthorizeRequestMalformedTemplateUniform(t *testing.T) {
	malformed := map[string]authz.Request{
		"missing application":           {Action: authz.ActionContentRead, Environment: "env1"},
		"diff same environment":         {Action: authz.ActionDiff, ApplicationID: testAppID, Environment: "env1", SourceEnvironment: "env1"},
		"namespace without environment": {Action: authz.ActionContentRead, ApplicationID: testAppID, Namespace: "ns1"},
	}
	principals := map[string]Identity{
		"user":            userIdentity("user-0001"),
		"home-api-key":    apiKeyIdentity("key-0001", testAppID),
		"foreign-api-key": apiKeyIdentity("key-0001", "app-FOREIGN"),
	}
	for templateName, template := range malformed {
		for principalName, principal := range principals {
			enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{})
			recorder := httptest.NewRecorder()
			if enforcer.AuthorizeRequest(recorder, authenticatedRequest(principal), template) {
				t.Errorf("%s/%s: AuthorizeRequest = true for a malformed template, want false", templateName, principalName)
				continue
			}
			requireError(t, recorder, http.StatusBadRequest, CodeValidationFailed)
		}
	}

	// The bind itself is unchanged: a WELL-FORMED template from a foreign key
	// still denies 403 permission_denied before the engine is consulted.
	grants := &fakeGrantReader{}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeRequest(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-FOREIGN")), authz.Request{
		Action:        authz.ActionContentRead,
		ApplicationID: testAppID,
		Environment:   "env1",
		Namespace:     "ns1",
	})
	if ok {
		t.Fatal("AuthorizeRequest = true for a foreign key with a well-formed template")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	if grants.calls != 0 {
		t.Fatal("engine reached for a foreign key with a well-formed template")
	}
}

func TestAuthorizeInstance(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{}}
	markers := &fakeMarkerReader{markers: map[string]bool{"user-admin": true}}
	enforcer := newTestEnforcer(t, grants, markers, &fakeApplicationResolver{})

	// Instance administrator: allowed.
	recorder := httptest.NewRecorder()
	if ok := enforcer.AuthorizeInstance(recorder, authenticatedRequest(userIdentity("user-admin")), authz.ActionAuditRead); !ok {
		t.Fatalf("instance audit read = false for an administrator (body %s)", recorder.Body.String())
	}
	// Non-administrator user: 403 (application grants never confer instance powers).
	recorder = httptest.NewRecorder()
	ok := enforcer.AuthorizeInstance(recorder, authenticatedRequest(userIdentity("user-0001")), authz.ActionAuditRead)
	if ok {
		t.Fatal("instance action = true for a non-administrator, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	// API-key subject: never instance powers, even with grants.
	recorder = httptest.NewRecorder()
	ok = enforcer.AuthorizeInstance(recorder, authenticatedRequest(apiKeyIdentity("key-0001", testAppID)), authz.ActionAuditRead)
	if ok {
		t.Fatal("instance action = true for an API-key subject, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	// Non-instance action through the instance gate: template error → 400.
	recorder = httptest.NewRecorder()
	ok = enforcer.AuthorizeInstance(recorder, authenticatedRequest(userIdentity("user-admin")), authz.ActionContentRead)
	if ok {
		t.Fatal("instance gate = true for a non-instance action, want false")
	}
	requireError(t, recorder, http.StatusBadRequest, CodeValidationFailed)
}

// --- Collection gates ---

func TestFilterAuthorizedListsOnlyAuthorizedItems(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}): {
			"ns:env1:ns1:content.read",
			"ns:env1:ns3:content.read",
		},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2", "ns3"})
	if !ok {
		t.Fatalf("FilterAuthorized ok = false (body %s)", recorder.Body.String())
	}
	if len(authorized) != 2 || authorized[0] != "ns1" || authorized[1] != "ns3" {
		t.Fatalf("authorized = %v, want [ns1 ns3]", authorized)
	}
}

func TestFilterAuthorizedEmptyWhenNothingGranted(t *testing.T) {
	// Policy OFF: the historical behavior — an empty (non-nil) list, 200.
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2"})
	if !ok {
		t.Fatalf("FilterAuthorized ok = false (body %s)", recorder.Body.String())
	}
	if len(authorized) != 0 {
		t.Fatalf("authorized = %v, want an empty non-nil list", authorized)
	}
	if authorized == nil {
		t.Fatal("authorized list is nil; handlers must receive an empty non-nil list")
	}
}

// TestFilterAuthorizedAnyAccessPolicy pins round-1 F1 for collection routes:
// under the anti-enumeration policy a caller with NO relationship to the
// application gets the fixed 404 (indistinguishable from a missing
// application), while a namespace-scoped grant holder keeps the filtered
// listing — the policy must not over-deny legitimate partial access.
func TestFilterAuthorizedAnyAccessPolicy(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, user): {"ns:env1:ns1:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithAntiEnumeration())

	// Stranger (no grants anywhere): fixed 404, not an empty 200 listing.
	recorder := httptest.NewRecorder()
	_, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-stranger")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2"})
	if ok {
		t.Fatal("FilterAuthorized ok = true for a stranger under the policy, want false")
	}
	strangerEnvelope := requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)

	// The stranger's 404 is byte-comparable (status/code/message) to the
	// missing-application 404 from ResolveApplication.
	applications := &fakeApplicationResolver{apps: map[string]domain.Application{}}
	enforcerWithApps := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications, WithAntiEnumeration())
	missingRecorder := httptest.NewRecorder()
	if _, resolved := enforcerWithApps.ResolveApplication(missingRecorder, authenticatedRequest(userIdentity("user-stranger")), "no-such-app"); resolved {
		t.Fatal("ResolveApplication = true for an unknown slug")
	}
	missingEnvelope := requireError(t, missingRecorder, http.StatusNotFound, CodeResourceNotFound)
	if strangerEnvelope.Message != missingEnvelope.Message {
		t.Fatalf("stranger-list message %q differs from missing-app message %q; the oracle is not closed",
			strangerEnvelope.Message, missingEnvelope.Message)
	}

	// Namespace-scoped grant holder: ANY access satisfies the policy check,
	// and the listing filters to exactly the granted subset (no over-denial).
	recorder = httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2"})
	if !ok {
		t.Fatalf("FilterAuthorized ok = false for a namespace-scoped holder (body %s)", recorder.Body.String())
	}
	if len(authorized) != 1 || authorized[0] != "ns1" {
		t.Fatalf("authorized = %v, want [ns1]", authorized)
	}

	// Instance administrator: marker counts as access; full listing.
	adminEnforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{markers: map[string]bool{"user-admin": true}},
		&fakeApplicationResolver{}, WithAntiEnumeration())
	recorder = httptest.NewRecorder()
	authorized, ok = adminEnforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-admin")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2"})
	if !ok || len(authorized) != 2 {
		t.Fatalf("admin listing = %v, %t; want both items", authorized, ok)
	}
}

func TestFilterAuthorizedCrossApplicationAPIKey(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-0001"}): {"content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
	if !ok || len(authorized) != 0 {
		t.Fatalf("FilterAuthorized = %v, %t; want an empty list, true (policy off)", authorized, ok)
	}
	if grants.calls != 0 {
		t.Fatal("engine reached for a cross-application API key")
	}
}

func TestFilterAuthorizedEngineFailure(t *testing.T) {
	grants := &fakeGrantReader{err: errors.New("boom")}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	_, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
	if ok {
		t.Fatal("FilterAuthorized ok = true on an engine failure, want false")
	}
	requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
}

func TestFilterAuthorizedRefs(t *testing.T) {
	// Environment listing through the generic refs gate (round-1 F2c).
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, user): {"env:env1:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorizedRefs(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, []ResourceRef{
			{Environment: "env1"},
			{Environment: "env2"},
			{Environment: "env3"},
		})
	if !ok {
		t.Fatalf("FilterAuthorizedRefs ok = false (body %s)", recorder.Body.String())
	}
	if len(authorized) != 1 || authorized[0].Environment != "env1" {
		t.Fatalf("authorized = %v, want [env1]", authorized)
	}
}

// TestFilterAuthorizedRefsAnyAccessPolicy pins the refs gate's any-access
// 404-under-policy path (P2-005 round-2 spec M1): the path shipped without a
// direct test while FilterAuthorized's equivalent was pinned.
func TestFilterAuthorizedRefsAnyAccessPolicy(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, user): {"env:env1:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithAntiEnumeration())
	refs := []ResourceRef{{Environment: "env1"}, {Environment: "env2"}}

	// Stranger (no grants anywhere): fixed 404, not an empty 200 listing.
	recorder := httptest.NewRecorder()
	_, ok := enforcer.FilterAuthorizedRefs(recorder, authenticatedRequest(userIdentity("user-stranger")),
		authz.ActionContentRead, testAppID, refs)
	if ok {
		t.Fatal("FilterAuthorizedRefs ok = true for a stranger under the policy, want false")
	}
	strangerEnvelope := requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)

	// The stranger's 404 is byte-comparable (status/code/message) to the
	// missing-application 404 from ResolveApplication.
	applications := &fakeApplicationResolver{apps: map[string]domain.Application{}}
	enforcerWithApps := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications, WithAntiEnumeration())
	missingRecorder := httptest.NewRecorder()
	if _, resolved := enforcerWithApps.ResolveApplication(missingRecorder, authenticatedRequest(userIdentity("user-stranger")), "no-such-app"); resolved {
		t.Fatal("ResolveApplication = true for an unknown slug")
	}
	missingEnvelope := requireError(t, missingRecorder, http.StatusNotFound, CodeResourceNotFound)
	if strangerEnvelope.Message != missingEnvelope.Message {
		t.Fatalf("stranger-refs message %q differs from missing-app message %q; the oracle is not closed",
			strangerEnvelope.Message, missingEnvelope.Message)
	}

	// Grant holder: ANY access satisfies the policy check and the listing
	// filters to exactly the granted subset (no over-denial).
	recorder = httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorizedRefs(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, refs)
	if !ok {
		t.Fatalf("FilterAuthorizedRefs ok = false for a grant holder (body %s)", recorder.Body.String())
	}
	if len(authorized) != 1 || authorized[0].Environment != "env1" {
		t.Fatalf("authorized = %v, want [env1]", authorized)
	}
}

// TestFilterAuthorizedCrossApplicationAPIKeyUnderPolicy pins P2-005 round-2
// tests minor 2: the cross-application bind is hoisted above the any-access
// read, so a foreign key is denied WITHOUT any engine read — the gate is
// self-contained even when a misconfigured foreign grant row exists.
func TestFilterAuthorizedCrossApplicationAPIKeyUnderPolicy(t *testing.T) {
	keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		// A misconfigured foreign grant row must never reach the engine.
		grantKey(testAppID, keySubject): {"content.read"},
	}}
	markers := &fakeMarkerReader{}
	enforcer := newTestEnforcer(t, grants, markers, &fakeApplicationResolver{}, WithAntiEnumeration())
	foreign := authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME"))

	recorder := httptest.NewRecorder()
	_, ok := enforcer.FilterAuthorized(recorder, foreign,
		authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
	if ok {
		t.Fatal("FilterAuthorized ok = true for a foreign key under the policy, want false")
	}
	requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)

	recorder = httptest.NewRecorder()
	_, ok = enforcer.FilterAuthorizedRefs(recorder, foreign,
		authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1"}})
	if ok {
		t.Fatal("FilterAuthorizedRefs ok = true for a foreign key under the policy, want false")
	}
	requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)

	if grants.calls != 0 || markers.calls != 0 {
		t.Fatalf("engine reads for a foreign key = %d grants + %d markers, want 0 + 0 (bind hoisted above any-access)",
			grants.calls, markers.calls)
	}
}

func TestFilterAuthorizedApplications(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	grants := &fakeGrantReader{scopes: map[string][]string{
		// Environment- and namespace-scoped grants MUST list their
		// application — an application-scope action decision would wrongly
		// exclude them (round-1 F2c).
		grantKey("app-a", user): {"env:env1:content.read"},
		grantKey("app-b", user): {"ns:env1:ns1:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorizedApplications(recorder, authenticatedRequest(userIdentity("user-0001")),
		[]string{"app-a", "app-b", "app-c"})
	if !ok {
		t.Fatalf("FilterAuthorizedApplications ok = false (body %s)", recorder.Body.String())
	}
	if len(authorized) != 2 || authorized[0] != "app-a" || authorized[1] != "app-b" {
		t.Fatalf("authorized = %v, want [app-a app-b]", authorized)
	}

	// Instance administrator sees every application through the marker.
	adminEnforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{markers: map[string]bool{"user-admin": true}},
		&fakeApplicationResolver{})
	recorder = httptest.NewRecorder()
	authorized, ok = adminEnforcer.FilterAuthorizedApplications(recorder, authenticatedRequest(userIdentity("user-admin")),
		[]string{"app-a", "app-b", "app-c"})
	if !ok || len(authorized) != 3 {
		t.Fatalf("admin applications = %v, %t; want all three", authorized, ok)
	}

	// API-key identity: only its home application, even with a misconfigured
	// grant row in a foreign application.
	keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-0001"}
	keyGrants := &fakeGrantReader{scopes: map[string][]string{
		grantKey("app-a", keySubject): {"content.read"},
		grantKey("app-b", keySubject): {"content.read"}, // misconfigured foreign row
	}}
	keyEnforcer := newTestEnforcer(t, keyGrants, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder = httptest.NewRecorder()
	authorized, ok = keyEnforcer.FilterAuthorizedApplications(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-a")),
		[]string{"app-a", "app-b"})
	if !ok || len(authorized) != 1 || authorized[0] != "app-a" {
		t.Fatalf("api-key applications = %v, %t; want only the home application [app-a]", authorized, ok)
	}
}

// --- Single-resource and application gates ---

func TestAuthorizeSingleDefaultDenyMapping(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{})
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeSingle(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", "ns1")
	if ok {
		t.Fatal("AuthorizeSingle = true with no grants, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
}

func TestAuthorizeSingleAntiEnumeration(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithAntiEnumeration())
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeSingle(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", "ns1")
	if ok {
		t.Fatal("AuthorizeSingle = true with no grants, want false")
	}
	requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)
}

func TestAuthorizeSingleAllowed(t *testing.T) {
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}): {"env:env1:content.read"},
	}}
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{}, WithAntiEnumeration())
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeSingle(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", "ns1")
	if !ok {
		t.Fatalf("AuthorizeSingle = false with an environment grant (body %s)", recorder.Body.String())
	}
}

func TestAuthorizeSingleCrossApplicationAPIKey(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithAntiEnumeration())
	recorder := httptest.NewRecorder()
	ok := enforcer.AuthorizeSingle(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")),
		authz.ActionContentRead, testAppID, "env1", "ns1")
	if ok {
		t.Fatal("AuthorizeSingle = true for a cross-application API key, want false")
	}
	requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)
}

func TestResolveApplicationUniformNotFound(t *testing.T) {
	applications := &fakeApplicationResolver{apps: map[string]domain.Application{
		testAppSlug: {ID: testAppID, Slug: testAppSlug},
	}}
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, applications, WithAntiEnumeration())

	unknownRecorder := httptest.NewRecorder()
	if _, ok := enforcer.ResolveApplication(unknownRecorder, authenticatedRequest(userIdentity("user-0001")), "no-such-app"); ok {
		t.Fatal("ResolveApplication = true for an unknown slug, want false")
	}
	unknownEnvelope := requireError(t, unknownRecorder, http.StatusNotFound, CodeResourceNotFound)

	deniedRecorder := httptest.NewRecorder()
	if enforcer.AuthorizeSingle(deniedRecorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", "ns1") {
		t.Fatal("AuthorizeSingle = true with no grants, want false")
	}
	deniedEnvelope := requireError(t, deniedRecorder, http.StatusNotFound, CodeResourceNotFound)
	if deniedEnvelope.Message != unknownEnvelope.Message {
		t.Fatalf("denied message %q differs from unknown-application message %q; the responses must be indistinguishable",
			deniedEnvelope.Message, unknownEnvelope.Message)
	}

	resolverRecorder := httptest.NewRecorder()
	application, ok := enforcer.ResolveApplication(resolverRecorder, authenticatedRequest(userIdentity("user-0001")), testAppSlug)
	if !ok || application.ID != testAppID {
		t.Fatalf("ResolveApplication = %+v, %t; want the stored application", application, ok)
	}
}

// TestResolveApplicationCrossApplicationBind pins round-1 F1's second half:
// the API-key single-application bind applies AT RESOLUTION TIME — a
// cross-application key never receives the foreign application record.
func TestResolveApplicationCrossApplicationBind(t *testing.T) {
	applications := &fakeApplicationResolver{apps: map[string]domain.Application{
		testAppSlug: {ID: testAppID, Slug: testAppSlug},
	}}
	grants := &fakeGrantReader{}

	// Policy ON: fixed 404, indistinguishable from a missing application.
	enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications, WithAntiEnumeration())
	recorder := httptest.NewRecorder()
	if _, ok := enforcer.ResolveApplication(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")), testAppSlug); ok {
		t.Fatal("ResolveApplication = true for a cross-application key under the policy, want false")
	}
	requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)
	if grants.calls != 0 {
		t.Fatal("engine reached for a cross-application key at resolution time")
	}

	// Policy OFF: 403 permission_denied at resolution.
	plainEnforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications)
	recorder = httptest.NewRecorder()
	if _, ok := plainEnforcer.ResolveApplication(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")), testAppSlug); ok {
		t.Fatal("ResolveApplication = true for a cross-application key, want false")
	}
	requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
}

func TestAuthorizeApplicationShaping(t *testing.T) {
	applications := &fakeApplicationResolver{apps: map[string]domain.Application{
		testAppSlug: {ID: testAppID, Slug: testAppSlug},
	}}
	grants := &fakeGrantReader{scopes: map[string][]string{
		grantKey(testAppID, authz.Subject{Kind: authz.SubjectUser, ID: "user-manager"}): {"application.manage"},
	}}

	t.Run("unknown slug is 404 in both modes", func(t *testing.T) {
		for _, options := range [][]EnforcerOption{nil, {WithAntiEnumeration()}} {
			enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications, options...)
			recorder := httptest.NewRecorder()
			if _, ok := enforcer.AuthorizeApplication(recorder, authenticatedRequest(userIdentity("user-0001")), authz.ActionApplicationManage, "no-such-app"); ok {
				t.Fatal("AuthorizeApplication = true for an unknown slug")
			}
			requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)
		}
	})
	t.Run("unauthorized existing application: 403 without the policy", func(t *testing.T) {
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications)
		recorder := httptest.NewRecorder()
		if _, ok := enforcer.AuthorizeApplication(recorder, authenticatedRequest(userIdentity("user-0001")), authz.ActionApplicationManage, testAppSlug); ok {
			t.Fatal("AuthorizeApplication = true without grants")
		}
		requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	})
	t.Run("unauthorized existing application: 404 with the policy, indistinguishable from unknown", func(t *testing.T) {
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications, WithAntiEnumeration())
		deniedRecorder := httptest.NewRecorder()
		if _, ok := enforcer.AuthorizeApplication(deniedRecorder, authenticatedRequest(userIdentity("user-0001")), authz.ActionApplicationManage, testAppSlug); ok {
			t.Fatal("AuthorizeApplication = true without grants")
		}
		deniedEnvelope := requireError(t, deniedRecorder, http.StatusNotFound, CodeResourceNotFound)
		unknownRecorder := httptest.NewRecorder()
		if _, ok := enforcer.AuthorizeApplication(unknownRecorder, authenticatedRequest(userIdentity("user-0001")), authz.ActionApplicationManage, "no-such-app"); ok {
			t.Fatal("AuthorizeApplication = true for an unknown slug")
		}
		unknownEnvelope := requireError(t, unknownRecorder, http.StatusNotFound, CodeResourceNotFound)
		if deniedEnvelope.Message != unknownEnvelope.Message {
			t.Fatalf("denied message %q differs from unknown-slug message %q", deniedEnvelope.Message, unknownEnvelope.Message)
		}
	})
	t.Run("authorized application resolves", func(t *testing.T) {
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications)
		recorder := httptest.NewRecorder()
		application, ok := enforcer.AuthorizeApplication(recorder, authenticatedRequest(userIdentity("user-manager")), authz.ActionApplicationManage, testAppSlug)
		if !ok || application.ID != testAppID {
			t.Fatalf("AuthorizeApplication = %+v, %t; want the stored application (body %s)", application, ok, recorder.Body.String())
		}
	})
	t.Run("cross-application API key denied at resolution", func(t *testing.T) {
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, applications)
		recorder := httptest.NewRecorder()
		if _, ok := enforcer.AuthorizeApplication(recorder, authenticatedRequest(apiKeyIdentity("key-0001", "app-HOME")), authz.ActionApplicationManage, testAppSlug); ok {
			t.Fatal("AuthorizeApplication = true for a cross-application API key")
		}
		requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	})
}

// --- Round-1 tests minor 1: the 401 fail-closed invariant on EVERY gate ---

func TestGatesRequireIdentity(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{},
		&fakeApplicationResolver{apps: map[string]domain.Application{testAppSlug: {ID: testAppID, Slug: testAppSlug}}})
	bare := func() *http.Request { return httptest.NewRequest(http.MethodGet, "/v1/x", nil) }

	gates := map[string]func(w http.ResponseWriter, r *http.Request) bool{
		"AuthorizeDirect": func(w http.ResponseWriter, r *http.Request) bool {
			return enforcer.AuthorizeDirect(w, r, authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1", Namespace: "ns1"}})
		},
		"AuthorizeRequest": func(w http.ResponseWriter, r *http.Request) bool {
			return enforcer.AuthorizeRequest(w, r, authz.Request{Action: authz.ActionContentRead, ApplicationID: testAppID, Environment: "env1", Namespace: "ns1"})
		},
		"AuthorizeInstance": func(w http.ResponseWriter, r *http.Request) bool {
			return enforcer.AuthorizeInstance(w, r, authz.ActionAuditRead)
		},
		"FilterAuthorized": func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := enforcer.FilterAuthorized(w, r, authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
			return ok
		},
		"FilterAuthorizedRefs": func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := enforcer.FilterAuthorizedRefs(w, r, authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1"}})
			return ok
		},
		"FilterAuthorizedApplications": func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := enforcer.FilterAuthorizedApplications(w, r, []string{testAppID})
			return ok
		},
		"AuthorizeSingle": func(w http.ResponseWriter, r *http.Request) bool {
			return enforcer.AuthorizeSingle(w, r, authz.ActionContentRead, testAppID, "env1", "ns1")
		},
		"ResolveApplication": func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := enforcer.ResolveApplication(w, r, testAppSlug)
			return ok
		},
		"AuthorizeApplication": func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, testAppSlug)
			return ok
		},
	}
	for name, gate := range gates {
		recorder := httptest.NewRecorder()
		if gate(recorder, bare()) {
			t.Errorf("%s = true without an identity, want false", name)
		}
		requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationRequired)
	}
}

// --- Round-1 tests minor 2 + coherence minor: fault injection on every gate ---

func TestGateFaultInjection(t *testing.T) {
	newRequest := func() *http.Request { return authenticatedRequest(userIdentity("user-0001")) }

	t.Run("domain storage sentinel maps to 503 on every gate", func(t *testing.T) {
		grants := &fakeGrantReader{err: fmt.Errorf("read: %w", domain.ErrStorageUnavailable)}
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{},
			&fakeApplicationResolver{apps: map[string]domain.Application{testAppSlug: {ID: testAppID}}})
		checks := map[string]func(w http.ResponseWriter, r *http.Request){
			"AuthorizeDirect": func(w http.ResponseWriter, r *http.Request) {
				enforcer.AuthorizeDirect(w, r, authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1", Namespace: "ns1"}})
			},
			"AuthorizeRequest": func(w http.ResponseWriter, r *http.Request) {
				enforcer.AuthorizeRequest(w, r, authz.Request{Action: authz.ActionContentRead, ApplicationID: testAppID, Environment: "env1"})
			},
			"FilterAuthorized": func(w http.ResponseWriter, r *http.Request) {
				enforcer.FilterAuthorized(w, r, authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
			},
			"AuthorizeSingle": func(w http.ResponseWriter, r *http.Request) {
				enforcer.AuthorizeSingle(w, r, authz.ActionContentRead, testAppID, "env1", "ns1")
			},
			"AuthorizeApplication": func(w http.ResponseWriter, r *http.Request) {
				enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, testAppSlug)
			},
		}
		for name, check := range checks {
			recorder := httptest.NewRecorder()
			check(recorder, newRequest())
			requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
			_ = name
		}
	})

	t.Run("identity storage sentinel maps to 503 (marker reader)", func(t *testing.T) {
		// Round-1 coherence minor: writeInfrastructureError must match
		// identity.ErrStorageUnavailable — the engine's marker reader reads
		// identity data — not just the domain sentinel.
		markers := &fakeMarkerReader{err: fmt.Errorf("read marker: %w", identity.ErrStorageUnavailable)}
		enforcer := newTestEnforcer(t, &fakeGrantReader{}, markers, &fakeApplicationResolver{})
		recorder := httptest.NewRecorder()
		enforcer.AuthorizeSingle(recorder, newRequest(), authz.ActionContentRead, testAppID, "env1", "ns1")
		requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
	})

	t.Run("AuthorizeInstance fault injection via the marker read", func(t *testing.T) {
		// Round-2 spec M2: AuthorizeInstance was missing from the matrix
		// despite the ADR's "every gate" claim. An instance gate reads ONLY
		// the marker for a user subject (a non-administrator is denied before
		// any grant read), so the fault is injected through the marker reader
		// — a grant-reader fault can never fire on this gate.
		grants := &fakeGrantReader{}
		markers := &fakeMarkerReader{err: fmt.Errorf("read marker: %w", identity.ErrStorageUnavailable)}
		enforcer := newTestEnforcer(t, grants, markers, &fakeApplicationResolver{})
		recorder := httptest.NewRecorder()
		enforcer.AuthorizeInstance(recorder, newRequest(), authz.ActionAuditRead)
		requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
		if grants.calls != 0 {
			t.Fatal("instance gate read grants before the marker decision")
		}

		markers = &fakeMarkerReader{err: errors.New("boom")}
		enforcer = newTestEnforcer(t, &fakeGrantReader{}, markers, &fakeApplicationResolver{})
		recorder = httptest.NewRecorder()
		enforcer.AuthorizeInstance(recorder, newRequest(), authz.ActionAuditRead)
		requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
	})

	t.Run("resolver storage failure maps to 503 on resolution gates", func(t *testing.T) {
		applications := &fakeApplicationResolver{err: fmt.Errorf("read app: %w", domain.ErrStorageUnavailable)}
		enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, applications)
		recorder := httptest.NewRecorder()
		if _, ok := enforcer.ResolveApplication(recorder, newRequest(), testAppSlug); ok {
			t.Fatal("ResolveApplication = true on a storage failure")
		}
		requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
		recorder = httptest.NewRecorder()
		if _, ok := enforcer.AuthorizeApplication(recorder, newRequest(), authz.ActionApplicationManage, testAppSlug); ok {
			t.Fatal("AuthorizeApplication = true on a storage failure")
		}
		requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
	})

	t.Run("generic engine failure maps to 500 on the remaining gates", func(t *testing.T) {
		grants := &fakeGrantReader{err: errors.New("boom")}
		enforcer := newTestEnforcer(t, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
		recorder := httptest.NewRecorder()
		enforcer.AuthorizeRequest(recorder, newRequest(), authz.Request{Action: authz.ActionContentRead, ApplicationID: testAppID, Environment: "env1"})
		requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
		recorder = httptest.NewRecorder()
		enforcer.FilterAuthorizedRefs(recorder, newRequest(), authz.ActionContentRead, testAppID, []ResourceRef{{Environment: "env1"}})
		requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
		recorder = httptest.NewRecorder()
		enforcer.FilterAuthorizedApplications(recorder, newRequest(), []string{testAppID})
		requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
	})
}

// --- Round-1 F4: O(1) input reads per gate call, even uncached ---

func TestGateCallCountBatching(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	namespaces := make([]string, 500)
	templates := make([]ResourceRef, 500)
	scopes := make([]string, 500)
	for i := 0; i < 500; i++ {
		namespaces[i] = fmt.Sprintf("ns-%04d", i)
		templates[i] = ResourceRef{Environment: "env1", Namespace: namespaces[i]}
		scopes[i] = "ns:env1:" + namespaces[i] + ":content.read"
	}
	grants := &fakeGrantReader{scopes: map[string][]string{grantKey(testAppID, user): scopes}}
	markers := &fakeMarkerReader{}
	enforcer := newTestEnforcer(t, grants, markers, &fakeApplicationResolver{})

	// FilterAuthorized over 500 candidates: exactly ONE grant-scope read and
	// ONE marker read — not 500 pairs (round-1 F4).
	recorder := httptest.NewRecorder()
	authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", namespaces)
	if !ok || len(authorized) != 500 {
		t.Fatalf("FilterAuthorized = %d items, %t; want 500, true", len(authorized), ok)
	}
	if grants.calls != 1 {
		t.Fatalf("grant reads = %d for a 500-item filter, want exactly 1 (batched)", grants.calls)
	}
	if markers.calls != 1 {
		t.Fatalf("marker reads = %d for a 500-item filter, want exactly 1 (hoisted)", markers.calls)
	}

	// AuthorizeDirect over 500 resources: same O(1) guarantee.
	grants.calls = 0
	markers.calls = 0
	recorder = httptest.NewRecorder()
	if ok := enforcer.AuthorizeDirect(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, templates); !ok {
		t.Fatalf("AuthorizeDirect = false with full coverage (body %s)", recorder.Body.String())
	}
	if grants.calls != 1 || markers.calls != 1 {
		t.Fatalf("AuthorizeDirect reads = %d grants + %d markers for 500 resources, want 1 + 1", grants.calls, markers.calls)
	}
}

// TestGateCallCountAnyAccessPolicy pins the read count of the policy-ON
// any-access path (P2-005 round-2 perf minor 1): 2+2 uncached (the any-access
// read plus the filter batch re-reading through the uncached engine), 1+1
// cached-cold (the filter batch hits the cache the any-access read warmed),
// 0+0 warm (a second identical request serves entirely from cache).
func TestGateCallCountAnyAccessPolicy(t *testing.T) {
	user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
	newFixture := func(cached bool) (*Enforcer, *fakeGrantReader, *fakeMarkerReader) {
		grants := &fakeGrantReader{scopes: map[string][]string{
			grantKey(testAppID, user): {"ns:env1:ns1:content.read"},
		}}
		markers := &fakeMarkerReader{}
		var engineOptions []authz.EngineOption
		if cached {
			engineOptions = append(engineOptions, authz.WithCache())
		}
		engine := authz.NewEngine(grants, markers, engineOptions...)
		enforcer, err := NewEnforcer(engine, &fakeApplicationResolver{}, WithAntiEnumeration())
		if err != nil {
			t.Fatalf("NewEnforcer: %v", err)
		}
		return enforcer, grants, markers
	}
	list := func(enforcer *Enforcer) {
		recorder := httptest.NewRecorder()
		authorized, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-0001")),
			authz.ActionContentRead, testAppID, "env1", []string{"ns1", "ns2"})
		if !ok || len(authorized) != 1 || authorized[0] != "ns1" {
			t.Fatalf("FilterAuthorized = %v, %t; want [ns1], true (body %s)", authorized, ok, recorder.Body.String())
		}
	}

	t.Run("uncached: 2 grant + 2 marker reads", func(t *testing.T) {
		enforcer, grants, markers := newFixture(false)
		list(enforcer)
		if grants.calls != 2 || markers.calls != 2 {
			t.Fatalf("reads = %d grants + %d markers, want 2 + 2 (any-access read + filter batch)", grants.calls, markers.calls)
		}
	})

	t.Run("cached cold: 1 + 1; warm: 0 + 0 new", func(t *testing.T) {
		enforcer, grants, markers := newFixture(true)
		list(enforcer)
		if grants.calls != 1 || markers.calls != 1 {
			t.Fatalf("cold reads = %d grants + %d markers, want 1 + 1 (filter batch hits the warmed cache)", grants.calls, markers.calls)
		}
		list(enforcer)
		if grants.calls != 1 || markers.calls != 1 {
			t.Fatalf("warm reads = %d grants + %d markers, want still 1 + 1 (0 new reads)", grants.calls, markers.calls)
		}
	})

	t.Run("stranger under policy: 1 + 1 and the filter never runs", func(t *testing.T) {
		enforcer, grants, markers := newFixture(false)
		recorder := httptest.NewRecorder()
		_, ok := enforcer.FilterAuthorized(recorder, authenticatedRequest(userIdentity("user-stranger")),
			authz.ActionContentRead, testAppID, "env1", []string{"ns1"})
		if ok {
			t.Fatal("stranger listing ok = true under the policy, want false")
		}
		requireError(t, recorder, http.StatusNotFound, CodeResourceNotFound)
		if grants.calls != 1 || markers.calls != 1 {
			t.Fatalf("stranger reads = %d grants + %d markers, want 1 + 1 (any-access only)", grants.calls, markers.calls)
		}
	})
}

// --- Context and envelope invariants ---

func TestIdentityContextRoundTrip(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	if _, ok := IdentityFromContext(request.Context()); ok {
		t.Fatal("identity present on a bare request")
	}
	if _, ok := SubjectFromContext(request.Context()); ok {
		t.Fatal("subject present on a bare request")
	}
	want := Identity{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}}
	request = withIdentity(request, want)
	got, ok := IdentityFromContext(request.Context())
	if !ok || got != want {
		t.Fatalf("IdentityFromContext = %+v, %t; want %+v, true", got, ok, want)
	}
	subject, ok := SubjectFromContext(request.Context())
	if !ok || subject != want.Subject {
		t.Fatalf("SubjectFromContext = %+v, %t; want %+v, true", subject, ok, want.Subject)
	}
	// A zero identity must not validate as authenticated (fail closed).
	zero := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/x", nil), Identity{})
	if _, ok := IdentityFromContext(zero.Context()); ok {
		t.Fatal("zero identity validated as authenticated")
	}
	// Round-1 tests minor 7: a malformed subject is rejected on read even if
	// it was somehow injected into the context.
	malformed := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/x", nil),
		Identity{Subject: authz.Subject{Kind: "forged-kind", ID: "user-0001"}})
	if _, ok := IdentityFromContext(malformed.Context()); ok {
		t.Fatal("malformed subject kind validated as authenticated")
	}
	badID := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/x", nil),
		Identity{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "not valid!"}})
	if _, ok := IdentityFromContext(badID.Context()); ok {
		t.Fatal("malformed subject ID validated as authenticated")
	}
}

func TestErrorEnvelopeOmitsRequestData(t *testing.T) {
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithAntiEnumeration())
	recorder := httptest.NewRecorder()
	request := authenticatedRequest(userIdentity("user-0001"))
	enforcer.AuthorizeSingle(recorder, request, authz.ActionContentRead, testAppID, "secret-env", "secret-ns")
	body := recorder.Body.String()
	for _, leaked := range []string{"secret-env", "secret-ns", testAppID, "user-0001"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("error envelope echoes request data %q: %s", leaked, body)
		}
	}
}

// --- Round-1 perf minor 3: benchmarks ---

func BenchmarkFilterAuthorized(b *testing.B) {
	for _, size := range []int{10, 100, 1000} {
		user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
		namespaces := make([]string, size)
		scopes := make([]string, size)
		for i := 0; i < size; i++ {
			namespaces[i] = fmt.Sprintf("ns-%04d", i)
			scopes[i] = "ns:env1:" + namespaces[i] + ":content.read"
		}
		grants := &fakeGrantReader{scopes: map[string][]string{grantKey(testAppID, user): scopes}}
		enforcer := newTestEnforcer(b, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
		request := authenticatedRequest(userIdentity("user-0001"))
		b.Run(fmt.Sprintf("n=%d", size), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				recorder := httptest.NewRecorder()
				if _, ok := enforcer.FilterAuthorized(recorder, request, authz.ActionContentRead, testAppID, "env1", namespaces); !ok {
					b.Fatal("filter failed")
				}
			}
		})
	}
}

func BenchmarkAuthorizeDirect(b *testing.B) {
	for _, size := range []int{10, 100, 1000} {
		user := authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}
		refs := make([]ResourceRef, size)
		scopes := make([]string, size)
		for i := 0; i < size; i++ {
			refs[i] = ResourceRef{Environment: "env1", Namespace: fmt.Sprintf("ns-%04d", i)}
			scopes[i] = "ns:env1:" + refs[i].Namespace + ":content.read"
		}
		grants := &fakeGrantReader{scopes: map[string][]string{grantKey(testAppID, user): scopes}}
		enforcer := newTestEnforcer(b, grants, &fakeMarkerReader{}, &fakeApplicationResolver{})
		request := authenticatedRequest(userIdentity("user-0001"))
		b.Run(fmt.Sprintf("n=%d", size), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				recorder := httptest.NewRecorder()
				if !enforcer.AuthorizeDirect(recorder, request, authz.ActionContentRead, testAppID, refs) {
					b.Fatal("direct gate failed")
				}
			}
		})
	}
}
