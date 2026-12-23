package conformance

import (
	"context"
	"encoding/json"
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

// DelegationSuite is the executable mapping for `make security
// SUITE=delegation` (implementation plan P2-003, REQ AUTH-005, AUTH-006,
// API-008, OPS-004). It runs the P2-003 DelegationService — the safeguarded
// public surface over the nine access mutations — against the real
// production migrations on every selected backend leg: separate management
// powers, same-application delegation of scopes the caller does not hold,
// durable atomic audit of every delegation, cross-application and instance
// escalation denial, last-owner protection including a concurrent-removal
// race, and the API-008 contract (concurrent single-flight replay,
// payload-mismatch 409, expiry 410, authorize-before-replay ordering,
// recorded-failure replay).
func DelegationSuite() Suite {
	return Suite{
		Name: "delegation",
		Cases: []Case{
			{Name: "separate_management_powers", Requirements: []string{"AUTH-005"}, Run: delegationSeparateManagementPowers},
			{Name: "same_application_delegation", Requirements: []string{"AUTH-006"}, Run: delegationSameApplicationDelegation},
			{Name: "delegation_audited", Requirements: []string{"AUTH-006", "OPS-004"}, Run: delegationAudited},
			{Name: "cross_application_escalation_fails", Requirements: []string{"AUTH-006"}, Run: delegationCrossApplicationEscalation},
			{Name: "instance_escalation_fails", Requirements: []string{"AUTH-006", "AUTH-010"}, Run: delegationInstanceEscalation},
			{Name: "last_owner_protected", Requirements: []string{"AUTH-006"}, Run: delegationLastOwnerProtected},
			{Name: "last_owner_concurrent_removal", Requirements: []string{"AUTH-006"}, Run: delegationLastOwnerConcurrentRemoval},
			{Name: "concurrent_replay", Requirements: []string{"API-008"}, Run: delegationConcurrentReplay},
			{Name: "payload_mismatch", Requirements: []string{"API-008"}, Run: delegationPayloadMismatch},
			{Name: "expiry", Requirements: []string{"API-008"}, Run: delegationExpiry},
			{Name: "authorization_precedes_replay", Requirements: []string{"AUTH-006", "API-008"}, Run: delegationAuthorizationPrecedesReplay},
			{Name: "recorded_failure_replay", Requirements: []string{"API-008"}, Run: delegationRecordedFailureReplay},
			{Name: "all_mutation_success_paths", Requirements: []string{"AUTH-006", "OPS-004"}, Run: delegationAllMutationSuccessPaths},
			{Name: "missing_application_404", Requirements: []string{"AUTH-006", "API-008"}, Run: delegationMissingApplication},
		},
	}
}

// requireRejection asserts a non-recorded *access.RejectionError with the
// expected status and contract code.
func requireRejection(t *testing.T, err error, status int, code string) {
	t.Helper()
	var rejection *access.RejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("error = %v, want *access.RejectionError %d %s", err, status, code)
	}
	if rejection.Status != status || rejection.Code != code {
		t.Fatalf("rejection = %d %s, want %d %s", rejection.Status, rejection.Code, status, code)
	}
}

// summaryState decodes the state field of one canonical result summary.
func summaryState(t *testing.T, raw []byte) string {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode summary %q: %v", raw, err)
	}
	state, _ := object["state"].(string)
	return state
}

// requireLastOwnerResult asserts a removal-capable mutation's result was
// rejected by the last-owner guard: a recorded (non-replayed) 409 carrying
// the last_owner_protected summary state (P2-003 round-1 review, tests m3 —
// the summary state is asserted on every guard rejection, not just the
// first). The caller checks the surfaced error separately.
func requireLastOwnerResult(t *testing.T, result idempotency.Result, operation string) {
	t.Helper()
	if result.Status != 409 || result.Replayed {
		t.Errorf("%s(last owner) = %+v, want first-execution recorded 409", operation, result)
	}
	if state := summaryState(t, result.Summary); state != "last_owner_protected" {
		t.Errorf("%s rejection summary state = %q, want last_owner_protected", operation, state)
	}
}

