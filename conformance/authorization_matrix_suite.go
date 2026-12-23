package conformance

import (
	"context"
	"fmt"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
)

// AuthorizationMatrixSuite is the executable mapping for both
// `make conformance SUITE=authorization_matrix` and
// `make security SUITE=authorization_matrix` (implementation plan P2-001,
// REQ AUTH-002, AUTH-003, AUTH-010). It runs the P2-001 authorization engine
// against the real production migrations and the real P1-003/P1-006 stores on
// every selected backend leg: default-deny, allow union, read/write
// independence, scope inheritance, every AUTH-003 matrix action check, cache
// invalidation, the AUTH-010 instance-versus-application boundary, and
// P1-005 instance-administrator-marker enforcement.
//
// The same suite serves both verification kinds because the plan assigns
// both commands the same evidence (the instance-vs-application boundary and
// marker enforcement); the wrapper scripts select the envelope kind.
func AuthorizationMatrixSuite() Suite {
	return Suite{
		Name: "authorization_matrix",
		Cases: []Case{
			{Name: "default_deny", Requirements: []string{"AUTH-002"}, Run: authorizationMatrixDefaultDeny},
			{Name: "grant_union", Requirements: []string{"AUTH-002"}, Run: authorizationMatrixGrantUnion},
			{Name: "read_write_independence", Requirements: []string{"AUTH-002", "AUTH-003"}, Run: authorizationMatrixReadWriteIndependence},
			{Name: "scope_inheritance", Requirements: []string{"AUTH-003"}, Run: authorizationMatrixScopeInheritance},
			{Name: "action_checks", Requirements: []string{"AUTH-003"}, Run: authorizationMatrixActionChecks},
			{Name: "cache_invalidation", Requirements: []string{"AUTH-002"}, Run: authorizationMatrixCacheInvalidation},
			{Name: "instance_administrator_boundary", Requirements: []string{"AUTH-010"}, Run: authorizationMatrixInstanceBoundary},
			{Name: "marker_enforcement", Requirements: []string{"AUTH-010"}, Run: authorizationMatrixMarkerEnforcement},
			{Name: "access_admin_no_instance_powers", Requirements: []string{"AUTH-010"}, Run: authorizationMatrixAccessAdminNoInstancePowers},
			{Name: "initial_owner_full_grants_no_instance", Requirements: []string{"AUTH-010"}, Run: authorizationMatrixInitialOwner},
		},
	}
}

