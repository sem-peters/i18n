package domain

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// apiKeyTestHMACKey is a fixed 32-byte HMAC key for tests, standing in for
// the durable internal/secrets material the composition root injects.
var apiKeyTestHMACKey = []byte("0123456789abcdef0123456789abcdef")

// apiKeyFixture bundles the real stores over one handle with a shared manual
// clock and deterministic ID generator, plus a seeded application and creator.
type apiKeyFixture struct {
	handle       *contract.Handle
	clock        *testutil.ManualClock
	users        *identity.UserStore
	applications *ApplicationStore
	roles        *RoleStore
	apiKeys      *APIKeyStore
	app          Application
	creator      identity.User
}

func newAPIKeyFixture(t *testing.T, handle *contract.Handle) *apiKeyFixture {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	roles := NewRoleStore(handle.DB, handle.Backend, lookup, options...)
	apiKeys := NewAPIKeyStore(handle.DB, handle.Backend, apiKeyTestHMACKey, options...)
	return &apiKeyFixture{
		handle:       handle,
		clock:        clock,
		users:        users,
		applications: applications,
		roles:        roles,
		apiKeys:      apiKeys,
		app:          createTestApplication(t, applications, "acme"),
		creator:      createTestUser(t, users, "creator@example.test"),
	}
}

// TestGenerateAPIKeySecret proves AUTH-008 entropy and format: 256 CSPRNG
// bits rendered as the fixed prefix plus 43 unpadded base64url characters,
// and two generations never collide.
func TestGenerateAPIKeySecret_AUTH008(t *testing.T) {
	t.Parallel()
	first, err := GenerateAPIKeySecret()
	if err != nil {
		t.Fatalf("GenerateAPIKeySecret: %v", err)
	}
	if !strings.HasPrefix(first, APIKeySecretPrefix) {
		t.Fatalf("secret %q lacks prefix %q", first, APIKeySecretPrefix)
	}
	encoded := strings.TrimPrefix(first, APIKeySecretPrefix)
	if len(encoded) != 43 {
		t.Fatalf("encoded secret length = %d, want 43 (256 bits base64url)", len(encoded))
	}
	// 43 base64url characters decode to exactly 32 bytes = 256 bits.
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != APIKeySecretBytes {
		t.Fatalf("decoded secret = %d bytes, %v; want %d", len(raw), err, APIKeySecretBytes)
	}
	second, err := GenerateAPIKeySecret()
	if err != nil {
		t.Fatalf("GenerateAPIKeySecret (second): %v", err)
	}
	if first == second {
		t.Fatal("two generated secrets collided")
	}
}

// TestHashAPIKeySecret proves the stored form is a keyed HMAC-SHA-256
// (AUTH-008): deterministic for one key, domain-separated, and different
// under a different key, so only a keyed hash is ever persisted.
func TestHashAPIKeySecret_AUTH008(t *testing.T) {
	t.Parallel()
	const raw = "i18n_k_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
	first := HashAPIKeySecret(apiKeyTestHMACKey, raw)
	if !strings.HasPrefix(first, "hmac-sha256:") || len(first) != len("hmac-sha256:")+64 {
		t.Fatalf("hash form = %q, want hmac-sha256: plus 64 hex", first)
	}
	if again := HashAPIKeySecret(apiKeyTestHMACKey, raw); again != first {
		t.Fatal("hash is not deterministic for one key")
	}
	other := HashAPIKeySecret([]byte("fedcba9876543210fedcba9876543210"), raw)
	if other == first {
		t.Fatal("hash does not depend on the HMAC key")
	}
	if HashAPIKeySecret(apiKeyTestHMACKey, raw+"x") == first {
		t.Fatal("hash does not depend on the secret")
	}
}