// delegationSeparateManagementPowers proves AUTH-005 on the leg backend:
// application/settings/environment management (application.manage),
// namespace/language management (structure.manage), member/role/API-key
// administration (access.manage), and audit reading (audit.read) are
// distinct grants — holding one authorizes neither the other three engine
// actions nor the delegation surface, which accepts only access.manage.
func delegationSeparateManagementPowers(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID

	holders := map[string]struct {
		scope     domain.Scope
		action    authz.Action
		deniedAct []authz.Action
	}{
		"appmgr":      {domain.ScopeApplicationManage, authz.ActionApplicationManage, []authz.Action{authz.ActionStructureManage, authz.ActionAccessManage, authz.ActionAuditRead}},
		"structmgr":   {domain.ScopeStructureManage, authz.ActionStructureManage, []authz.Action{authz.ActionApplicationManage, authz.ActionAccessManage, authz.ActionAuditRead}},
		"accessmgr":   {domain.ScopeAccessManage, authz.ActionAccessManage, []authz.Action{authz.ActionApplicationManage, authz.ActionStructureManage, authz.ActionAuditRead}},
		"auditreader": {domain.ScopeAuditRead, authz.ActionAuditRead, []authz.Action{authz.ActionApplicationManage, authz.ActionStructureManage, authz.ActionAccessManage}},
	}
	users := make(map[string]authz.Subject)
	for name, holder := range holders {
		user := fixture.createUser(t, name+"@example.test")
		fixture.grant(t, appID, user.ID, holder.scope)
		users[name] = fixture.caller(user)
		subject := users[name]
		requireAllowed(t, fixture.authorize(t, authz.Request{Subject: subject, Action: holder.action, ApplicationID: appID}), name+" holds its own management power")
		for _, denied := range holder.deniedAct {
			requireDenied(t, fixture.authorize(t, authz.Request{Subject: subject, Action: denied, ApplicationID: appID}), name+" must not hold "+string(denied))
		}
	}

	// The delegation surface accepts only the access.manage holder: every
	// other management power is denied 403 permission_denied, and the deny
	// writes nothing.
	target := fixture.createUser(t, "target@example.test")
	for name, subject := range users {
		_, err := fixture.delegation.GrantDirect(bg, subject, "acme", ctx.NextULID().String(), target.ID, domain.ScopeContentRead)
		if name == "accessmgr" {
			if err != nil {
				t.Fatalf("access.manage holder delegation: %v", err)
			}
			continue
		}
		requireRejection(t, err, 403, "permission_denied")
	}
	// Exactly one grant landed (the access.manage holder's); the denied
	// attempts wrote nothing.
	grants, err := fixture.grants.ListForUser(bg, appID, target.ID)
	if err != nil || len(grants) != 1 || grants[0].Scope != domain.ScopeContentRead {
		t.Errorf("target grants = %+v, %v; want exactly the one allowed content.read grant", grants, err)
	}
}

// delegationSameApplicationDelegation proves AUTH-006 same-application
// delegation on the leg backend: a caller holding ONLY access.manage may
// delegate any role or scope within the application — including scopes they
// do not personally hold — and the target's access updates immediately even
// with a warm decision-input cache, while the caller gains nothing
// themselves.
func delegationSameApplicationDelegation(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "delegate@example.test")
	targetSubject := fixture.caller(target)

	// Prime the target's cached decision inputs with a deny.
	writeRequest := authz.Request{Subject: targetSubject, Action: authz.ActionContentWrite, ApplicationID: appID, Environment: "prod", Namespace: "backend"}
	requireDenied(t, fixture.authorize(t, writeRequest), "before delegation")

	// The caller holds only access.manage: every delegated power below is a
	// scope the caller does not personally hold.
	if _, err := fixture.delegation.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "owner-role", "Owner Role", "owner"); err != nil {
		t.Fatalf("CreateRole(owner template): %v", err)
	}
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", ctx.NextULID().String(), target.ID, "owner-role"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	result, err := fixture.delegation.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), target.ID, domain.ScopeApplicationManage)
	if err != nil {
		t.Fatalf("GrantDirect(application.manage): %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Fatalf("GrantDirect = %+v, want first-execution 200", result)
	}

	// The target gained the delegated powers immediately, despite the warm
	// cache (post-commit subject invalidation).
	requireAllowed(t, fixture.authorize(t, writeRequest), "owner-role content.write after delegation")
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: targetSubject, Action: authz.ActionApplicationManage, ApplicationID: appID}), "delegated application.manage")
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: targetSubject, Action: authz.ActionAccessManage, ApplicationID: appID}), "owner-role access.manage")

	// The caller gained nothing: delegation is not self-elevation.
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: caller, Action: authz.ActionContentWrite, ApplicationID: appID, Environment: "prod", Namespace: "backend"}), "caller must not gain content.write")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: caller, Action: authz.ActionApplicationManage, ApplicationID: appID}), "caller must not gain application.manage")
}

// delegationAudited proves AUTH-006/OPS-004 on the leg backend: every
// committed successful delegation appends exactly one durable hash-chained
// audit event atomically with the mutation — correct actor, application
// scope, action, target metadata, and idempotency key — while replays and
// recorded failures append nothing, and the chain verifies.
func delegationAudited(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "delegate@example.test")

	createKey := ctx.NextULID().String()
	if _, err := fixture.delegation.CreateRole(bg, caller, "acme", createKey, "viewer", "Viewer", "viewer"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	grantKey := ctx.NextULID().String()
	if _, err := fixture.delegation.AddRoleGrant(bg, caller, "acme", grantKey, "viewer", domain.ScopeContentWrite); err != nil {
		t.Fatalf("AddRoleGrant: %v", err)
	}
	assignKey := ctx.NextULID().String()
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", assignKey, target.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	directKey := ctx.NextULID().String()
	if _, err := fixture.delegation.GrantDirect(bg, caller, "acme", directKey, target.ID, domain.ScopeAuditRead); err != nil {
		t.Fatalf("GrantDirect: %v", err)
	}

	events := fixture.auditEvents(t, ctx)
	if len(events) != 4 {
		t.Fatalf("audit events = %d, want exactly 4 (one per successful delegation)", len(events))
	}
	wantActions := []string{
		string(access.ActionRoleCreated),
		string(access.ActionRoleGrantAdded),
		string(access.ActionRoleAssigned),
		string(access.ActionGrantIssued),
	}
	wantKeys := []string{createKey, grantKey, assignKey, directKey}
	for i, event := range events {
		if event.Action != wantActions[i] {
			t.Errorf("event %d action = %q, want %q", i, event.Action, wantActions[i])
		}
		if event.ActorType != "user" || event.ActorID != callerUser.ID {
			t.Errorf("event %d actor = %s/%s, want user/%s", i, event.ActorType, event.ActorID, callerUser.ID)
		}
		if event.ScopeType != "application" || event.ScopeID != "acme" {
			t.Errorf("event %d scope = %s/%s, want application/acme", i, event.ScopeType, event.ScopeID)
		}
		if event.IdempotencyKey != wantKeys[i] {
			t.Errorf("event %d idempotency key = %q, want %q", i, event.IdempotencyKey, wantKeys[i])
		}
		if event.Sequence != int64(i+1) {
			t.Errorf("event %d sequence = %d, want %d", i, event.Sequence, i+1)
		}
	}
	// Target metadata rides in the bounded change counts.
	var counts map[string]string
	if err := json.Unmarshal([]byte(events[2].ChangeCounts), &counts); err != nil {
		t.Fatalf("decode change counts: %v", err)
	}
	if counts["targetUser"] != target.ID || counts["role"] != "viewer" {
		t.Errorf("assign event change counts = %v, want targetUser=%s role=viewer", counts, target.ID)
	}

	// A replay appends nothing.
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", assignKey, target.ID, "viewer"); err != nil {
		t.Fatalf("replay AssignRole: %v", err)
	}
	// A recorded failure appends nothing.
	missing, err := fixture.delegation.AssignRole(bg, caller, "acme", ctx.NextULID().String(), target.ID, "no-such-role")
	if err != nil {
		t.Fatalf("AssignRole(missing role): %v", err)
	}
	if missing.Status != 404 {
		t.Fatalf("AssignRole(missing role) = %+v, want recorded 404", missing)
	}
	if after := fixture.auditEvents(t, ctx); len(after) != 4 {
		t.Errorf("audit events after replay+failure = %d, want still 4", len(after))
	}
	fixture.verifyAuditChain(t, ctx)
}

