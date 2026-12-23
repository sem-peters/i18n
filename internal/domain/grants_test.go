package domain

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestGrantPersistence covers application-level grant persistence on both
// backends: grant, has, list, duplicate rejection, and revocation.
func TestGrantPersistence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, grants, _, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "grant-app")
		other := createTestApplication(t, applications, "other-app")
		user := createTestUser(t, users, "grantee@example.test")
		second := createTestUser(t, users, "second@example.test")

		grant, err := grants.Grant(ctx, application.ID, user.ID, ScopeContentRead)
		if err != nil {
			t.Fatalf("Grant: %v", err)
		}
		if grant.ApplicationID != application.ID || grant.UserID != user.ID || grant.Scope != ScopeContentRead {
			t.Errorf("grant = %+v", grant)
		}
		if grant.CreatedAt.IsZero() {
			t.Error("grant CreatedAt is zero")
		}

		has, err := grants.Has(ctx, application.ID, user.ID, ScopeContentRead)
		if err != nil || !has {
			t.Errorf("Has = %t, %v, want true, nil", has, err)
		}
		has, err = grants.Has(ctx, application.ID, user.ID, ScopeContentWrite)
		if err != nil || has {
			t.Errorf("Has(write) = %t, %v, want false, nil", has, err)
		}

		if _, err := grants.Grant(ctx, application.ID, user.ID, ScopeContentRead); !errors.Is(err, ErrDuplicateGrant) {
			t.Errorf("duplicate Grant error = %v, want ErrDuplicateGrant", err)
		}

		// Grants are application-scoped rows: the same user and scope in a
		// different application is an independent grant.
		if _, err := grants.Grant(ctx, other.ID, user.ID, ScopeContentRead); err != nil {
			t.Fatalf("Grant in second application: %v", err)
		}
		if _, err := grants.Grant(ctx, application.ID, second.ID, ScopeAuditRead); err != nil {
			t.Fatalf("Grant to second user: %v", err)
		}
		forUser, err := grants.ListForUser(ctx, application.ID, user.ID)
		if err != nil {
			t.Fatalf("ListForUser: %v", err)
		}
		if len(forUser) != 1 || forUser[0].Scope != ScopeContentRead {
			t.Errorf("ListForUser = %+v, want only content.read in this application", forUser)
		}
		forApplication, err := grants.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		if len(forApplication) != 2 {
			t.Errorf("ListForApplication = %d grants, want 2", len(forApplication))
		}

		// Revocation is immediate and idempotent-rejected.
		if err := grants.Revoke(ctx, application.ID, user.ID, ScopeContentRead); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if has, _ := grants.Has(ctx, application.ID, user.ID, ScopeContentRead); has {
			t.Error("grant still present after Revoke")
		}
		if err := grants.Revoke(ctx, application.ID, user.ID, ScopeContentRead); !errors.Is(err, ErrGrantNotFound) {
			t.Errorf("second Revoke error = %v, want ErrGrantNotFound", err)
		}
		// The same scope in the other application is untouched.
		if has, _ := grants.Has(ctx, other.ID, user.ID, ScopeContentRead); !has {
			t.Error("revocation leaked across applications")
		}
	})
}

// TestGrantValidation covers scope validation and the existing-application /
// existing-user rules.
func TestGrantValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, grants, _, users, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "grant-validation-app")
		user := createTestUser(t, users, "grant-validation@example.test")

		for _, scope := range []Scope{"", " padded", "padded ", "two words", Scope(strings.Repeat("x", 129)), "scope\ttab"} {
			if _, err := grants.Grant(ctx, application.ID, user.ID, scope); !errors.Is(err, ErrInvalidScope) {
				t.Errorf("Grant(scope %q) error = %v, want ErrInvalidScope", scope, err)
			}
		}
		if _, err := grants.Grant(ctx, "01MISSING000000000000000001", user.ID, ScopeContentRead); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Grant unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := grants.Grant(ctx, application.ID, "01MISSING000000000000000001", ScopeContentRead); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("Grant unknown user error = %v, want ErrUserNotFound", err)
		}
		if countRows(t, handle, "application_grants") != 0 {
			t.Error("invalid grants persisted rows")
		}
	})
}

// TestFullApplicationGrantScopes pins the full application-level grant set
// the initial Owner receives (DOM-003): exact contents, stable order,
// uniqueness, validity, and copy semantics.
func TestFullApplicationGrantScopes(t *testing.T) {
	t.Parallel()
	want := []Scope{
		ScopeContentRead,
		ScopeContentWrite,
		ScopeContentAutoTranslate,
		ScopeEnvironmentCopy,
		ScopeEnvironmentExactReplace,
		ScopeStructureManage,
		ScopeApplicationManage,
		ScopeAccessManage,
		ScopeAuditRead,
	}
	got := FullApplicationGrantScopes()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FullApplicationGrantScopes() = %v, want %v", got, want)
	}
	seen := map[Scope]bool{}
	for _, scope := range got {
		if seen[scope] {
			t.Errorf("duplicate scope %q in the full grant set", scope)
		}
		seen[scope] = true
		if err := ValidateScope(scope); err != nil {
			t.Errorf("scope %q in the full grant set is invalid: %v", scope, err)
		}
	}
	// The set covers every application-level action row of the AUTH-003 scope
	// matrix; instance-level creation is deliberately absent (AUTH-010: the
	// initial Owner receives full application grants but no instance grants).
	for _, scope := range got {
		if strings.HasPrefix(string(scope), "instance") {
			t.Errorf("instance-level scope %q must not be in the application grant set", scope)
		}
	}

	// Copy semantics: mutating the returned slice cannot change the set.
	got[0] = "mutated"
	if FullApplicationGrantScopes()[0] == "mutated" {
		t.Error("FullApplicationGrantScopes returned a shared slice")
	}
	// Stable order across calls.
	if !reflect.DeepEqual(FullApplicationGrantScopes(), want) {
		t.Error("FullApplicationGrantScopes order is not stable across calls")
	}
}

// TestValidateScope covers the scope string rule directly.
func TestValidateScope(t *testing.T) {
	t.Parallel()
	for _, scope := range []Scope{ScopeContentRead, "a", "content.read", "x-y_z"} {
		if err := ValidateScope(scope); err != nil {
			t.Errorf("ValidateScope(%q) = %v, want nil", scope, err)
		}
	}
	for _, scope := range []Scope{"", Scope(strings.Repeat("x", 129)), " padded", "padded ", "two words", "tab\there", "unicode-é"} {
		if err := ValidateScope(scope); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("ValidateScope(%q) = %v, want ErrInvalidScope", scope, err)
		}
	}
}
