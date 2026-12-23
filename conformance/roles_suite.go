package conformance

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// RolesSuite is the executable mapping for `make conformance SUITE=roles`
// (implementation plan P2-002, REQ AUTH-004, API-008). It runs the custom
// role and direct-grant stack — the P2-002 domain role store, the
// role-expanded grant reader, and the idempotent access service — against
// the real production migrations (0003 role tables, 0012 role grants) on
// every selected backend leg: user assignment, direct grants, template
// creation, role editing, immediate revocation through the decision-input
// cache, cross-application isolation, scope-vocabulary validation, and the
// API-008 contract (concurrent single-flight replay, payload-mismatch 409,
// recorded-failure replay, expiry 410 without re-execution).
func RolesSuite() Suite {
	return Suite{
		Name: "roles",
		Cases: []Case{
			{Name: "user_assignment", Requirements: []string{"AUTH-004"}, Run: rolesUserAssignment},
			{Name: "direct_grant", Requirements: []string{"AUTH-004"}, Run: rolesDirectGrant},
			{Name: "template_creation", Requirements: []string{"AUTH-004", "AUTH-005"}, Run: rolesTemplateCreation},
			{Name: "role_editing", Requirements: []string{"AUTH-004"}, Run: rolesRoleEditing},
			{Name: "immediate_revocation", Requirements: []string{"AUTH-004", "AUTH-002"}, Run: rolesImmediateRevocation},
			{Name: "cross_application_isolation", Requirements: []string{"AUTH-004"}, Run: rolesCrossApplicationIsolation},
			{Name: "scope_validation", Requirements: []string{"AUTH-003", "AUTH-004"}, Run: rolesScopeValidation},
			{Name: "concurrent_replay", Requirements: []string{"API-008"}, Run: rolesConcurrentReplay},
			{Name: "payload_mismatch", Requirements: []string{"API-008"}, Run: rolesPayloadMismatch},
			{Name: "scope_isolation", Requirements: []string{"API-008"}, Run: rolesScopeIsolation},
			{Name: "recorded_failure_replay", Requirements: []string{"API-008"}, Run: rolesRecordedFailureReplay},
			{Name: "expiry", Requirements: []string{"API-008"}, Run: rolesExpiry},
		},
	}
}

// rolesUserAssignment proves user role assignment end to end on the leg
// backend: a role bundles scoped grants, assigning it to an existing user
// grants those scopes through the engine's allow union immediately, a
// duplicate assignment records a 409 outcome, and unassignment revokes.
func rolesUserAssignment(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "assignee@example.test")
	subject := userSubject(user)
	read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "viewer", "Viewer", ""); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if _, err := fixture.access.AddRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentRead); err != nil {
		t.Fatalf("AddRoleGrant: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "before assignment")

	result, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer")
	if err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Fatalf("AssignRole = %+v, want first-execution 200", result)
	}
	requireAllowed(t, fixture.authorize(t, read), "after assignment")

	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, user.ID)
	if err != nil || len(assignments) != 1 || assignments[0].RoleSlug != "viewer" {
		t.Errorf("assignments = %+v, %v; want exactly the viewer assignment", assignments, err)
	}

	// A duplicate assignment under a fresh key records a 409 outcome.
	duplicate, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer")
	if err != nil {
		t.Fatalf("duplicate AssignRole: %v", err)
	}
	if duplicate.Status != 409 || duplicate.Replayed {
		t.Errorf("duplicate AssignRole = %+v, want first-execution 409", duplicate)
	}

	// Assigning a missing role or a missing user records a 404 outcome.
	for name, target := range map[string]string{"missing role": "no-such-role", "missing user": ""} {
		userID := user.ID
		roleSlug := "viewer"
		if name == "missing role" {
			roleSlug = target
		} else {
			userID = "01MISSING0000000000000001"
		}
		result, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), userID, roleSlug)
		if err != nil {
			t.Fatalf("AssignRole(%s): %v", name, err)
		}
		if result.Status != 404 {
			t.Errorf("AssignRole(%s) = %+v, want 404", name, result)
		}
	}

	if _, err := fixture.access.UnassignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("UnassignRole: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "after unassignment")
}