// delegationCrossApplicationEscalation proves AUTH-006 cross-application
// denial on the leg backend: access.manage on application A authorizes
// nothing on application B, roles are resolved within their own application
// only, and no grant leaks across the boundary.
func delegationCrossApplicationEscalation(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	appA := fixture.createApplication(t, "app-a")
	appB := fixture.createApplication(t, "app-b")
	callerUser := fixture.createUser(t, "admin-a@example.test")
	fixture.grant(t, appA.ID, callerUser.ID, domain.ScopeAccessManage)
	callerA := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")

	// A role that exists only in app-a.
	fixture.createRole(t, appA.ID, "viewer", "viewer")

	// Every mutation attempted on app-b by app-a's administrator is denied
	// 403 before the idempotency flow.
	_, err := fixture.delegation.GrantDirect(bg, callerA, "app-b", ctx.NextULID().String(), target.ID, domain.ScopeContentRead)
	requireRejection(t, err, 403, "permission_denied")
	_, err = fixture.delegation.AssignRole(bg, callerA, "app-b", ctx.NextULID().String(), target.ID, "viewer")
	requireRejection(t, err, 403, "permission_denied")
	_, err = fixture.delegation.CreateRole(bg, callerA, "app-b", ctx.NextULID().String(), "rogue", "Rogue", "owner")
	requireRejection(t, err, 403, "permission_denied")

	// Nothing was written in app-b.
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: fixture.caller(target), Action: authz.ActionContentRead, ApplicationID: appB.ID, Environment: "prod", Namespace: "backend"}), "no grant may leak into app-b")
	rolesB, err := fixture.roles.List(bg, appB.ID)
	if err != nil || len(rolesB) != 0 {
		t.Errorf("app-b roles = %+v, %v; want none", rolesB, err)
	}

	// The same caller can still delegate inside app-a: the boundary is per
	// application, not a global deny.
	if _, err := fixture.delegation.AssignRole(bg, callerA, "app-a", ctx.NextULID().String(), target.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole in app-a: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: fixture.caller(target), Action: authz.ActionContentRead, ApplicationID: appA.ID, Environment: "prod", Namespace: "backend"}), "assignment grants inside app-a")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: fixture.caller(target), Action: authz.ActionContentRead, ApplicationID: appB.ID, Environment: "prod", Namespace: "backend"}), "assignment grants nothing in app-b")

	// Even app-b's own access administrator cannot pull app-a's role across:
	// role resolution is application-scoped, so the attempt records a 404.
	callerBUser := fixture.createUser(t, "admin-b@example.test")
	fixture.grant(t, appB.ID, callerBUser.ID, domain.ScopeAccessManage)
	cross, err := fixture.delegation.AssignRole(bg, fixture.caller(callerBUser), "app-b", ctx.NextULID().String(), target.ID, "viewer")
	if err != nil {
		t.Fatalf("cross-application AssignRole: %v", err)
	}
	if cross.Status != 404 || cross.Replayed {
		t.Errorf("cross-application AssignRole = %+v, want first-execution recorded 404", cross)
	}
}