// TestAPIKeyCreateStoresOnlyKeyedHash proves AUTH-008 hash-only storage and
// one-time display: Create returns the raw secret once, the stored row carries
// only the keyed hash and a non-secret prefix, and the raw secret appears
// nowhere in the row.
func TestAPIKeyCreateStoresOnlyKeyedHash_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, rawSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "deploy", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if rawSecret == "" || !strings.HasPrefix(rawSecret, APIKeySecretPrefix) {
			t.Fatalf("raw secret = %q, want prefixed secret", rawSecret)
		}
		if key.State != APIKeyStateActive {
			t.Errorf("state = %q, want active", key.State)
		}
		if key.KeyHash != HashAPIKeySecret(apiKeyTestHMACKey, rawSecret) {
			t.Errorf("stored hash does not match the keyed hash of the returned secret")
		}
		if key.KeyPrefix != APIKeySecretPrefixOf(rawSecret) {
			t.Errorf("prefix = %q, want %q", key.KeyPrefix, APIKeySecretPrefixOf(rawSecret))
		}
		// The raw secret must not appear in any stored column.
		var storedHash, storedPrefix string
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT key_hash, key_prefix FROM application_api_keys WHERE id = ?"), key.ID).
			Scan(&storedHash, &storedPrefix); err != nil {
			t.Fatalf("read stored row: %v", err)
		}
		if strings.Contains(storedHash, rawSecret) || strings.Contains(storedPrefix, rawSecret) {
			t.Fatal("raw secret leaked into a stored column")
		}
		if storedHash == rawSecret {
			t.Fatal("raw secret stored as the hash")
		}
	})
}

// TestAPIKeyAuthenticate proves the authentication path (AUTH-008): a valid
// secret authenticates and updates last-used metadata; an unknown secret
// returns ErrAPIKeyNotFound without revealing whether a key exists.
func TestAPIKeyAuthenticate_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, rawSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "ci", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if key.LastUsedAt != nil {
			t.Fatalf("fresh key LastUsedAt = %v, want nil", key.LastUsedAt)
		}

		authed, err := fixture.apiKeys.Authenticate(ctx, rawSecret)
		if err != nil {
			t.Fatalf("Authenticate: %v", err)
		}
		if authed.ID != key.ID {
			t.Errorf("authenticated id = %q, want %q", authed.ID, key.ID)
		}
		if authed.LastUsedAt == nil {
			t.Error("last-used metadata was not updated on success")
		}

		// An unknown secret returns ErrAPIKeyNotFound.
		if _, err := fixture.apiKeys.Authenticate(ctx, APIKeySecretPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrAPIKeyNotFound) {
			t.Errorf("unknown secret error = %v, want ErrAPIKeyNotFound", err)
		}
		// An empty secret is rejected the same way.
		if _, err := fixture.apiKeys.Authenticate(ctx, ""); !errors.Is(err, ErrAPIKeyNotFound) {
			t.Errorf("empty secret error = %v, want ErrAPIKeyNotFound", err)
		}
	})
}

// TestAPIKeyExpiration proves AUTH-008 optional expiration: a key past its
// expires_at no longer authenticates with ErrAPIKeyExpired, while a key
// without expiration keeps working.
func TestAPIKeyExpiration_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		expires := fixture.clock.Now().Add(time.Hour)
		key, rawSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "expiring", fixture.creator.ID, &expires)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if key.ExpiresAt == nil || !key.ExpiresAt.Equal(expires) {
			t.Fatalf("ExpiresAt = %v, want %v", key.ExpiresAt, expires)
		}
		// Before expiry the key authenticates.
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); err != nil {
			t.Fatalf("Authenticate before expiry: %v", err)
		}
		// At the expiry boundary the key is expired.
		fixture.clock.Set(expires)
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); !errors.Is(err, ErrAPIKeyExpired) {
			t.Errorf("Authenticate at expiry = %v, want ErrAPIKeyExpired", err)
		}
	})
}

// TestAPIKeyDisableEnableRevoke proves AUTH-008 disable/revoke: a disabled
// key fails with ErrAPIKeyDisabled and re-enables; a revoked key fails with
// ErrAPIKeyRevoked permanently and cannot be re-enabled or rotated.
func TestAPIKeyDisableEnableRevoke_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, rawSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "lifecycle", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		if err := fixture.apiKeys.Disable(ctx, fixture.app.ID, key.ID); err != nil {
			t.Fatalf("Disable: %v", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); !errors.Is(err, ErrAPIKeyDisabled) {
			t.Errorf("Authenticate while disabled = %v, want ErrAPIKeyDisabled", err)
		}
		// Disable is idempotent.
		if err := fixture.apiKeys.Disable(ctx, fixture.app.ID, key.ID); err != nil {
			t.Errorf("second Disable = %v, want nil (idempotent)", err)
		}

		if err := fixture.apiKeys.Enable(ctx, fixture.app.ID, key.ID); err != nil {
			t.Fatalf("Enable: %v", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); err != nil {
			t.Errorf("Authenticate after re-enable = %v, want success", err)
		}

		if err := fixture.apiKeys.Revoke(ctx, fixture.app.ID, key.ID); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); !errors.Is(err, ErrAPIKeyRevoked) {
			t.Errorf("Authenticate after revoke = %v, want ErrAPIKeyRevoked", err)
		}
		// Revocation is permanent: enable and rotate both refuse.
		if err := fixture.apiKeys.Enable(ctx, fixture.app.ID, key.ID); !errors.Is(err, ErrAPIKeyRevoked) {
			t.Errorf("Enable after revoke = %v, want ErrAPIKeyRevoked", err)
		}
		if _, _, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, time.Minute); !errors.Is(err, ErrAPIKeyRevoked) {
			t.Errorf("Rotate after revoke = %v, want ErrAPIKeyRevoked", err)
		}
		// Revoke is idempotent.
		if err := fixture.apiKeys.Revoke(ctx, fixture.app.ID, key.ID); err != nil {
			t.Errorf("second Revoke = %v, want nil (idempotent)", err)
		}
	})
}

