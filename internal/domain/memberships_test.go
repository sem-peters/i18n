package domain

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestMembershipAddAndList covers direct user-to-application membership
// (DOM-001) on both backends: add, existence, listings, and duplicate
// rejection.
func TestMembershipAddAndList(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, memberships, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "member-app")
		other := createTestApplication(t, applications, "other-app")
		user := createTestUser(t, users, "member@example.test")
		second := createTestUser(t, users, "second@example.test")

		membership, err := memberships.Add(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		if membership.ApplicationID != application.ID || membership.UserID != user.ID {
			t.Errorf("membership = %+v", membership)
		}
		if membership.CreatedAt.IsZero() {
			t.Error("membership CreatedAt is zero")
		}

		exists, err := memberships.Exists(ctx, application.ID, user.ID)
		if err != nil || !exists {
			t.Errorf("Exists = %t, %v, want true, nil", exists, err)
		}
		exists, err = memberships.Exists(ctx, application.ID, second.ID)
		if err != nil || exists {
			t.Errorf("Exists(second) = %t, %v, want false, nil", exists, err)
		}

		if _, err := memberships.Add(ctx, application.ID, user.ID); !errors.Is(err, ErrDuplicateMembership) {
			t.Errorf("duplicate Add error = %v, want ErrDuplicateMembership", err)
		}

		// Memberships are direct per application: the same user can join a
		// second application, and listings stay application-scoped.
		if _, err := memberships.Add(ctx, other.ID, user.ID); err != nil {
			t.Fatalf("Add to second application: %v", err)
		}
		if _, err := memberships.Add(ctx, application.ID, second.ID); err != nil {
			t.Fatalf("Add second user: %v", err)
		}
		forApplication, err := memberships.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		if len(forApplication) != 2 {
			t.Errorf("ListForApplication = %d memberships, want 2", len(forApplication))
		}
		forUser, err := memberships.ListForUser(ctx, user.ID)
		if err != nil {
			t.Fatalf("ListForUser: %v", err)
		}
		if len(forUser) != 2 {
			t.Errorf("ListForUser = %d memberships, want 2 (one per application)", len(forUser))
		}

		// Removal deletes only the membership row.
		if err := memberships.Remove(ctx, application.ID, second.ID); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if exists, _ := memberships.Exists(ctx, application.ID, second.ID); exists {
			t.Error("membership still exists after Remove")
		}
		if err := memberships.Remove(ctx, application.ID, second.ID); !errors.Is(err, ErrMembershipNotFound) {
			t.Errorf("second Remove error = %v, want ErrMembershipNotFound", err)
		}
	})
}

// TestMembershipValidation covers the existing-application and
// existing-user rules with domain sentinels.
func TestMembershipValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, memberships, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "validation-app")
		user := createTestUser(t, users, "validation@example.test")

		if _, err := memberships.Add(ctx, "01MISSING000000000000000001", user.ID); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := memberships.Add(ctx, application.ID, "01MISSING000000000000000001"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("Add unknown user error = %v, want ErrUserNotFound", err)
		}
		if _, err := memberships.Add(ctx, application.ID, ""); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("Add empty user error = %v, want ErrUserNotFound", err)
		}
		if countRows(t, handle, "application_memberships") != 0 {
			t.Error("invalid adds persisted rows")
		}
	})
}

// TestDesignateInitialOwner covers initial-Owner designation (DOM-003): one
// call persists the direct membership and the complete application-level
// grant set, and nothing else.
func TestDesignateInitialOwner(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, grants, memberships, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "owner-app")
		user := createTestUser(t, users, "owner@example.test")
		bystander := createTestUser(t, users, "bystander@example.test")

		membership, err := memberships.DesignateInitialOwner(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("DesignateInitialOwner: %v", err)
		}
		if membership.ApplicationID != application.ID || membership.UserID != user.ID {
			t.Errorf("membership = %+v", membership)
		}

		// The membership exists and is the only one: no implicit memberships
		// beyond the initial Owner (DOM-003).
		exists, err := memberships.Exists(ctx, application.ID, user.ID)
		if err != nil || !exists {
			t.Errorf("owner membership exists = %t, %v", exists, err)
		}
		all, err := memberships.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		if len(all) != 1 {
			t.Errorf("memberships = %d, want exactly the initial Owner", len(all))
		}

		// The full application-level grant set persisted for the Owner.
		ownerGrants, err := grants.ListForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListForUser grants: %v", err)
		}
		wantScopes := FullApplicationGrantScopes()
		if len(ownerGrants) != len(wantScopes) {
			t.Fatalf("owner grants = %d, want the full set of %d", len(ownerGrants), len(wantScopes))
		}
		for _, scope := range wantScopes {
			has, err := grants.Has(ctx, application.ID, user.ID, scope)
			if err != nil || !has {
				t.Errorf("Has(%q) = %t, %v, want true, nil", scope, has, err)
			}
		}

		// No grants for anyone else and no instance grants: the grant rows are
		// application-scoped only (AUTH-010).
		bystanderGrants, err := grants.ListForUser(ctx, application.ID, bystander.ID)
		if err != nil {
			t.Fatalf("ListForUser bystander: %v", err)
		}
		if len(bystanderGrants) != 0 {
			t.Errorf("bystander grants = %d, want 0 (no implicit grants)", len(bystanderGrants))
		}
		allGrants, err := grants.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication grants: %v", err)
		}
		if len(allGrants) != len(wantScopes) {
			t.Errorf("application grants = %d, want exactly the Owner's full set %d", len(allGrants), len(wantScopes))
		}

		// Designating the same user again is a duplicate membership and writes
		// nothing new.
		if _, err := memberships.DesignateInitialOwner(ctx, application.ID, user.ID); !errors.Is(err, ErrDuplicateMembership) {
			t.Errorf("second designation error = %v, want ErrDuplicateMembership", err)
		}
		if got := countRows(t, handle, "application_grants"); got != len(wantScopes) {
			t.Errorf("grant rows after duplicate designation = %d, want %d", got, len(wantScopes))
		}

		// Unknown user and unknown application are domain sentinels.
		if _, err := memberships.DesignateInitialOwner(ctx, application.ID, "01MISSING000000000000000001"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("unknown user error = %v, want ErrUserNotFound", err)
		}
		if _, err := memberships.DesignateInitialOwner(ctx, "01MISSING000000000000000001", user.ID); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestDesignateInitialOwnerAtomicRollback proves the membership and the full