// rolesDirectGrant proves direct user grants work independently of roles on
// the leg backend: issuance grants the scope immediately, a duplicate
// records a 409 outcome, and revocation removes it immediately.
func rolesDirectGrant(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "direct@example.test")
	subject := userSubject(user)
	write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	result, err := fixture.access.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.Scope("ns:prod:backend:content.write"))
	if err != nil {
		t.Fatalf("GrantDirect: %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Fatalf("GrantDirect = %+v, want first-execution 200", result)
	}
	requireAllowed(t, fixture.authorize(t, write), "after direct grant")
	// The namespace-scoped grant never satisfies a whole-environment
	// requirement (AUTH-003 inheritance, fail closed).
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod"}), "namespace grant must not cover the whole environment")

	duplicate, err := fixture.access.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.Scope("ns:prod:backend:content.write"))
	if err != nil {
		t.Fatalf("duplicate GrantDirect: %v", err)
	}
	if duplicate.Status != 409 {
		t.Errorf("duplicate GrantDirect = %+v, want 409", duplicate)
	}

	if _, err := fixture.access.RevokeDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.Scope("ns:prod:backend:content.write")); err != nil {
		t.Fatalf("RevokeDirect: %v", err)
	}
	requireDenied(t, fixture.authorize(t, write), "after revocation")
	// Revoking a grant that does not exist records a 404 outcome.
	missing, err := fixture.access.RevokeDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.Scope("ns:prod:backend:content.write"))
	if err != nil {
		t.Fatalf("RevokeDirect(missing): %v", err)
	}
	if missing.Status != 404 {
		t.Errorf("RevokeDirect(missing) = %+v, want 404", missing)
	}
}

// rolesTemplateCreation proves the Viewer/Translator/Maintainer/Owner
// templates stamp their initial grant sets at creation and remain creation
// templates, not fixed restrictions: a stamped role is edited like any
// other role, and the Maintainer template deliberately excludes the
// separate access.manage grant (AUTH-005).
func rolesTemplateCreation(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	appID := application.ID

	wantCounts := map[string]int{"viewer": 1, "translator": 3, "maintainer": 8, "owner": 9}
	for template, want := range wantCounts {
		if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), template, template, template); err != nil {
			t.Fatalf("CreateRole(%s): %v", template, err)
		}
		grants, err := fixture.roles.ListGrants(bg, appID, template)
		if err != nil {
			t.Fatalf("ListGrants(%s): %v", template, err)
		}
		if len(grants) != want {
			t.Errorf("template %s stamped %d grants, want %d", template, len(grants), want)
		}
	}

	// An unknown template is a request-validation failure before the
	// idempotency flow.
	_, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "superuser", "Superuser", "superuser")
	var validationErr *access.ValidationError
	if !errors.As(err, &validationErr) {
		t.Errorf("unknown template error = %v, want *access.ValidationError", err)
	}

	// Templates are not restrictions: the viewer role gains a write grant
	// and loses its read grant exactly like a hand-built role.
	if _, err := fixture.access.AddRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentWrite); err != nil {
		t.Fatalf("AddRoleGrant on templated role: %v", err)
	}
	if _, err := fixture.access.RemoveRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentRead); err != nil {
		t.Fatalf("RemoveRoleGrant on templated role: %v", err)
	}
	grants, err := fixture.roles.ListGrants(bg, appID, "viewer")
	if err != nil || len(grants) != 1 || grants[0].Scope != domain.ScopeContentWrite {
		t.Errorf("edited viewer grants = %+v, %v; want only content.write", grants, err)
	}

	// The owner template confers every application capability but no
	// instance powers; the maintainer template excludes access.manage.
	owner := fixture.createUser(t, "owner@example.test")
	maintainer := fixture.createUser(t, "maintainer@example.test")
	if _, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), owner.ID, "owner"); err != nil {
		t.Fatalf("AssignRole(owner): %v", err)
	}
	if _, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), maintainer.ID, "maintainer"); err != nil {
		t.Fatalf("AssignRole(maintainer): %v", err)
	}
	ownerSubject := userSubject(owner)
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: ownerSubject, Action: authz.ActionAccessManage, ApplicationID: appID}), "owner access.manage")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: ownerSubject, Action: authz.ActionCreateApplication, Instance: true}), "owner has no instance powers")
	maintainerSubject := userSubject(maintainer)
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: maintainerSubject, Action: authz.ActionStructureManage, ApplicationID: appID}), "maintainer structure.manage")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: maintainerSubject, Action: authz.ActionAccessManage, ApplicationID: appID}), "maintainer must not hold the separate access.manage grant")
}