// delegationInstanceEscalation proves AUTH-006/AUTH-010 instance-escalation
// denial on the leg backend: maximal same-application delegation (the owner
// template plus every application scope) leaves the instance-administrator
// marker untouched and confers no instance powers; instance-flavored scopes
// are rejected as request validation before the idempotency flow; and the
// instance administrator's own support access still works.
func delegationInstanceEscalation(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")
	targetSubject := fixture.caller(target)

	// Maximal delegation: the owner template role plus every application
	// scope directly.
	if _, err := fixture.delegation.CreateRole(bg, caller, "acme", ctx.NextULID().String(), "owner-role", "Owner Role", "owner"); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", ctx.NextULID().String(), target.ID, "owner-role"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	for _, scope := range domain.FullApplicationGrantScopes() {
		if _, err := fixture.delegation.GrantDirect(bg, caller, "acme", ctx.NextULID().String(), target.ID, scope); err != nil {
			t.Fatalf("GrantDirect(%s): %v", scope, err)
		}
	}

	// The target holds every application power but no instance power: the
	// marker column is untouched and instance-scoped actions stay denied.
	if marker := fixture.instanceAdministratorMarker(t, ctx, target.ID); marker {
		t.Errorf("target instance-administrator marker = true, want false (delegation must never touch it)")
	}
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: targetSubject, Action: authz.ActionCreateApplication, Instance: true}), "owner powers must not confer application creation")
	requireDenied(t, fixture.authorize(t, authz.Request{Subject: targetSubject, Action: authz.ActionAuditRead, Instance: true}), "owner powers must not confer instance audit reading")
	if marker := fixture.instanceAdministratorMarker(t, ctx, callerUser.ID); marker {
		t.Errorf("caller instance-administrator marker = true, want false")
	}

	// Instance-flavored scopes are request-validation failures BEFORE the
	// idempotency flow: no record is created, so the same key stays usable
	// for a valid payload.
	key := ctx.NextULID().String()
	_, err := fixture.delegation.GrantDirect(bg, caller, "acme", key, target.ID, domain.Scope("instance:admin"))
	var validationErr *access.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("instance scope error = %v, want *access.ValidationError", err)
	}
	// The rejected attempt burned no key: the same key executes a valid
	// payload as a fresh first execution. The valid payload targets a fresh
	// user because target already holds every application scope from the
	// maximal-delegation loop above, so re-granting target any of those
	// scopes is a domain duplicate-grant conflict (ErrDuplicateGrant), not
	// evidence of a burned key.
	freshTarget := fixture.createUser(t, "fresh@example.test")
	result, err := fixture.delegation.GrantDirect(bg, caller, "acme", key, freshTarget.ID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("GrantDirect(valid) after rejection: %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Errorf("GrantDirect(valid) = %+v, want first-execution 200 (rejected attempt burned no key)", result)
	}

	// The instance administrator's AUTH-010 support access still works: the
	// marker holder may delegate inside the application. The delegation
	// targets a fresh user and must succeed as a first-execution 200 —
	// target already holds every application scope, so re-granting target
	// would be a duplicate-grant conflict rather than proof of support
	// access.
	rootUser := fixture.createUser(t, "root@example.test")
	fixture.setInstanceAdministrator(t, ctx, rootUser.ID, true)
	fixture.engine.InvalidateSubject(fixture.caller(rootUser))
	supportTarget := fixture.createUser(t, "support-target@example.test")
	support, err := fixture.delegation.GrantDirect(bg, fixture.caller(rootUser), "acme", ctx.NextULID().String(), supportTarget.ID, domain.ScopeStructureManage)
	if err != nil {
		t.Fatalf("instance administrator delegation: %v", err)
	}
	if support.Replayed || support.Status != 200 {
		t.Errorf("instance administrator delegation = %+v, want first-execution 200", support)
	}
}