// grant set commit atomically: when one grant insert fails, the membership
// and every other grant row roll back on both backends.
func TestDesignateInitialOwnerAtomicRollback(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, memberships, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "rollback-app")
		user := createTestUser(t, users, "rollback@example.test")

		// Pre-seed a conflicting grant row directly so the designation's grant
		// insert fails after the membership insert has already run inside the
		// transaction.
		conflictingScope := FullApplicationGrantScopes()[0]
		seed := handle.Backend.Rebind(
			"INSERT INTO application_grants (application_id, user_id, scope, created_at) VALUES (?, ?, ?, ?)")
		if _, err := handle.DB.ExecContext(ctx, seed, application.ID, user.ID, string(conflictingScope), "2026-01-02T03:04:05Z"); err != nil {
			t.Fatalf("seed conflicting grant: %v", err)
		}

		if _, err := memberships.DesignateInitialOwner(ctx, application.ID, user.ID); !errors.Is(err, ErrDuplicateGrant) {
			t.Fatalf("DesignateInitialOwner error = %v, want ErrDuplicateGrant", err)
		}
		if exists, _ := memberships.Exists(ctx, application.ID, user.ID); exists {
			t.Error("membership persisted despite rolled-back designation")
		}
		if got := countRows(t, handle, "application_grants"); got != 1 {
			t.Errorf("grant rows = %d, want only the pre-seeded row (rolled back)", got)
		}
		if got := countRows(t, handle, "application_memberships"); got != 0 {
			t.Errorf("membership rows = %d, want 0 (rolled back)", got)
		}
	})
}

// TestExistingUserLookupIdentityAgnostic proves the existing-user lookup port
// over the real P1-003 user directory is identity-agnostic: a local-password
// account and an account with no local credential (OIDC-only shape) resolve
// identically by ID, and unknown IDs return the domain sentinel.
func TestExistingUserLookupIdentityAgnostic(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		_, _, _, users, clock := newTestStores(t, handle)
		lookup := identityUserDirectory{store: users}

		// A local-password account created through the directory.
		local := createTestUser(t, users, "local@example.test")
		resolved, err := lookup.ExistingUserByID(ctx, local.ID)
		if err != nil {
			t.Fatalf("lookup local user: %v", err)
		}
		if resolved.ID != local.ID {
			t.Errorf("resolved ID = %q, want %q", resolved.ID, local.ID)
		}

		// An OIDC-only-shaped account: a users row with no local_credentials
		// row, inserted directly. The port must resolve it identically —
		// provider-specific mapping is not part of the lookup.
		oidcID := "01OIDC0000000000000000000001"
		now := clock.Now().UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
		insert := handle.Backend.Rebind(
			"INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if _, err := handle.DB.ExecContext(ctx, insert, oidcID, "oidc@example.test", "OIDC User", false, false, now, now); err != nil {
			t.Fatalf("insert OIDC-shaped user: %v", err)
		}
		resolved, err = lookup.ExistingUserByID(ctx, oidcID)
		if err != nil {
			t.Fatalf("lookup OIDC-shaped user: %v", err)
		}
		if resolved.ID != oidcID {
			t.Errorf("resolved ID = %q, want %q", resolved.ID, oidcID)
		}

		// The port returns identity data only: no email, no provider marker.
		if resolved != (ExistingUser{ID: oidcID}) {
			t.Errorf("resolved = %+v, want identity data only", resolved)
		}

		if _, err := lookup.ExistingUserByID(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("unknown ID error = %v, want ErrUserNotFound", err)
		}
	})
}
