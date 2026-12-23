package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

func TestUserCreateAndLookup(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		store := NewUserStore(db, backend, WithUserClock(clock.Now))
		hasher := newTestHasher(t)
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}

		user, err := store.Create(ctx, "user@example.test", "Test User", hash)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if user.ID == "" || len(user.ID) != 26 {
			t.Errorf("user ID = %q, want a 26-character ULID", user.ID)
		}
		if user.Disabled {
			t.Error("new user is disabled")
		}
		if user.IsInstanceAdministrator {
			t.Error("new user has the instance-administrator marker; persistence is P1-005 scope")
		}
		if !user.CreatedAt.Equal(clock.Now()) {
			t.Errorf("CreatedAt = %v, want the injected clock %v", user.CreatedAt, clock.Now())
		}

		byEmail, err := store.ByEmail(ctx, "user@example.test")
		if err != nil {
			t.Fatalf("ByEmail: %v", err)
		}
		if byEmail.ID != user.ID || byEmail.DisplayName != "Test User" {
			t.Errorf("ByEmail = %+v, want %+v", byEmail, user)
		}
		byID, err := store.ByID(ctx, user.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if byID.Email != "user@example.test" {
			t.Errorf("ByID email = %q", byID.Email)
		}

		// The credential round-trips through the login lookup.
		credUser, passwordHash, err := store.CredentialByEmail(ctx, "user@example.test")
		if err != nil {
			t.Fatalf("CredentialByEmail: %v", err)
		}
		if credUser.ID != user.ID {
			t.Errorf("CredentialByEmail user ID = %q, want %q", credUser.ID, user.ID)
		}
		if !mustVerify(t, hasher, passwordHash, "correct-horse-42") {
			t.Error("stored password hash does not verify")
		}
	})
}

func TestUserCreateDuplicateEmail(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		store := NewUserStore(db, backend, WithUserClock(newManualClock().Now))
		hasher := newTestHasher(t)
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		if _, err := store.Create(ctx, "dup@example.test", "First", hash); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := store.Create(ctx, "dup@example.test", "Second", hash); !errors.Is(err, ErrDuplicateEmail) {
			t.Errorf("duplicate Create error = %v, want ErrDuplicateEmail", err)
		}
	})
}

func TestUserCreateValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		store := NewUserStore(db, backend, WithUserClock(newManualClock().Now))
		hasher := newTestHasher(t)
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		for _, email := range []string{"", "a", "no-at-sign", "two@@at", "@domain", "local@", " padded@example.test"} {
			if _, err := store.Create(ctx, email, "Name", hash); !errors.Is(err, ErrInvalidEmail) {
				t.Errorf("Create(%q) error = %v, want ErrInvalidEmail", email, err)
			}
		}
		if _, err := store.Create(ctx, "ok@example.test", "", hash); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("empty display name error = %v, want ErrInvalidDisplayName", err)
		}
		if _, err := store.Create(ctx, "ok@example.test", "Name", ""); err == nil {
			t.Error("empty password hash accepted")
		}
	})
}

func TestUserLookupMissing(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		store := NewUserStore(db, backend, WithUserClock(newManualClock().Now))
		if _, err := store.ByEmail(ctx, "missing@example.test"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("ByEmail error = %v, want ErrUserNotFound", err)
		}
		if _, err := store.ByID(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("ByID error = %v, want ErrUserNotFound", err)
		}
		if _, _, err := store.CredentialByEmail(ctx, "missing@example.test"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("CredentialByEmail error = %v, want ErrUserNotFound", err)
		}
	})
}

func TestUserWithoutLocalCredential(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		store := NewUserStore(db, backend, WithUserClock(clock.Now))
		// An OIDC-only user (P1-004 shape): a users row with no
		// local_credentials row.
		now := formatTimestamp(clock.Now())
		insert := backend.Rebind("INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if _, err := db.ExecContext(ctx, insert, "01OIDCONLY00000000000000001", "oidc@example.test", "OIDC User", false, false, now, now); err != nil {
			t.Fatalf("insert OIDC-only user: %v", err)
		}
		if _, _, err := store.CredentialByEmail(ctx, "oidc@example.test"); !errors.Is(err, ErrNoLocalCredential) {
			t.Errorf("CredentialByEmail error = %v, want ErrNoLocalCredential", err)
		}
		// The directory lookup still finds the user.
		if _, err := store.ByEmail(ctx, "oidc@example.test"); err != nil {
			t.Errorf("ByEmail: %v", err)
		}
	})
}

func TestUserDisableEnable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		store := NewUserStore(db, backend, WithUserClock(clock.Now))
		hasher := newTestHasher(t)
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		user, err := store.Create(ctx, "disable@example.test", "Disable Me", hash)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := store.SetDisabled(ctx, user.ID, true); err != nil {
			t.Fatalf("SetDisabled(true): %v", err)
		}
		loaded, err := store.ByID(ctx, user.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if !loaded.Disabled {
			t.Error("user is not disabled after SetDisabled(true)")
		}
		if err := store.SetDisabled(ctx, user.ID, false); err != nil {
			t.Fatalf("SetDisabled(false): %v", err)
		}
		loaded, err = store.ByID(ctx, user.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if loaded.Disabled {
			t.Error("user is still disabled after SetDisabled(false)")
		}
		if err := store.SetDisabled(ctx, "01MISSING000000000000000001", true); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("SetDisabled(missing) error = %v, want ErrUserNotFound", err)
		}
	})
}