// delegationLastOwnerProtected proves AUTH-006 last-owner protection on the
// leg backend: every removal-capable mutation (revokeDirect, unassignRole,
// removeRoleGrant, deleteRole) is rejected with a recorded 409 when it would
// eliminate the application's last owner; with two owners one removal
// succeeds; an application with no owner is not blocked; and a rejected
// attempt replays its recorded outcome without writing.
func delegationLastOwnerProtected(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	adminUser := fixture.createUser(t, "admin@example.test")
	admin := fixture.caller(adminUser)

	// Each sub-scenario uses its own application so the ownership
	// precondition it asserts (sole direct owner, sole role owner, three
	// owners, no owner) actually holds at the moment the guard is exercised.
	// Sharing one application across sub-scenarios would leave earlier
	// owners in place and the guard would correctly allow removals the
	// sub-scenario means to prove are rejected.

	// Sub-scenario 1: an owner holding the full grant set DIRECTLY
	// (DOM-003 initial-owner shape) as the sole owner. Revoking any one of
	// the nine scopes would end their ownership, so the guard rejects it.
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	fixture.grant(t, appID, adminUser.ID, domain.ScopeAccessManage)
	ownerDirect := fixture.createUser(t, "owner-direct@example.test")
	fixture.designateOwner(t, appID, ownerDirect.ID)
	revokeKey := ctx.NextULID().String()
	rejected, err := fixture.delegation.RevokeDirect(bg, admin, "acme", revokeKey, ownerDirect.ID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("RevokeDirect(last owner): %v", err)
	}
	if rejected.Status != 409 || rejected.Replayed {
		t.Fatalf("RevokeDirect(last owner) = %+v, want first-execution recorded 409", rejected)
	}
	if state := summaryState(t, rejected.Summary); state != "last_owner_protected" {
		t.Errorf("rejection summary state = %q, want last_owner_protected", state)
	}
	// The recorded outcome replays on a same-key retry and writes nothing.
	replay, err := fixture.delegation.RevokeDirect(bg, admin, "acme", revokeKey, ownerDirect.ID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("replay RevokeDirect: %v", err)
	}
	if !replay.Replayed || replay.Status != 409 {
		t.Errorf("replay = %+v, want replayed 409", replay)
	}
	has, err := fixture.grants.Has(bg, appID, ownerDirect.ID, domain.ScopeContentRead)
	if err != nil || !has {
		t.Errorf("owner content.read grant present = %t, %v; want true (rejection wrote nothing)", has, err)
	}

	// Sub-scenario 2: an owner holding the full grant set VIA A ROLE as the
	// sole owner of its own application, which exercises the role-removal
	// guard paths (unassignRole, removeRoleGrant, deleteRole).
	roleApp := fixture.createApplication(t, "roleapp")
	roleAppID := roleApp.ID
	fixture.grant(t, roleAppID, adminUser.ID, domain.ScopeAccessManage)
	ownerRole := fixture.createUser(t, "owner-role@example.test")
	fixture.createRole(t, roleAppID, "owner-role", "owner")
	fixture.assignRole(t, roleAppID, ownerRole.ID, "owner-role")

	if result, err := fixture.delegation.UnassignRole(bg, admin, "roleapp", ctx.NextULID().String(), ownerRole.ID, "owner-role"); err != nil {
		t.Fatalf("UnassignRole(last owner): %v", err)
	} else {
		requireLastOwnerResult(t, result, "UnassignRole")
	}
	if result, err := fixture.delegation.RemoveRoleGrant(bg, admin, "roleapp", ctx.NextULID().String(), "owner-role", domain.ScopeContentRead); err != nil {
		t.Fatalf("RemoveRoleGrant(last owner): %v", err)
	} else {
		requireLastOwnerResult(t, result, "RemoveRoleGrant")
	}
	if result, err := fixture.delegation.DeleteRole(bg, admin, "roleapp", ctx.NextULID().String(), "owner-role"); err != nil {
		t.Fatalf("DeleteRole(last owner): %v", err)
	} else {
		requireLastOwnerResult(t, result, "DeleteRole")
	}
	// All three rejections wrote nothing: the role, its grant, and the
	// assignment all survive.
	if _, err := fixture.roles.Get(bg, roleAppID, "owner-role"); err != nil {
		t.Errorf("owner-role still exists: %v", err)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, roleAppID, ownerRole.ID)
	if err != nil || len(assignments) != 1 {
		t.Errorf("owner-role assignments = %+v, %v; want the one surviving assignment", assignments, err)
	}

	// Sub-scenario 3: with THREE owners in their own application (two
	// holding the full set directly, one via a role), removing one owner's
	// power succeeds while others remain, and removing the last remaining
	// owner then fails.
	multiApp := fixture.createApplication(t, "multiapp")
	multiAppID := multiApp.ID
	fixture.grant(t, multiAppID, adminUser.ID, domain.ScopeAccessManage)
	firstDirect := fixture.createUser(t, "owner-first@example.test")
	fixture.designateOwner(t, multiAppID, firstDirect.ID)
	secondDirect := fixture.createUser(t, "owner-second@example.test")
	fixture.designateOwner(t, multiAppID, secondDirect.ID)
	roleOwner := fixture.createUser(t, "owner-via-role@example.test")
	fixture.createRole(t, multiAppID, "owner-role", "owner")
	fixture.assignRole(t, multiAppID, roleOwner.ID, "owner-role")
	// Revoking firstDirect's content.read leaves two owners (secondDirect
	// directly, roleOwner via the role), so it is allowed.
	if result, err := fixture.delegation.RevokeDirect(bg, admin, "multiapp", ctx.NextULID().String(), firstDirect.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeDirect(one of three owners): %v", err)
	} else if result.Status != 200 {
		t.Errorf("RevokeDirect(one of three owners) = %+v, want 200", result)
	}
	// Now revoke secondDirect's content.read: roleOwner still owns via the
	// role, so this is allowed too...
	if result, err := fixture.delegation.RevokeDirect(bg, admin, "multiapp", ctx.NextULID().String(), secondDirect.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeDirect(second of three owners): %v", err)
	} else if result.Status != 200 {
		t.Errorf("RevokeDirect(second of three owners) = %+v, want 200", result)
	}
	// ...and unassigning the last remaining owner (roleOwner) is rejected.
	if result, err := fixture.delegation.UnassignRole(bg, admin, "multiapp", ctx.NextULID().String(), roleOwner.ID, "owner-role"); err != nil {
		t.Fatalf("UnassignRole(final owner): %v", err)
	} else {
		requireLastOwnerResult(t, result, "UnassignRole(final owner)")
	}

	// Sub-scenario 4: an application with NO owner is not blocked — the
	// guard protects ownership, it does not mandate it.
	otherApp := fixture.createApplication(t, "other")
	plainUser := fixture.createUser(t, "plain@example.test")
	fixture.grant(t, otherApp.ID, plainUser.ID, domain.ScopeContentRead)
	fixture.grant(t, otherApp.ID, adminUser.ID, domain.ScopeAccessManage)
	if result, err := fixture.delegation.RevokeDirect(bg, admin, "other", ctx.NextULID().String(), plainUser.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeDirect(no-owner app): %v", err)
	} else if result.Status != 200 {
		t.Errorf("RevokeDirect(no-owner app) = %+v, want 200", result)
	}
}