// rolesRoleEditing proves editing a role's grant set and deleting a role
// change every assignee's effective access immediately on the leg backend.
func rolesRoleEditing(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "editor@example.test")
	subject := userSubject(user)
	write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
	read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "editor", "Editor", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if _, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "editor"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "viewer template read")
	requireDenied(t, fixture.authorize(t, write), "viewer template has no write")

	if _, err := fixture.access.AddRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "editor", domain.ScopeContentWrite); err != nil {
		t.Fatalf("AddRoleGrant: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, write), "after adding write to the role")

	if _, err := fixture.access.RemoveRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "editor", domain.ScopeContentWrite); err != nil {
		t.Fatalf("RemoveRoleGrant: %v", err)
	}
	requireDenied(t, fixture.authorize(t, write), "after removing write from the role")

	// Deleting the role cascades to its grants and assignments.
	if _, err := fixture.access.DeleteRole(bg, caller, "acme", ctx.NextULID().String(), "editor"); err != nil {
		t.Fatalf("DeleteRole: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "after role deletion")
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, user.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments after role deletion = %+v, %v; want none (cascade)", assignments, err)
	}
}

// rolesImmediateRevocation proves revocation is immediate even with the
// engine's decision-input cache enabled: the access service invalidates the
// target subject (assignment and direct-grant mutations) or the whole
// application (role definition mutations) after the commit, so the very
// next evaluation reflects the revocation (AUTH-002 cache invalidation,
// AUTH-004 immediate revocation).
func rolesImmediateRevocation(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "revoke@example.test")
	subject := userSubject(user)
	read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	// Direct grant: allow (cached), revoke through the service, deny on the
	// very next evaluation.
	if _, err := fixture.access.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantDirect: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "direct grant allow (primes the cache)")
	requireAllowed(t, fixture.authorize(t, read), "cached allow")
	if _, err := fixture.access.RevokeDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeDirect: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "revocation must deny immediately despite the warm cache")

	// Role assignment: allow (cached), unassign through the service, deny.
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if _, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "role assignment allow (primes the cache)")
	if _, err := fixture.access.UnassignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("UnassignRole: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "unassignment must deny immediately despite the warm cache")

	// Role grant removal: application-wide invalidation flips every
	// assignee.
	if _, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("re-AssignRole: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "re-assignment allow (primes the cache)")
	if _, err := fixture.access.RemoveRoleGrant(bg, caller, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentRead); err != nil {
		t.Fatalf("RemoveRoleGrant: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "role grant removal must deny immediately despite the warm cache")
}

// rolesCrossApplicationIsolation proves roles are application-scoped on the
// leg backend: a role defined in one application cannot be assigned in
// another, and an assignment grants nothing outside its application.
func rolesCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	appA := fixture.createApplication(t, "app-a")
	appB := fixture.createApplication(t, "app-b")
	caller := fixture.caller()
	user := fixture.createUser(t, "isolated@example.test")
	subject := userSubject(user)

	if _, err := fixture.access.CreateRole(bg, caller, "app-a", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	cross, err := fixture.access.AssignRole(bg, caller, "app-b", ctx.NextULID().String(), user.ID, "viewer")
	if err != nil {
		t.Fatalf("cross-application AssignRole: %v", err)
	}
	if cross.Status != 404 {
		t.Errorf("cross-application AssignRole = %+v, want 404 (role absent in app-b)", cross)
	}
	if _, err := fixture.access.AssignRole(bg, caller, "app-a", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appA.ID, Environment: "prod", Namespace: "backend"}), "assignment grants in its application")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appB.ID, Environment: "prod", Namespace: "backend"}), "assignment grants nothing in another application")
}