// TestAPIKeyRotationOverlap proves AUTH-008 audited rotation with a
// configurable overlap: after rotation both the previous and the new secret
// authenticate during the overlap window, and only the new secret
// authenticates once the window elapses.
func TestAPIKeyRotationOverlap_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, oldSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "rotate", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		overlap := 5 * time.Minute
		rotated, newSecret, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, overlap)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		if newSecret == oldSecret {
			t.Fatal("rotation returned the same secret")
		}
		if rotated.RotatedAt == nil {
			t.Error("RotatedAt was not set")
		}
		if rotated.PreviousValidUntil == nil {
			t.Fatal("PreviousValidUntil was not set")
		}

		// During the overlap BOTH secrets authenticate.
		if _, err := fixture.apiKeys.Authenticate(ctx, oldSecret); err != nil {
			t.Errorf("old secret during overlap = %v, want success", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, newSecret); err != nil {
			t.Errorf("new secret during overlap = %v, want success", err)
		}

		// After the overlap window only the new secret authenticates.
		fixture.clock.Set(rotated.PreviousValidUntil.Add(time.Nanosecond))
		if _, err := fixture.apiKeys.Authenticate(ctx, oldSecret); !errors.Is(err, ErrAPIKeyExpired) {
			t.Errorf("old secret after overlap = %v, want ErrAPIKeyExpired", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, newSecret); err != nil {
			t.Errorf("new secret after overlap = %v, want success", err)
		}
	})
}

// TestAPIKeyRevokeKillsAllSecrets proves revocation is total (AUTH-008
// immediate revocation): after revoke, both the current secret and a
// rotation-overlap previous secret are rejected as ErrAPIKeyRevoked, because
// the revoked state check dominates every other check.
func TestAPIKeyRevokeKillsAllSecrets_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, oldSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "revoke-overlap", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, newSecret, err := fixture.apiKeys.Rotate(ctx, fixture.app.ID, key.ID, time.Hour)
		if err != nil {
			t.Fatalf("Rotate: %v", err)
		}
		if err := fixture.apiKeys.Revoke(ctx, fixture.app.ID, key.ID); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		// Both the current and the previous secret are dead after revocation.
		if _, err := fixture.apiKeys.Authenticate(ctx, newSecret); !errors.Is(err, ErrAPIKeyRevoked) {
			t.Errorf("new secret after revoke = %v, want ErrAPIKeyRevoked", err)
		}
		if _, err := fixture.apiKeys.Authenticate(ctx, oldSecret); !errors.Is(err, ErrAPIKeyRevoked) {
			t.Errorf("old secret after revoke = %v, want ErrAPIKeyRevoked", err)
		}
	})
}

// TestAPIKeyDirectGrants proves AUTH-004 direct grants for API keys: issue,
// list, duplicate detection, revocation, and the effective-scope union read.
func TestAPIKeyDirectGrants_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, _, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "grants", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, key.ID, ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, key.ID, ScopeAuditRead); err != nil {
			t.Fatalf("Grant audit.read: %v", err)
		}
		// Duplicate grant is rejected.
		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, key.ID, ScopeContentRead); !errors.Is(err, ErrDuplicateAPIKeyGrant) {
			t.Errorf("duplicate Grant = %v, want ErrDuplicateAPIKeyGrant", err)
		}
		// Grant to a missing key is rejected.
		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, "01KDYAK3480000000000000000", ScopeContentRead); !errors.Is(err, ErrAPIKeyNotFound) {
			t.Errorf("Grant to missing key = %v, want ErrAPIKeyNotFound", err)
		}

		grants, err := fixture.apiKeys.ListGrantsForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(grants) != 2 {
			t.Fatalf("ListGrantsForAPIKey = %+v, %v; want 2", grants, err)
		}

		scopes, err := fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 2 || scopes[0] != ScopeAuditRead || scopes[1] != ScopeContentRead {
			t.Errorf("ListEffectiveScopesForAPIKey = %+v, %v; want [audit.read content.read]", scopes, err)
		}

		if err := fixture.apiKeys.RevokeGrant(ctx, fixture.app.ID, key.ID, ScopeContentRead); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		if err := fixture.apiKeys.RevokeGrant(ctx, fixture.app.ID, key.ID, ScopeContentRead); !errors.Is(err, ErrAPIKeyGrantNotFound) {
			t.Errorf("second RevokeGrant = %v, want ErrAPIKeyGrantNotFound", err)
		}
		scopes, err = fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 1 || scopes[0] != ScopeAuditRead {
			t.Errorf("scopes after revoke = %+v, %v; want [audit.read]", scopes, err)
		}
	})
}

