package domain

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// newRoleStore builds a RoleStore and a GrantStore over the handle with the
// shared test clock/ID generator and the real user directory adapter. The
// grant store is returned because the effective-scopes union read
// (ListEffectiveScopesForUser) lives on it (ADR-0031 §6).
func newRoleStore(t *testing.T, handle *contract.Handle) (*RoleStore, *GrantStore, *ApplicationStore, *identity.UserStore) {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	grants := NewGrantStore(handle.DB, handle.Backend, lookup, options...)
	roles := NewRoleStore(handle.DB, handle.Backend, lookup, options...)
	return roles, grants, applications, users
}

// TestRolePersistence covers role CRUD on both backends: create, get, list,
// display-name update, duplicate rejection, missing-role sentinels, and
// deletion.
func TestRolePersistence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		roles, _, applications, users := newRoleStore(t, handle)
		application := createTestApplication(t, applications, "role-app")
		_ = users

		role, err := roles.Create(ctx, application.ID, "viewer", "Viewer")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if role.ApplicationID != application.ID || role.Slug != "viewer" || role.DisplayName != "Viewer" {
			t.Errorf("role = %+v", role)
		}
		if role.CreatedAt.IsZero() {
			t.Error("CreatedAt is zero")
		}

		if _, err := roles.Create(ctx, application.ID, "viewer", "Duplicate"); !errors.Is(err, ErrDuplicateRoleSlug) {
			t.Errorf("duplicate Create error = %v, want ErrDuplicateRoleSlug", err)
		}
		// The same slug in a different application is independent.
		other := createTestApplication(t, applications, "other-app")
		if _, err := roles.Create(ctx, other.ID, "viewer", "Viewer"); err != nil {
			t.Errorf("Create in second application: %v", err)
		}

		got, err := roles.Get(ctx, application.ID, "viewer")
		if err != nil || got.DisplayName != "Viewer" {
			t.Errorf("Get = %+v, %v", got, err)
		}
		if _, err := roles.Get(ctx, application.ID, "missing"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("Get missing error = %v, want ErrRoleNotFound", err)
		}

		if _, err := roles.Create(ctx, application.ID, "Invalid_Slug", "Bad"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if _, err := roles.Create(ctx, application.ID, "valid", "  padded  "); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("invalid display name error = %v, want ErrInvalidDisplayName", err)
		}
		if _, err := roles.Create(ctx, "missing-app", "valid", "Valid"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("missing application error = %v, want ErrApplicationNotFound", err)
		}

		updated, err := roles.UpdateDisplayName(ctx, application.ID, "viewer", "Read Only")
		if err != nil || updated.DisplayName != "Read Only" {
			t.Errorf("UpdateDisplayName = %+v, %v", updated, err)
		}
		if _, err := roles.UpdateDisplayName(ctx, application.ID, "missing", "X"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("UpdateDisplayName missing error = %v, want ErrRoleNotFound", err)
		}

		if _, err := roles.Create(ctx, application.ID, "translator", "Translator"); err != nil {
			t.Fatalf("Create second role: %v", err)
		}
		list, err := roles.List(ctx, application.ID)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) != 2 || list[0].Slug != "translator" || list[1].Slug != "viewer" {
			t.Errorf("List = %+v, want [translator viewer] ASCII-ordered", list)
		}

		if err := roles.Delete(ctx, application.ID, "translator"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := roles.Delete(ctx, application.ID, "translator"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("second Delete error = %v, want ErrRoleNotFound", err)
		}
		if _, err := roles.Get(ctx, application.ID, "translator"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("Get after Delete error = %v, want ErrRoleNotFound", err)
		}
	})
}

// TestRoleTemplateScopes proves the template grant-set accessor (P2-002
// review F4d/quality m5): every valid template returns its documented set as
// a copy, and an unknown template returns ErrUnknownRoleTemplate naming the
// valid set rather than a nil slice callers could misread as empty.
func TestRoleTemplateScopes(t *testing.T) {
	t.Parallel()
	wantCounts := map[RoleTemplate]int{
		RoleTemplateViewer:     1,
		RoleTemplateTranslator: 3,
		RoleTemplateMaintainer: 8,
		RoleTemplateOwner:      9,
	}
	for template, want := range wantCounts {
		scopes, err := template.Scopes()
		if err != nil {
			t.Errorf("Scopes(%s): %v", template, err)
			continue
		}
		if len(scopes) != want {
			t.Errorf("Scopes(%s) = %d scopes, want %d", template, len(scopes), want)
		}
		// The returned slice is a copy: mutating it must not affect the
		// template's stored set.
		scopes[0] = Scope("mutated")
		again, err := template.Scopes()
		if err != nil || again[0] == Scope("mutated") {
			t.Errorf("Scopes(%s) did not return a copy", template)
		}
	}
	if _, err := RoleTemplate("superuser").Scopes(); !errors.Is(err, ErrUnknownRoleTemplate) {
		t.Errorf("Scopes(superuser) error = %v, want ErrUnknownRoleTemplate", err)
	} else if !strings.Contains(err.Error(), "viewer") || !strings.Contains(err.Error(), "owner") {
		t.Errorf("Scopes(superuser) error %q does not name the valid set", err)
	}
	if _, err := ParseRoleTemplate("superuser"); !errors.Is(err, ErrUnknownRoleTemplate) {
		t.Errorf("ParseRoleTemplate error = %v, want ErrUnknownRoleTemplate", err)
	} else if !strings.Contains(err.Error(), "translator") {
		t.Errorf("ParseRoleTemplate error %q does not name the valid set (ux minor 4)", err)
	}
}