// rolesScopeValidation proves grant issuance enforces the ADR-0028
// vocabulary level rules BEFORE the idempotency flow on the leg backend: a
// mis-leveled or unknown scope is a request-validation failure that creates
// no idempotency record, so the same key remains usable for a valid
// payload.
func rolesScopeValidation(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "scope@example.test")
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "editor", "Editor", ""); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}

	key := ctx.NextULID().String()
	// Management capabilities exist only at application scope (ADR-0028).
	_, err := fixture.access.AddRoleGrant(bg, caller, "acme", key, "editor", domain.Scope("env:prod:access.manage"))
	var validationErr *access.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("mis-leveled scope error = %v, want *access.ValidationError", err)
	}
	// No record was created: the same key with a valid payload executes.
	result, err := fixture.access.AddRoleGrant(bg, caller, "acme", key, "editor", domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("AddRoleGrant(valid) after rejection: %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Errorf("AddRoleGrant(valid) = %+v, want first-execution 200", result)
	}

	for _, scope := range []domain.Scope{
		"content.delete",                   // unknown capability
		"env:prod:content.read:extra",      // malformed segment count
		"ns:prod:backend:structure.manage", // management capability at namespace scope
		"not a scope",                      // invalid shape
	} {
		if _, err := fixture.access.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), user.ID, scope); !errors.As(err, &validationErr) {
			t.Errorf("GrantDirect(%q) error = %v, want *access.ValidationError", scope, err)
		}
	}
}

// rolesConcurrentReplay proves concurrent identical role mutations
// single-flight on the leg backend through the shared API-008 primitive:
// exactly one execution, every other caller waits and replays the original
// result, and exactly one assignment row exists.
func rolesConcurrentReplay(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "concurrent@example.test")
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	key := ctx.NextULID().String()

	const callers = 8
	var replays int64
	var failures int64
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			result, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "viewer")
			if err != nil {
				atomic.AddInt64(&failures, 1)
				t.Errorf("AssignRole: %v", err)
				return
			}
			if result.Replayed {
				atomic.AddInt64(&replays, 1)
			}
		}()
	}
	wg.Wait()
	if failures != 0 {
		t.Errorf("failures = %d", failures)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d (exactly one leader execution)", replays, callers-1)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, user.ID)
	if err != nil || len(assignments) != 1 {
		t.Errorf("assignments = %+v, %v; want exactly 1 (single-flight)", assignments, err)
	}
}

// rolesPayloadMismatch proves the same scoped ULID with a different
// canonical payload hash returns 409 idempotency_payload_mismatch and never
// executes the mutation (API-008).
func rolesPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "mismatch@example.test")
	other := fixture.createUser(t, "other@example.test")
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	key := ctx.NextULID().String()
	if _, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	// Same key, same operation and application scope, different target
	// user: the canonical payload hash differs.
	_, err := fixture.access.AssignRole(bg, caller, "acme", key, other.ID, "viewer")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, other.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments for the mismatched payload = %+v, %v; want none (never executed)", assignments, err)
	}
}