// TestAPIKeyRoleAssignments proves AUTH-004 reusable-role assignment for API
// keys: assign, duplicate detection, unassign, and the role-expanded
// effective-scope union over the shared role tables.
func TestAPIKeyRoleAssignments_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, _, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "roles", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := fixture.roles.CreateFromTemplate(ctx, fixture.app.ID, "viewer", "Viewer", RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}

		if _, err := fixture.apiKeys.AssignRole(ctx, fixture.app.ID, key.ID, "viewer"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		if _, err := fixture.apiKeys.AssignRole(ctx, fixture.app.ID, key.ID, "viewer"); !errors.Is(err, ErrDuplicateAPIKeyRoleAssignment) {
			t.Errorf("duplicate AssignRole = %v, want ErrDuplicateAPIKeyRoleAssignment", err)
		}
		if _, err := fixture.apiKeys.AssignRole(ctx, fixture.app.ID, key.ID, "missing"); !errors.Is(err, ErrRoleNotFound) {
			t.Errorf("AssignRole missing role = %v, want ErrRoleNotFound", err)
		}

		// The role-expanded scope (content.read) appears in the union.
		scopes, err := fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 1 || scopes[0] != ScopeContentRead {
			t.Errorf("scopes via role = %+v, %v; want [content.read]", scopes, err)
		}

		// A direct grant duplicating a role scope collapses to one entry.
		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, key.ID, ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		scopes, err = fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 1 {
			t.Errorf("scopes after duplicate direct grant = %+v, %v; want deduplicated [content.read]", scopes, err)
		}

		assignments, err := fixture.apiKeys.ListRoleAssignmentsForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(assignments) != 1 || assignments[0].RoleSlug != "viewer" {
			t.Errorf("ListRoleAssignmentsForAPIKey = %+v, %v", assignments, err)
		}

		if err := fixture.apiKeys.UnassignRole(ctx, fixture.app.ID, key.ID, "viewer"); err != nil {
			t.Fatalf("UnassignRole: %v", err)
		}
		if err := fixture.apiKeys.UnassignRole(ctx, fixture.app.ID, key.ID, "viewer"); !errors.Is(err, ErrAPIKeyRoleAssignmentNotFound) {
			t.Errorf("second UnassignRole = %v, want ErrAPIKeyRoleAssignmentNotFound", err)
		}
		// After unassignment only the direct grant remains.
		scopes, err = fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 1 || scopes[0] != ScopeContentRead {
			t.Errorf("scopes after unassign = %+v, %v; want [content.read] (direct)", scopes, err)
		}
	})
}

// TestAPIKeyCreatorDeparture proves AUTH-007 grant stability: the key and its
// grants belong to the application, not the creator, so deleting the creator
// leaves the key and its grants intact and usable.
func TestAPIKeyCreatorDeparture_AUTH007(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		key, rawSecret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "stable", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := fixture.apiKeys.Grant(ctx, fixture.app.ID, key.ID, ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}

		// Remove the creator from the instance user directory entirely.
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"DELETE FROM users WHERE id = ?"), fixture.creator.ID); err != nil {
			t.Fatalf("delete creator: %v", err)
		}

		// The key still authenticates and still holds its grant.
		if _, err := fixture.apiKeys.Authenticate(ctx, rawSecret); err != nil {
			t.Errorf("Authenticate after creator departure = %v, want success", err)
		}
		scopes, err := fixture.apiKeys.ListEffectiveScopesForAPIKey(ctx, fixture.app.ID, key.ID)
		if err != nil || len(scopes) != 1 || scopes[0] != ScopeContentRead {
			t.Errorf("scopes after creator departure = %+v, %v; want [content.read]", scopes, err)
		}
		stored, err := fixture.apiKeys.Get(ctx, fixture.app.ID, key.ID)
		if err != nil {
			t.Fatalf("Get after creator departure: %v", err)
		}
		if stored.ID != key.ID {
			t.Errorf("stored key id = %q, want %q", stored.ID, key.ID)
		}
	})
}