// authorizationMatrixDefaultDeny proves authorization is default deny on the
// leg backend: users and API-key subjects with no grants are denied every
// matrix action, including instance-scoped ones.
func authorizationMatrixDefaultDeny(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "deny@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)

	requests := []authz.Request{
		{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
		{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
		{Subject: subject, Action: authz.ActionAutoTranslate, ApplicationID: application.ID, Environment: "prod", Namespaces: []string{"backend"}},
		{Subject: subject, Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
		{Subject: subject, Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
		{Subject: subject, Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"},
		{Subject: subject, Action: authz.ActionStructureManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionApplicationManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionAccessManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionAuditRead, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionCreateApplication, Instance: true},
		{Subject: subject, Action: authz.ActionAuditRead, Instance: true},
		{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-1"}, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod"},
	}
	for _, request := range requests {
		decision, err := fixture.engine.Authorize(context.Background(), request)
		if err != nil {
			t.Fatalf("Authorize(%s): %v", request.Action, err)
		}
		if decision.Allowed || decision.Reason != "default_deny" {
			t.Errorf("Authorize(%s, instance=%t) = %+v, want default_deny", request.Action, request.Instance, decision)
		}
	}
}

// authorizationMatrixGrantUnion proves multiple allow grants union: neither
// grant alone satisfies auto-translate, but together with the third they do.
func authorizationMatrixGrantUnion(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "union@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	request := authz.Request{Subject: subject, Action: authz.ActionAutoTranslate, ApplicationID: application.ID, Environment: "prod", Namespaces: []string{"backend"}}

	// Each pair of the three required capabilities alone is insufficient.
	for _, scopes := range [][]string{
		{"ns:prod:backend:content.read", "ns:prod:backend:content.write"},
		{"ns:prod:backend:content.read", "ns:prod:backend:content.auto-translate"},
		{"ns:prod:backend:content.write", "ns:prod:backend:content.auto-translate"},
	} {
		for _, scope := range scopes {
			fixture.grant(t, application.ID, user.ID, scope)
		}
		requireDenied(t, fixture.authorize(t, request), "partial grant set must deny")
		for _, scope := range scopes {
			if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope(scope)); err != nil {
				t.Fatalf("Revoke(%q): %v", scope, err)
			}
		}
	}
	// The union of all three allows.
	for _, scope := range []string{"ns:prod:backend:content.read", "ns:prod:backend:content.write", "ns:prod:backend:content.auto-translate"} {
		fixture.grant(t, application.ID, user.ID, scope)
	}
	requireAllowed(t, fixture.authorize(t, request), "union of all three capabilities")
}

// authorizationMatrixReadWriteIndependence proves read and write grants are
// independent (AUTH-002): neither implies the other.
func authorizationMatrixReadWriteIndependence(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "independent@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	fixture.grant(t, application.ID, user.ID, "env:prod:content.read")

	readRequest := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
	writeRequest := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
	requireAllowed(t, fixture.authorize(t, readRequest), "read grant allows read")
	requireDenied(t, fixture.authorize(t, writeRequest), "read grant must not imply write")

	if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope("env:prod:content.read")); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	fixture.grant(t, application.ID, user.ID, "env:prod:content.write")
	requireDenied(t, fixture.authorize(t, readRequest), "write grant must not imply read")
	requireAllowed(t, fixture.authorize(t, writeRequest), "write grant allows write")
}

// authorizationMatrixScopeInheritance proves the AUTH-003 inheritance paths:
// application grants include all descendants, environment grants include
// their namespaces, and namespace grants never satisfy wider requirements.
func authorizationMatrixScopeInheritance(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "inherit@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	nsRequest := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
	envRequest := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod"}

	// Namespace grant: covers exactly its namespace, not the whole
	// environment, not another namespace, not another environment.
	fixture.grant(t, application.ID, user.ID, "ns:prod:backend:content.read")
	requireAllowed(t, fixture.authorize(t, nsRequest), "namespace grant covers its namespace")
	requireDenied(t, fixture.authorize(t, envRequest), "namespace grant must not cover the whole environment")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "frontend"}), "namespace grant must not cover another namespace")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "staging", Namespace: "backend"}), "namespace grant must not cover another environment")

	// Environment grant: covers the whole environment and every namespace in
	// it, but not another environment and not application-wide reads.
	if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope("ns:prod:backend:content.read")); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	fixture.grant(t, application.ID, user.ID, "env:prod:content.read")
	requireAllowed(t, fixture.authorize(t, envRequest), "environment grant covers the whole environment")
	requireAllowed(t, fixture.authorize(t, nsRequest), "environment grant includes descendant namespaces")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "staging"}), "environment grant must not cover another environment")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID}), "environment grant must not cover application-wide reads")

	// Application grant: covers every descendant.
	if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope("env:prod:content.read")); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	fixture.grant(t, application.ID, user.ID, "content.read")
	requireAllowed(t, fixture.authorize(t, envRequest), "application grant covers environments")
	requireAllowed(t, fixture.authorize(t, nsRequest), "application grant covers namespaces")
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID}), "application grant covers application-wide reads")

	// Cross-application isolation: the grant says nothing about app2.
	other := fixture.createApplication(t, "other")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: other.ID, Environment: "prod"}), "grants must not cross applications")
}