// TestRoleTemplateCreation proves the Viewer/Translator/Maintainer/Owner
// templates stamp their initial grant sets atomically and remain creation
// templates, not fixed restrictions: a stamped role is edited like any
// other and an unknown template is rejected.
func TestRoleTemplateCreation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		roles, _, applications, _ := newRoleStore(t, handle)
		application := createTestApplication(t, applications, "template-app")

		wantScopes := map[RoleTemplate][]Scope{
			RoleTemplateViewer:     {ScopeContentRead},
			RoleTemplateTranslator: {ScopeContentRead, ScopeContentWrite, ScopeContentAutoTranslate},
			RoleTemplateMaintainer: {ScopeContentRead, ScopeContentWrite, ScopeContentAutoTranslate, ScopeEnvironmentCopy, ScopeEnvironmentExactReplace, ScopeStructureManage, ScopeApplicationManage, ScopeAuditRead},
			RoleTemplateOwner:      FullApplicationGrantScopes(),
		}
		for _, template := range []RoleTemplate{RoleTemplateViewer, RoleTemplateTranslator, RoleTemplateMaintainer, RoleTemplateOwner} {
			role, err := roles.CreateFromTemplate(ctx, application.ID, string(template), string(template), template)
			if err != nil {
				t.Fatalf("CreateFromTemplate(%s): %v", template, err)
			}
			if role.Slug != string(template) {
				t.Errorf("role slug = %q, want %q", role.Slug, template)
			}
			grants, err := roles.ListGrants(ctx, application.ID, role.Slug)
			if err != nil {
				t.Fatalf("ListGrants(%s): %v", template, err)
			}
			want := wantScopes[template]
			if len(grants) != len(want) {
				t.Fatalf("template %s stamped %d grants, want %d: %+v", template, len(grants), len(want), grants)
			}
			// ListGrants orders by scope ascending; compare as sets.
			gotSet := make(map[Scope]bool, len(grants))
			for _, grant := range grants {
				gotSet[grant.Scope] = true
			}
			for _, scope := range want {
				if !gotSet[scope] {
					t.Errorf("template %s missing scope %q", template, scope)
				}
			}
		}

		if _, err := roles.CreateFromTemplate(ctx, application.ID, "superuser", "Superuser", RoleTemplate("superuser")); !errors.Is(err, ErrUnknownRoleTemplate) {
			t.Errorf("unknown template error = %v, want ErrUnknownRoleTemplate", err)
		}
		if _, err := ParseRoleTemplate("viewer"); err != nil {
			t.Errorf("ParseRoleTemplate(viewer): %v", err)
		}
		if _, err := ParseRoleTemplate("Viewer"); !errors.Is(err, ErrUnknownRoleTemplate) {
			t.Errorf("ParseRoleTemplate(Viewer) error = %v, want ErrUnknownRoleTemplate (case-sensitive)", err)
		}

		// Templates are not restrictions: a stamped role accepts further
		// grants and grant removals exactly like a hand-built role, and two
		// roles from the same template evolve independently.
		if _, err := roles.AddGrant(ctx, application.ID, "viewer", ScopeContentWrite); err != nil {
			t.Fatalf("AddGrant on templated role: %v", err)
		}
		if err := roles.RemoveGrant(ctx, application.ID, "viewer", ScopeContentRead); err != nil {
			t.Fatalf("RemoveGrant on templated role: %v", err)
		}
		grants, err := roles.ListGrants(ctx, application.ID, "viewer")
		if err != nil {
			t.Fatalf("ListGrants: %v", err)
		}
		if len(grants) != 1 || grants[0].Scope != ScopeContentWrite {
			t.Errorf("edited viewer role grants = %+v, want only content.write", grants)
		}
		if _, err := roles.CreateFromTemplate(ctx, application.ID, "viewer-2", "Viewer 2", RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate second viewer: %v", err)
		}
		second, err := roles.ListGrants(ctx, application.ID, "viewer-2")
		if err != nil {
			t.Fatalf("ListGrants viewer-2: %v", err)
		}
		if len(second) != 1 || second[0].Scope != ScopeContentRead {
			t.Errorf("second viewer role grants = %+v, want the untouched template set", second)
		}
	})
}