// delegationLastOwnerConcurrentRemoval proves the guard is race-safe on the
// leg backend: two concurrent different-key removals that would each
// eliminate one of the last two owners serialize on the per-application
// lock, so exactly one succeeds and the application never drops to zero
// owners.
func delegationLastOwnerConcurrentRemoval(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	adminUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, adminUser.ID, domain.ScopeAccessManage)
	admin := fixture.caller(adminUser)
	owner1 := fixture.createUser(t, "owner1@example.test")
	owner2 := fixture.createUser(t, "owner2@example.test")
	fixture.designateOwner(t, appID, owner1.ID)
	fixture.designateOwner(t, appID, owner2.ID)

	type outcome struct {
		status int
		err    error
	}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		result, err := fixture.delegation.RevokeDirect(bg, admin, "acme", ctx.NextULID().String(), owner1.ID, domain.ScopeContentRead)
		results[0] = outcome{status: result.Status, err: err}
	}()
	go func() {
		defer wg.Done()
		result, err := fixture.delegation.RevokeDirect(bg, admin, "acme", ctx.NextULID().String(), owner2.ID, domain.ScopeContentRead)
		results[1] = outcome{status: result.Status, err: err}
	}()
	wg.Wait()

	var succeeded, rejected int
	for i, result := range results {
		if result.err != nil {
			t.Errorf("removal %d error: %v", i, result.err)
			continue
		}
		switch result.status {
		case 200:
			succeeded++
		case 409:
			rejected++
		default:
			t.Errorf("removal %d status = %d, want 200 or 409", i, result.status)
		}
	}
	if succeeded != 1 || rejected != 1 {
		t.Fatalf("succeeded = %d, rejected = %d; want exactly one of each (serialized guard)", succeeded, rejected)
	}
	// Exactly one owner remains and still holds the full grant set.
	remaining := 0
	for _, owner := range []string{owner1.ID, owner2.ID} {
		has, err := fixture.grants.Has(bg, appID, owner, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("Has: %v", err)
		}
		if has {
			remaining++
		}
	}
	if remaining != 1 {
		t.Errorf("owners retaining content.read = %d, want exactly 1", remaining)
	}
	// Exactly one audit event: only the successful removal emitted.
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (the successful removal)", len(events))
	}
}

// delegationConcurrentReplay proves concurrent identical delegation
// mutations single-flight on the leg backend through the shared API-008
// primitive: exactly one execution, every other caller waits and replays,
// exactly one assignment row exists, and exactly one audit event was
// appended.
func delegationConcurrentReplay(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")
	fixture.createRole(t, appID, "viewer", "viewer")
	key := ctx.NextULID().String()

	const callers = 8
	var replays int64
	var failures int64
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			result, err := fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "viewer")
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
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, appID, target.ID)
	if err != nil || len(assignments) != 1 {
		t.Errorf("assignments = %+v, %v; want exactly 1 (single-flight)", assignments, err)
	}
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (replays never re-emit)", len(events))
	}
}

// delegationPayloadMismatch proves the same scoped ULID with a different
// canonical payload hash returns 409 idempotency_payload_mismatch and never
// executes the mutation or appends an audit event (API-008).
func delegationPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	user1 := fixture.createUser(t, "one@example.test")
	user2 := fixture.createUser(t, "two@example.test")
	fixture.createRole(t, appID, "viewer", "viewer")
	key := ctx.NextULID().String()
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", key, user1.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	// Same key, same operation and application scope, different target
	// user: the canonical payload hash differs.
	_, err := fixture.delegation.AssignRole(bg, caller, "acme", key, user2.ID, "viewer")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, appID, user2.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments for the mismatched payload = %+v, %v; want none (never executed)", assignments, err)
	}
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (the mismatch executed nothing)", len(events))
	}
}

// delegationExpiry proves the 410 boundary on the leg backend for delegation
// mutations: expiry derives from the ULID timestamp with an inclusive
// now >= expiry boundary, a retry just before the boundary replays, and at
// the boundary the key is rejected with 410 idempotency_key_expired without
// re-executing the mutation or appending another audit event (API-008).
func delegationExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")
	fixture.createRole(t, appID, "viewer", "viewer")
	key := ctx.NextULID().String()
	if _, err := fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "viewer"); err != nil {
		t.Fatalf("AssignRole: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// One instant before the boundary still replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	result, err := fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "viewer")
	if err != nil || !result.Replayed {
		t.Errorf("just before expiry = %+v, %v; want replay", result, err)
	}
	// Exactly at the boundary: 410 without re-execution.
	ctx.Clock.Set(expiry)
	_, err = fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "viewer")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
		t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, appID, target.ID)
	if err != nil || len(assignments) != 1 {
		t.Errorf("assignments = %+v, %v; want exactly the original 1 (no re-execution)", assignments, err)
	}
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (expiry appended nothing)", len(events))
	}
}

// delegationAuthorizationPrecedesReplay proves the P2-003 processing order
// on the leg backend with a warm decision-input cache: authorization runs
// before the idempotency lookup on every call, so revoking the caller's
// access.manage denies a same-key retry with 403 instead of replaying, the
// deny never burns the key, and re-granting access.manage lets the same key
// replay its original recorded result again.
func delegationAuthorizationPrecedesReplay(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")
	key := ctx.NextULID().String()
	if _, err := fixture.delegation.GrantDirect(bg, caller, "acme", key, target.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantDirect: %v", err)
	}
	// Prime the caller's cached decision inputs with an allow.
	requireAllowed(t, fixture.authorize(t, authz.Request{Subject: caller, Action: authz.ActionAccessManage, ApplicationID: appID}), "caller access.manage (primes the cache)")

	// Revoke the caller's access.manage through the domain store and
	// invalidate the cache entry, exactly as any mutation path must
	// (AUTH-002).
	if err := fixture.grants.Revoke(bg, appID, callerUser.ID, domain.ScopeAccessManage); err != nil {
		t.Fatalf("revoke caller access.manage: %v", err)
	}
	fixture.engine.InvalidateSubject(caller)

	// The same-key retry is denied 403 — not replayed — and the deny is
	// never recorded.
	_, err := fixture.delegation.GrantDirect(bg, caller, "acme", key, target.ID, domain.ScopeContentRead)
	requireRejection(t, err, 403, "permission_denied")

	// Re-grant access.manage; the same key now replays its original record.
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	fixture.engine.InvalidateSubject(caller)
	replayed, err := fixture.delegation.GrantDirect(bg, caller, "acme", key, target.ID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("replay after re-grant: %v", err)
	}
	if !replayed.Replayed || replayed.Status != 200 {
		t.Errorf("replay after re-grant = %+v, want replayed 200 (the 403 burned no key)", replayed)
	}
	// The target still holds exactly the one original grant.
	grants, err := fixture.grants.ListForUser(bg, appID, target.ID)
	if err != nil || len(grants) != 1 {
		t.Errorf("target grants = %+v, %v; want exactly the original 1", grants, err)
	}
}