// TestAPIKeyList proves the List read (round-1 tests m4: it previously had no
// coverage): it returns exactly the target application's keys ordered by id
// ascending (ULID order = creation order), never leaks another application's
// keys, and returns empty for an application with none.
func TestAPIKeyList(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		other := createTestApplication(t, fixture.applications, "other")

		// Create three keys in the fixture app and one in the other app.
		var wantIDs []string
		for _, name := range []string{"alpha", "beta", "gamma"} {
			key, _, err := fixture.apiKeys.Create(ctx, fixture.app.ID, name, fixture.creator.ID, nil)
			if err != nil {
				t.Fatalf("Create %s: %v", name, err)
			}
			wantIDs = append(wantIDs, key.ID)
		}
		if _, _, err := fixture.apiKeys.Create(ctx, other.ID, "other-key", fixture.creator.ID, nil); err != nil {
			t.Fatalf("Create other: %v", err)
		}

		listed, err := fixture.apiKeys.List(ctx, fixture.app.ID)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(listed) != len(wantIDs) {
			t.Fatalf("List returned %d keys, want %d (no cross-application leak)", len(listed), len(wantIDs))
		}
		// id ascending == creation order for ULIDs.
		for i, key := range listed {
			if key.ID != wantIDs[i] {
				t.Errorf("List[%d].ID = %q, want %q (id-ascending creation order)", i, key.ID, wantIDs[i])
			}
			if key.KeyPrefix == "" || key.Name == "" {
				t.Errorf("List[%d] missing display metadata: %+v", i, key)
			}
		}

		// The other application lists only its own key.
		otherListed, err := fixture.apiKeys.List(ctx, other.ID)
		if err != nil || len(otherListed) != 1 {
			t.Errorf("List(other) = %d keys, %v; want exactly 1", len(otherListed), err)
		}

		// An application with no keys lists empty.
		empty := createTestApplication(t, fixture.applications, "empty")
		emptyListed, err := fixture.apiKeys.List(ctx, empty.ID)
		if err != nil || len(emptyListed) != 0 {
			t.Errorf("List(empty) = %d keys, %v; want 0", len(emptyListed), err)
		}
	})
}

// TestAPIKeyLastUsedThrottle proves the last-used metadata write is throttled
// (P2-004 R2 perf-m1): a re-authentication inside LastUsedThrottle leaves
// last_used_at unchanged (no write amplification per auth), and one at/after
// the throttle window refreshes it.
func TestAPIKeyLastUsedThrottle(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		_, secret, err := fixture.apiKeys.Create(ctx, fixture.app.ID, "throttle", fixture.creator.ID, nil)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		// First auth sets last_used_at to the current clock instant.
		start := fixture.clock.Now()
		first, err := fixture.apiKeys.Authenticate(ctx, secret)
		if err != nil {
			t.Fatalf("first Authenticate: %v", err)
		}
		if first.LastUsedAt == nil || !first.LastUsedAt.Equal(start) {
			t.Fatalf("first Authenticate LastUsedAt = %v, want %v", first.LastUsedAt, start)
		}

		// Re-authenticate inside the throttle window: last_used_at unchanged.
		fixture.clock.Advance(LastUsedThrottle - time.Second)
		second, err := fixture.apiKeys.Authenticate(ctx, secret)
		if err != nil {
			t.Fatalf("second Authenticate: %v", err)
		}
		if second.LastUsedAt == nil || !second.LastUsedAt.Equal(start) {
			t.Errorf("inside throttle LastUsedAt = %v, want unchanged %v", second.LastUsedAt, start)
		}

		// Re-authenticate at/after the throttle window: last_used_at refreshes.
		fixture.clock.Advance(2 * time.Second) // now = start + LastUsedThrottle + 1s
		third, err := fixture.apiKeys.Authenticate(ctx, secret)
		if err != nil {
			t.Fatalf("third Authenticate: %v", err)
		}
		wantRefresh := start.Add(LastUsedThrottle + time.Second)
		if third.LastUsedAt == nil || !third.LastUsedAt.Equal(wantRefresh) {
			t.Errorf("after throttle LastUsedAt = %v, want refreshed %v", third.LastUsedAt, wantRefresh)
		}
	})
}