// rolesScopeIsolation proves the same ULID is independent across application
// scopes at the roles-service level (P2-002 review F4c): one key assigns a
// role in two different applications, each execution is independent, and
// each replays only its own record (API-008 subject+operation+application
// uniqueness).
func rolesScopeIsolation(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	appA := fixture.createApplication(t, "app-a")
	appB := fixture.createApplication(t, "app-b")
	caller := fixture.caller()
	user := fixture.createUser(t, "scope-isolation@example.test")
	for _, app := range []string{"app-a", "app-b"} {
		if _, err := fixture.access.CreateRole(bg, caller, app, ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
			t.Fatalf("CreateRole(%s): %v", app, err)
		}
	}
	key := ctx.NextULID().String()
	// The same ULID assigns the role in both applications: independent
	// records, both first-execution.
	for _, app := range []string{"app-a", "app-b"} {
		result, err := fixture.access.AssignRole(bg, caller, app, key, user.ID, "viewer")
		if err != nil {
			t.Fatalf("AssignRole(%s): %v", app, err)
		}
		if result.Replayed || result.Status != 200 {
			t.Errorf("AssignRole(%s) = %+v, want first-execution 200 (scopes are independent)", app, result)
		}
	}
	// Each application replays its own record, not the other's.
	for _, app := range []string{"app-a", "app-b"} {
		result, err := fixture.access.AssignRole(bg, caller, app, key, user.ID, "viewer")
		if err != nil {
			t.Fatalf("replay AssignRole(%s): %v", app, err)
		}
		if !result.Replayed || result.Status != 200 {
			t.Errorf("replay AssignRole(%s) = %+v, want replayed 200", app, result)
		}
	}
	for _, app := range []domain.Application{appA, appB} {
		assignments, err := fixture.roles.ListAssignmentsForUser(bg, app.ID, user.ID)
		if err != nil || len(assignments) != 1 {
			t.Errorf("assignments in %s = %+v, %v; want exactly 1", app.Slug, assignments, err)
		}
	}
}

// rolesRecordedFailureReplay proves a domain-state failure is recorded as a
// known-failure outcome and replayed on the leg backend: a same-key retry
// replays the original 404 even after the role is created — an intentional
// retry requires a fresh ULID (API-008, ADR-0019).
func rolesRecordedFailureReplay(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "failure@example.test")
	key := ctx.NextULID().String()

	first, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "late-role")
	if err != nil {
		t.Fatalf("AssignRole(missing role): %v", err)
	}
	if first.Status != 404 || first.Replayed {
		t.Fatalf("first = %+v, want first-execution 404", first)
	}
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "late-role", "Late Role", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	second, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "late-role")
	if err != nil {
		t.Fatalf("retry AssignRole: %v", err)
	}
	if !second.Replayed || second.Status != 404 {
		t.Errorf("retry = %+v, want replayed 404 (recorded failure is not re-executed)", second)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, user.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments = %+v, %v; want none", assignments, err)
	}
	third, err := fixture.access.AssignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "late-role")
	if err != nil {
		t.Fatalf("fresh-key AssignRole: %v", err)
	}
	if third.Status != 200 || third.Replayed {
		t.Errorf("fresh-key AssignRole = %+v, want first-execution 200", third)
	}
}

// rolesExpiry proves the 410 boundary on the leg backend for role
// mutations: expiry derives from the ULID timestamp with an inclusive
// now >= expiry boundary, a retry just before the boundary replays, and at
// the boundary the key is rejected with 410 idempotency_key_expired without
// re-executing the mutation (API-008).
func rolesExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_002Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	caller := fixture.caller()
	user := fixture.createUser(t, "expiry@example.test")
	if _, err := fixture.access.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	key := ctx.NextULID().String()
	if _, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// One instant before the boundary still replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	result, err := fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "viewer")
	if err != nil || !result.Replayed {
		t.Errorf("just before expiry = %+v, %v; want replay", result, err)
	}
	// Exactly at the boundary: 410 without re-execution.
	ctx.Clock.Set(expiry)
	_, err = fixture.access.AssignRole(bg, caller, "acme", key, user.ID, "viewer")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
		t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
	}
	// Unassignment with a fresh key still works after the expired key is
	// rejected, proving the rejection wrote nothing.
	ctx.Clock.Set(expiry)
	if _, err := fixture.access.UnassignRole(bg, caller, "acme", ctx.NextULID().String(), user.ID, "viewer"); err != nil {
		t.Fatalf("UnassignRole after expiry: %v", err)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, application.ID, user.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments = %+v, %v; want none after unassignment", assignments, err)
	}
}