// authorizationMatrixActionChecks exercises every remaining AUTH-003 matrix
// row with its allowed and denied scope combinations on the leg backend.
func authorizationMatrixActionChecks(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")

	type matrixCase struct {
		name    string
		scopes  []string
		request authz.Request
		want    bool
	}
	cases := []matrixCase{
		// Diff: read on the complete source and target request scope.
		{"diff env read both", []string{"env:staging:content.read", "env:prod:content.read"}, authz.Request{Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, true},
		{"diff missing target read", []string{"env:staging:content.read"}, authz.Request{Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, false},
		{"diff namespace grants insufficient for whole environments", []string{"ns:staging:backend:content.read", "ns:prod:backend:content.read"}, authz.Request{Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, false},
		// Copy: source read + target read + target copy.
		{"copy full environment grants", []string{"env:staging:content.read", "env:prod:content.read", "env:prod:environment.copy"}, authz.Request{Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, true},
		{"copy missing target copy grant", []string{"env:staging:content.read", "env:prod:content.read"}, authz.Request{Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, false},
		{"copy missing source read", []string{"env:prod:content.read", "env:prod:environment.copy"}, authz.Request{Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, false},
		{"copy application scope includes all environments", []string{"content.read", "environment.copy"}, authz.Request{Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"}, true},
		// Exact replace: target read + target write at environment scope plus
		// the exact-replace grant.
		{"exact replace full grants", []string{"env:prod:content.read", "env:prod:content.write", "env:prod:environment.exact-replace"}, authz.Request{Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"}, true},
		{"exact replace missing exact-replace grant", []string{"env:prod:content.read", "env:prod:content.write"}, authz.Request{Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"}, false},
		{"exact replace namespace grants insufficient", []string{"ns:prod:backend:content.read", "ns:prod:backend:content.write", "env:prod:environment.exact-replace"}, authz.Request{Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"}, false},
		// Separate management powers (AUTH-005 rows of the matrix).
		{"structure manage grant", []string{"structure.manage"}, authz.Request{Action: authz.ActionStructureManage, ApplicationID: application.ID}, true},
		{"structure manage denied to application manager", []string{"application.manage"}, authz.Request{Action: authz.ActionStructureManage, ApplicationID: application.ID}, false},
		{"application manage grant", []string{"application.manage"}, authz.Request{Action: authz.ActionApplicationManage, ApplicationID: application.ID}, true},
		{"application manage denied to access admin", []string{"access.manage"}, authz.Request{Action: authz.ActionApplicationManage, ApplicationID: application.ID}, false},
		{"access manage grant", []string{"access.manage"}, authz.Request{Action: authz.ActionAccessManage, ApplicationID: application.ID}, true},
		{"access manage denied to structure manager", []string{"structure.manage"}, authz.Request{Action: authz.ActionAccessManage, ApplicationID: application.ID}, false},
		{"audit read grant", []string{"audit.read"}, authz.Request{Action: authz.ActionAuditRead, ApplicationID: application.ID}, true},
		{"audit read denied to content reader", []string{"content.read"}, authz.Request{Action: authz.ActionAuditRead, ApplicationID: application.ID}, false},
		{"audit read application grant denies instance audit", []string{"audit.read"}, authz.Request{Action: authz.ActionAuditRead, Instance: true}, false},
	}
	for index, testCase := range cases {
		// Fresh user per case so grants never leak between cases.
		caseUser := fixture.createUser(t, fmt.Sprintf("matrix-%d@example.test", index))
		request := testCase.request
		request.Subject = userSubject(caseUser)
		for _, scope := range testCase.scopes {
			fixture.grant(t, application.ID, caseUser.ID, scope)
		}
		decision := fixture.authorize(t, request)
		if decision.Allowed != testCase.want {
			t.Errorf("%s: Allowed = %t, want %t (decision %+v)", testCase.name, decision.Allowed, testCase.want, decision)
		}
	}
}

// authorizationMatrixCacheInvalidation proves the AUTH-002 cache-invalidation
// contract on the leg backend: with the decision-input cache enabled, a
// revocation plus invalidation flips a prior allow to deny immediately, and
// marker changes take effect after invalidation.
func authorizationMatrixCacheInvalidation(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, true)
	user := fixture.createUser(t, "cache@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	fixture.grant(t, application.ID, user.ID, "content.read")
	request := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	requireAllowed(t, fixture.authorize(t, request), "initial cached allow")
	// Revoke in the store; the cache still serves the prior input until the
	// mutation path invalidates (which is exactly why invalidation is
	// required).
	if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope("content.read")); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, request), "cached input before invalidation")
	fixture.engine.InvalidateSubject(subject)
	requireDenied(t, fixture.authorize(t, request), "revocation after InvalidateSubject")

	// Marker changes take effect after invalidation too.
	createRequest := authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true}
	requireDenied(t, fixture.authorize(t, createRequest), "no marker")
	fixture.setInstanceAdministrator(t, ctx, user.ID, true)
	requireDenied(t, fixture.authorize(t, createRequest), "cached marker before invalidation")
	fixture.engine.InvalidateSubject(subject)
	requireAllowed(t, fixture.authorize(t, createRequest), "marker after InvalidateSubject")

	// InvalidateApplication drops one application's cached grants for every
	// subject and leaves other applications untouched.
	other := fixture.createUser(t, "cache-other@example.test")
	otherSubject := userSubject(other)
	fixture.grant(t, application.ID, other.ID, "content.read")
	otherApplication := fixture.createApplication(t, "other")
	fixture.grant(t, otherApplication.ID, other.ID, "content.read")
	appRequest := authz.Request{Subject: otherSubject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod"}
	otherRequest := authz.Request{Subject: otherSubject, Action: authz.ActionContentRead, ApplicationID: otherApplication.ID, Environment: "prod"}
	requireAllowed(t, fixture.authorize(t, appRequest), "app1 cached")
	requireAllowed(t, fixture.authorize(t, otherRequest), "app2 cached")
	if err := fixture.grants.Revoke(context.Background(), application.ID, other.ID, domain.Scope("content.read")); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	fixture.engine.InvalidateApplication(application.ID)
	requireDenied(t, fixture.authorize(t, appRequest), "app1 after InvalidateApplication")
	requireAllowed(t, fixture.authorize(t, otherRequest), "app2 untouched by InvalidateApplication")
}

// authorizationMatrixInstanceBoundary proves the AUTH-010 boundary on the
// leg backend: the instance administrator holds instance powers and full
// application access with zero grants; only instance administrators may
// create applications.
func authorizationMatrixInstanceBoundary(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	admin := fixture.createUser(t, "admin@example.test")
	fixture.setInstanceAdministrator(t, ctx, admin.ID, true)
	application := fixture.createApplication(t, "acme")
	adminSubject := userSubject(admin)

	// Instance powers.
	decision := fixture.authorize(t, authz.Request{Subject: adminSubject, Action: authz.ActionCreateApplication, Instance: true})
	if !decision.Allowed || decision.Reason != "instance_administrator" {
		t.Errorf("instance administrator create application: %+v", decision)
	}
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: adminSubject, Action: authz.ActionAuditRead, Instance: true}), "instance audit read")
	// Full application access for support and recovery with ZERO grants.
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: adminSubject, Action: authz.ActionAccessManage, ApplicationID: application.ID}), "instance administrator access manage")
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: adminSubject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}), "instance administrator content write")
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: adminSubject, Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"}), "instance administrator exact replace")

	// A non-administrator with every application grant still cannot create
	// applications.
	plain := fixture.createUser(t, "plain@example.test")
	for _, scope := range domain.FullApplicationGrantScopes() {
		fixture.grant(t, application.ID, plain.ID, string(scope))
	}
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: userSubject(plain), Action: authz.ActionCreateApplication, Instance: true}), "full application grants must not confer instance powers")
}