// TestRoleGrantPersistence covers role grant add/list/remove on both
// backends, including duplicate and missing-role sentinels.
func TestRoleGrantPersistence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		roles, _, applications, _ := newRoleStore(t, handle)
		application := createTestApplication(t, applications, "grant-app")
		if _, err := roles.Create(ctx, application.ID, "editor", "Editor"); err != nil {
			t.Fatalf("Create: %v", err)
		}

		grant, err := roles.AddGrant(ctx, application.ID, "editor", ScopeContentRead)
		if err != nil {
			t.Fatalf("AddGrant: %v", err)
		}
		if grant.RoleSlug != "editor" || grant.Scope != ScopeContentRead {
			t.Errorf("grant = %+v", grant)
		}
		if _, err := roles.AddGrant(ctx, application.ID, "editor", ScopeContentRead); !errors.Is(err, ErrDuplicateRoleGrant) {
			t.Errorf("duplicate AddGrant error = %v, want ErrDuplicateRoleGrant", err)
		}
		if _, err := roles.AddGrant(ctx, application.ID, "missing", ScopeContentRead); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("AddGrant missing role error = %v, want ErrRoleNotFound", err)
		}
		if _, err := roles.AddGrant(ctx, application.ID, "editor", Scope("")); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("empty scope error = %v, want ErrInvalidScope", err)
		}
		// Environment- and namespace-scoped forms from the ADR-0028
		// vocabulary are storable (the store validates shape only).
		if _, err := roles.AddGrant(ctx, application.ID, "editor", Scope("ns:prod:backend:content.read")); err != nil {
			t.Errorf("AddGrant namespace scope: %v", err)
		}

		grants, err := roles.ListGrants(ctx, application.ID, "editor")
		if err != nil {
			t.Fatalf("ListGrants: %v", err)
		}
		if len(grants) != 2 || grants[0].Scope != ScopeContentRead || grants[1].Scope != Scope("ns:prod:backend:content.read") {
			t.Errorf("ListGrants = %+v, want ASCII-ordered scopes", grants)
		}

		if err := roles.RemoveGrant(ctx, application.ID, "editor", ScopeContentRead); err != nil {
			t.Fatalf("RemoveGrant: %v", err)
		}
		if err := roles.RemoveGrant(ctx, application.ID, "editor", ScopeContentRead); !errors.Is(err, ErrRoleGrantNotFound) {
			t.Errorf("second RemoveGrant error = %v, want ErrRoleGrantNotFound", err)
		}
	})
}