// delegationRecordedFailureReplay proves a domain-state failure inside the
// flow is recorded as a known-failure outcome and replayed on the leg
// backend: a same-key retry replays the original 404 even after the role is
// created, no audit event is appended for the failure, and an intentional
// retry requires a fresh ULID (API-008, ADR-0019).
func delegationRecordedFailureReplay(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	callerUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, callerUser.ID, domain.ScopeAccessManage)
	caller := fixture.caller(callerUser)
	target := fixture.createUser(t, "target@example.test")
	key := ctx.NextULID().String()

	first, err := fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "late-role")
	if err != nil {
		t.Fatalf("AssignRole(missing role): %v", err)
	}
	if first.Status != 404 || first.Replayed {
		t.Fatalf("first = %+v, want first-execution recorded 404", first)
	}
	fixture.createRole(t, appID, "late-role", "viewer")
	second, err := fixture.delegation.AssignRole(bg, caller, "acme", key, target.ID, "late-role")
	if err != nil {
		t.Fatalf("retry AssignRole: %v", err)
	}
	if !second.Replayed || second.Status != 404 {
		t.Errorf("retry = %+v, want replayed 404 (recorded failure is not re-executed)", second)
	}
	assignments, err := fixture.roles.ListAssignmentsForUser(bg, appID, target.ID)
	if err != nil || len(assignments) != 0 {
		t.Errorf("assignments = %+v, %v; want none", assignments, err)
	}
	third, err := fixture.delegation.AssignRole(bg, caller, "acme", ctx.NextULID().String(), target.ID, "late-role")
	if err != nil {
		t.Fatalf("fresh-key AssignRole: %v", err)
	}
	if third.Status != 200 || third.Replayed {
		t.Errorf("fresh-key AssignRole = %+v, want first-execution 200", third)
	}
	// Only the fresh-key success emitted an audit event.
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (failures emit nothing)", len(events))
	}
}