// authorizationMatrixMarkerEnforcement proves P2-001 enforces the P1-005
// instance-administrator marker read through the real user directory: the
// marker column flip changes engine decisions (after invalidation), and an
// unknown user fails closed.
func authorizationMatrixMarkerEnforcement(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, true)
	user := fixture.createUser(t, "marker@example.test")
	subject := userSubject(user)
	request := authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true}

	requireDenied(t, fixture.authorize(t, request), "marker false denies")
	fixture.setInstanceAdministrator(t, ctx, user.ID, true)
	fixture.engine.InvalidateSubject(subject)
	decision := fixture.authorize(t, request)
	if !decision.Allowed || decision.Reason != "instance_administrator" {
		t.Errorf("marker true must allow via instance_administrator: %+v", decision)
	}
	fixture.setInstanceAdministrator(t, ctx, user.ID, false)
	fixture.engine.InvalidateSubject(subject)
	requireDenied(t, fixture.authorize(t, request), "marker revoked denies again")

	// Unknown user IDs fail closed through the marker port.
	unknown := authz.Subject{Kind: authz.SubjectUser, ID: "01UNKNOWN0000000000000001"}
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: unknown, Action: authz.ActionCreateApplication, Instance: true}), "unknown user must fail closed")
}

// authorizationMatrixAccessAdminNoInstancePowers proves an application
// access administrator (access.manage) receives NO installation-wide powers
// and no cross-application powers (AUTH-010, AUTH-006 boundary).
func authorizationMatrixAccessAdminNoInstancePowers(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	accessAdmin := fixture.createUser(t, "access-admin@example.test")
	application := fixture.createApplication(t, "acme")
	otherApplication := fixture.createApplication(t, "other")
	fixture.grant(t, application.ID, accessAdmin.ID, "access.manage")
	subject := userSubject(accessAdmin)

	// Application access administration works in its own application...
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionAccessManage, ApplicationID: application.ID}), "access manage in own application")
	// ...but confers no instance powers...
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true}), "access admin must not create applications")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionAuditRead, Instance: true}), "access admin must not read instance audit")
	// ...and no cross-application powers.
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionAccessManage, ApplicationID: otherApplication.ID}), "access admin must not administer other applications")
}

// authorizationMatrixInitialOwner proves the P1-006 initial-Owner full-grant
// set satisfies every application-scope matrix row through the real engine
// while conferring no instance powers (DOM-003, AUTH-010).
func authorizationMatrixInitialOwner(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	owner := fixture.createUser(t, "owner@example.test")
	application := fixture.createApplication(t, "acme")
	if _, err := fixture.memberships.DesignateInitialOwner(context.Background(), application.ID, owner.ID); err != nil {
		t.Fatalf("DesignateInitialOwner: %v", err)
	}
	subject := userSubject(owner)
	for _, request := range []authz.Request{
		{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
		{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
		{Subject: subject, Action: authz.ActionAutoTranslate, ApplicationID: application.ID, Environment: "prod", Namespaces: []string{"backend"}},
		{Subject: subject, Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
		{Subject: subject, Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
		{Subject: subject, Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"},
		{Subject: subject, Action: authz.ActionStructureManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionApplicationManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionAccessManage, ApplicationID: application.ID},
		{Subject: subject, Action: authz.ActionAuditRead, ApplicationID: application.ID},
	} {
		requireAllowed(t, fixture.authorize(t, request), "initial Owner action "+string(request.Action))
	}
	// Full application grants but no instance grants (AUTH-010).
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true}), "initial Owner must not create applications")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionAuditRead, Instance: true}), "initial Owner must not read instance audit")
}