// TestRoleAssignmentPersistence covers user role assignment on both
// backends: assign, list, unassign, duplicate and missing sentinels, and
// the role-expanded scope read the engine consumes.
func TestRoleAssignmentPersistence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		roles, grants, applications, users := newRoleStore(t, handle)
		application := createTestApplication(t, applications, "assign-app")
		user := createTestUser(t, users, "assignee@example.test")
		other := createTestUser(t, users, "other@example.test")
		if _, err := roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate viewer: %v", err)
		}
		if _, err := roles.Create(ctx, application.ID, "editor", "Editor"); err != nil {
			t.Fatalf("Create editor: %v", err)
		}
		if _, err := roles.AddGrant(ctx, application.ID, "editor", ScopeContentWrite); err != nil {
			t.Fatalf("AddGrant: %v", err)
		}

		assignment, err := roles.Assign(ctx, application.ID, user.ID, "viewer")
		if err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if assignment.UserID != user.ID || assignment.RoleSlug != "viewer" {
			t.Errorf("assignment = %+v", assignment)
		}
		if _, err := roles.Assign(ctx, application.ID, user.ID, "viewer"); !errors.Is(err, ErrDuplicateRoleAssignment) {
			t.Errorf("duplicate Assign error = %v, want ErrDuplicateRoleAssignment", err)
		}
		if _, err := roles.Assign(ctx, application.ID, user.ID, "missing"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("Assign missing role error = %v, want ErrRoleNotFound", err)
		}
		if _, err := roles.Assign(ctx, application.ID, "missing-user", "viewer"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("Assign missing user error = %v, want ErrUserNotFound", err)
		}
		if _, err := roles.Assign(ctx, application.ID, other.ID, "editor"); err != nil {
			t.Fatalf("Assign second user: %v", err)
		}
		if _, err := roles.Assign(ctx, application.ID, user.ID, "editor"); err != nil {
			t.Fatalf("Assign second role: %v", err)
		}

		forUser, err := roles.ListAssignmentsForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListAssignmentsForUser: %v", err)
		}
		if len(forUser) != 2 || forUser[0].RoleSlug != "editor" || forUser[1].RoleSlug != "viewer" {
			t.Errorf("ListAssignmentsForUser = %+v, want [editor viewer]", forUser)
		}
		forRole, err := roles.ListAssignmentsForRole(ctx, application.ID, "viewer")
		if err != nil {
			t.Fatalf("ListAssignmentsForRole: %v", err)
		}
		if len(forRole) != 1 || forRole[0].UserID != user.ID {
			t.Errorf("ListAssignmentsForRole = %+v", forRole)
		}

		// The effective-scopes union read (GrantStore.ListEffectiveScopesForUser,
		// ADR-0031 §6) unions the user's role-expanded scopes with direct
		// grants in ONE statement and deduplicates shared scopes.
		scopes, err := grants.ListEffectiveScopesForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListEffectiveScopesForUser: %v", err)
		}
		if len(scopes) != 2 || scopes[0] != ScopeContentRead || scopes[1] != ScopeContentWrite {
			t.Errorf("ListEffectiveScopesForUser = %+v, want [content.read content.write]", scopes)
		}
		// A direct grant unions with the role scopes and a duplicate scope
		// collapses to one entry.
		if _, err := grants.Grant(ctx, application.ID, user.ID, ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		if _, err := grants.Grant(ctx, application.ID, user.ID, ScopeAuditRead); err != nil {
			t.Fatalf("Grant audit.read: %v", err)
		}
		scopes, err = grants.ListEffectiveScopesForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListEffectiveScopesForUser with direct grants: %v", err)
		}
		if len(scopes) != 3 || scopes[0] != ScopeAuditRead || scopes[1] != ScopeContentRead || scopes[2] != ScopeContentWrite {
			t.Errorf("union read = %+v, want deduplicated [audit.read content.read content.write]", scopes)
		}
		if err := grants.Revoke(ctx, application.ID, user.ID, ScopeContentRead); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if err := grants.Revoke(ctx, application.ID, user.ID, ScopeAuditRead); err != nil {
			t.Fatalf("Revoke audit.read: %v", err)
		}
		// A user with no assignments and no grants gets the empty set, never
		// an error.
		third := createTestUser(t, users, "third@example.test")
		empty, err := grants.ListEffectiveScopesForUser(ctx, application.ID, third.ID)
		if err != nil || len(empty) != 0 {
			t.Errorf("ListEffectiveScopesForUser(no grants) = %+v, %v, want empty", empty, err)
		}

		if err := roles.Unassign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("Unassign: %v", err)
		}
		if err := roles.Unassign(ctx, application.ID, user.ID, "viewer"); !errors.Is(err, ErrRoleAssignmentNotFound) {
			t.Errorf("second Unassign error = %v, want ErrRoleAssignmentNotFound", err)
		}
		scopes, err = grants.ListEffectiveScopesForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListEffectiveScopesForUser after Unassign: %v", err)
		}
		if len(scopes) != 1 || scopes[0] != ScopeContentWrite {
			t.Errorf("scopes after Unassign = %+v, want only content.write", scopes)
		}
	})
}

// TestRoleDeleteCascades proves deleting a role removes its grants and
// assignments through the composite foreign keys on both backends, so role
// revocation is immediate and complete.
func TestRoleDeleteCascades(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		roles, grants, applications, users := newRoleStore(t, handle)
		application := createTestApplication(t, applications, "cascade-app")
		user := createTestUser(t, users, "cascade@example.test")
		if _, err := roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := roles.Assign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if err := roles.Delete(ctx, application.ID, "viewer"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got := countRows(t, handle, "application_role_grants"); got != 0 {
			t.Errorf("role grants after Delete = %d, want 0 (cascade)", got)
		}
		if got := countRows(t, handle, "application_role_assignments"); got != 0 {
			t.Errorf("role assignments after Delete = %d, want 0 (cascade)", got)
		}
		scopes, err := grants.ListEffectiveScopesForUser(ctx, application.ID, user.ID)
		if err != nil || len(scopes) != 0 {
			t.Errorf("ListEffectiveScopesForUser after role Delete = %+v, %v, want empty", scopes, err)
		}
	})
}