// delegationAllMutationSuccessPaths proves the SUCCESS paths of all nine
// safeguarded mutations on the leg backend (P2-003 round-1 review, tests m2):
// every operation returns its success status, appends exactly one audit event
// with its own access.* action, and invalidates the decision-input cache so
// the target's effective access changes immediately. The removal-capable
// operations (removeRoleGrant, unassignRole, revokeDirect, deleteRole) run
// against a non-owner target in an application with no owner, so the
// last-owner guard correctly allows them — their 200 + audit + invalidation
// paths, previously exercised only on guard-rejection, now run.
func delegationAllMutationSuccessPaths(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	adminUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, adminUser.ID, domain.ScopeAccessManage)
	admin := fixture.caller(adminUser)
	target := fixture.createUser(t, "target@example.test")
	targetSubject := fixture.caller(target)
	readReq := authz.Request{Subject: targetSubject, Action: authz.ActionContentRead, ApplicationID: appID, Environment: "prod", Namespace: "backend"}
	writeReq := authz.Request{Subject: targetSubject, Action: authz.ActionContentWrite, ApplicationID: appID, Environment: "prod", Namespace: "backend"}
	autoReq := authz.Request{Subject: targetSubject, Action: authz.ActionAutoTranslate, ApplicationID: appID, Environment: "prod", Namespace: "backend"}

	// No user holds the complete owner grant set in this application, so the
	// last-owner guard allows every removal below (it protects ownership; it
	// does not mandate it).
	if result, err := fixture.delegation.CreateRole(bg, admin, "acme", ctx.NextULID().String(), "viewer", "Viewer", "viewer"); err != nil || result.Status != 201 {
		t.Fatalf("CreateRole = %+v, %v; want 201", result, err)
	}
	if result, err := fixture.delegation.UpdateRoleDisplayName(bg, admin, "acme", ctx.NextULID().String(), "viewer", "Viewer Plus"); err != nil || result.Status != 200 {
		t.Fatalf("UpdateRoleDisplayName = %+v, %v; want 200", result, err)
	}

	// Prime the target's cached decision inputs with denies.
	requireDenied(t, fixture.authorize(t, readReq), "before any grant")
	requireDenied(t, fixture.authorize(t, writeReq), "before any grant")

	if result, err := fixture.delegation.AssignRole(bg, admin, "acme", ctx.NextULID().String(), target.ID, "viewer"); err != nil || result.Status != 200 {
		t.Fatalf("AssignRole = %+v, %v; want 200", result, err)
	}
	requireAllowed(t, fixture.authorize(t, readReq), "content.read via viewer role after AssignRole")

	if result, err := fixture.delegation.GrantDirect(bg, admin, "acme", ctx.NextULID().String(), target.ID, domain.ScopeContentWrite); err != nil || result.Status != 200 {
		t.Fatalf("GrantDirect = %+v, %v; want 200", result, err)
	}
	requireAllowed(t, fixture.authorize(t, writeReq), "content.write direct after GrantDirect")

	if result, err := fixture.delegation.AddRoleGrant(bg, admin, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentAutoTranslate); err != nil || result.Status != 200 {
		t.Fatalf("AddRoleGrant = %+v, %v; want 200", result, err)
	}
	requireAllowed(t, fixture.authorize(t, autoReq), "content.auto-translate via role after AddRoleGrant")

	// Removal-capable success paths (guard allows: no owner exists).
	if result, err := fixture.delegation.RemoveRoleGrant(bg, admin, "acme", ctx.NextULID().String(), "viewer", domain.ScopeContentAutoTranslate); err != nil || result.Status != 200 {
		t.Fatalf("RemoveRoleGrant = %+v, %v; want 200", result, err)
	}
	requireDenied(t, fixture.authorize(t, autoReq), "content.auto-translate revoked after RemoveRoleGrant")

	if result, err := fixture.delegation.UnassignRole(bg, admin, "acme", ctx.NextULID().String(), target.ID, "viewer"); err != nil || result.Status != 200 {
		t.Fatalf("UnassignRole = %+v, %v; want 200", result, err)
	}
	requireDenied(t, fixture.authorize(t, readReq), "content.read revoked after UnassignRole")

	if result, err := fixture.delegation.RevokeDirect(bg, admin, "acme", ctx.NextULID().String(), target.ID, domain.ScopeContentWrite); err != nil || result.Status != 200 {
		t.Fatalf("RevokeDirect = %+v, %v; want 200", result, err)
	}
	requireDenied(t, fixture.authorize(t, writeReq), "content.write revoked after RevokeDirect")

	if result, err := fixture.delegation.DeleteRole(bg, admin, "acme", ctx.NextULID().String(), "viewer"); err != nil || result.Status != 200 {
		t.Fatalf("DeleteRole = %+v, %v; want 200", result, err)
	}

	// Every success appended exactly one audit event with its own action, in
	// order, and the chain verifies.
	events := fixture.auditEvents(t, ctx)
	wantActions := []string{
		string(access.ActionRoleCreated),
		string(access.ActionRoleDisplayNameUpdated),
		string(access.ActionRoleAssigned),
		string(access.ActionGrantIssued),
		string(access.ActionRoleGrantAdded),
		string(access.ActionRoleGrantRemoved),
		string(access.ActionRoleUnassigned),
		string(access.ActionGrantRevoked),
		string(access.ActionRoleDeleted),
	}
	if len(events) != len(wantActions) {
		t.Fatalf("audit events = %d, want %d (one per successful mutation)", len(events), len(wantActions))
	}
	for i, want := range wantActions {
		if events[i].Action != want {
			t.Errorf("event %d action = %q, want %q", i, events[i].Action, want)
		}
		if events[i].ActorID != adminUser.ID || events[i].ScopeID != "acme" {
			t.Errorf("event %d actor/scope = %s/%s, want %s/acme", i, events[i].ActorID, events[i].ScopeID, adminUser.ID)
		}
	}
	fixture.verifyAuditChain(t, ctx)
}

// delegationMissingApplication proves the outside-flow 404 on the leg backend
// (P2-003 round-1 review, tests m3): a mutation targeting a missing
// application is a non-recorded 404 resource_not_found RejectionError raised
// during resolution BEFORE authorization and BEFORE the idempotency flow, so
// it burns no ULID key, writes nothing, and emits no audit event — and the
// same key stays usable against an existing application afterwards.
func delegationMissingApplication(t *testing.T, ctx *Context) {
	fixture := newP2_003Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	appID := application.ID
	adminUser := fixture.createUser(t, "admin@example.test")
	fixture.grant(t, appID, adminUser.ID, domain.ScopeAccessManage)
	admin := fixture.caller(adminUser)
	target := fixture.createUser(t, "target@example.test")

	key := ctx.NextULID().String()
	_, err := fixture.delegation.GrantDirect(bg, admin, "no-such-app", key, target.ID, domain.ScopeContentRead)
	requireRejection(t, err, 404, "resource_not_found")

	// Nothing was written and no audit event was emitted.
	if grants, gerr := fixture.grants.ListForUser(bg, appID, target.ID); gerr != nil || len(grants) != 0 {
		t.Errorf("target grants = %+v, %v; want none", grants, gerr)
	}
	if events := fixture.auditEvents(t, ctx); len(events) != 0 {
		t.Errorf("audit events = %d, want 0 (missing-app rejection is not audited)", len(events))
	}

	// Direct evidence the rejection burned no key (P2-003 R2, coherence
	// minor 2): no idempotency record exists for the rejected key, rather
	// than inferring it only from the later successful reuse.
	var recordCount int
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT COUNT(*) FROM idempotency_records WHERE idempotency_key = ?"), key).Scan(&recordCount); err != nil {
		t.Fatalf("count idempotency records for rejected key: %v", err)
	}
	if recordCount != 0 {
		t.Errorf("idempotency records for rejected key = %d, want 0 (rejection created no record)", recordCount)
	}

	// The rejected attempt burned no key: the same key executes a valid
	// payload against the existing application as a fresh first execution.
	result, err := fixture.delegation.GrantDirect(bg, admin, "acme", key, target.ID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("GrantDirect(valid) after missing-app rejection: %v", err)
	}
	if result.Replayed || result.Status != 200 {
		t.Errorf("GrantDirect(valid) = %+v, want first-execution 200 (missing-app rejection burned no key)", result)
	}
}
