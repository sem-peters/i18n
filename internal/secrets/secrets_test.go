package secrets

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// openSecretsTestDB opens an isolated database through the real adapter and
// applies the production migrations, so secrets tests exercise the real
// instance_secrets schema.
func openSecretsTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{
			Backend:   contract.BackendSQLite,
			Directory: t.TempDir(),
		})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{
			Backend: contract.BackendPostgreSQL,
			DSN:     dsn,
		})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openSecretsTestDB(t, backend))
		})
	}
}

var testKEK = []byte("0123456789abcdef0123456789abcdef")

// TestLoadOrCreateDurable proves a generated key persists across store
// instances (the durable replacement for the P1-003/P1-004 ephemeral per-boot
// keys): a fresh store over the same database loads the identical material.
func TestLoadOrCreateDurable(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		first, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		key1, err := first.LoadOrCreate(ctx, NamePasswordPepper, 32)
		if err != nil {
			t.Fatalf("LoadOrCreate: %v", err)
		}
		if len(key1) != 32 {
			t.Fatalf("key length = %d, want 32", len(key1))
		}

		// A brand-new store instance (simulating a restart) loads the same
		// key, not a fresh random one.
		second, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore second: %v", err)
		}
		key2, err := second.LoadOrCreate(ctx, NamePasswordPepper, 32)
		if err != nil {
			t.Fatalf("LoadOrCreate second: %v", err)
		}
		if !bytes.Equal(key1, key2) {
			t.Error("key material changed across store instances; the key is not durable")
		}

		// Distinct names hold distinct material.
		other, err := second.LoadOrCreate(ctx, NameOIDCPKCE, 32)
		if err != nil {
			t.Fatalf("LoadOrCreate other: %v", err)
		}
		if bytes.Equal(key1, other) {
			t.Error("distinct secret names share key material")
		}
	})
}

// TestEncryptedAtRest proves that with a KEK configured the stored material
// is AES-256-GCM encrypted (never plaintext beside the database, ADR-0014)
// and round-trips correctly.
func TestEncryptedAtRest(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store, err := NewStore(handle, handle.Backend, WithKEK(testKEK))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if !store.ReportsEncrypted() {
			t.Error("ReportsEncrypted = false with a KEK configured")
		}
		key, err := store.LoadOrCreate(ctx, "audit-hmac-test", 32)
		if err != nil {
			t.Fatalf("LoadOrCreate: %v", err)
		}

		// The stored column must not contain the plaintext key.
		var material string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind("SELECT material FROM instance_secrets WHERE name = ?"), "audit-hmac-test").Scan(&material); err != nil {
			t.Fatalf("read material: %v", err)
		}
		if !strings.HasPrefix(material, encryptedPrefix) {
			t.Errorf("stored material form = %q prefix, want %q (encrypted)", material, encryptedPrefix)
		}
		if strings.Contains(material, string(key)) {
			t.Error("stored material contains the plaintext key")
		}

		// A fresh store with the same KEK decrypts the same key.
		second, err := NewStore(handle, handle.Backend, WithKEK(testKEK))
		if err != nil {
			t.Fatalf("NewStore second: %v", err)
		}
		loaded, err := second.Load(ctx, "audit-hmac-test")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !bytes.Equal(key, loaded) {
			t.Error("decrypted key differs from the original")
		}

		// A wrong KEK fails closed.
		wrongKEK := []byte("ffffffffffabcdef0123456789abcdef")
		third, err := NewStore(handle, handle.Backend, WithKEK(wrongKEK))
		if err != nil {
			t.Fatalf("NewStore third: %v", err)
		}
		if _, err := third.Load(ctx, "audit-hmac-test"); !errors.Is(err, ErrInvalidMaterial) {
			t.Errorf("Load with wrong KEK error = %v, want ErrInvalidMaterial", err)
		}
	})
}

// TestPlaintextFormWithoutKEK proves that without a KEK the material is
// stored in the explicit plaintext form and ReportsEncrypted is false so the
// composition root warns the operator (SEC-003 operator risk).
func TestPlaintextFormWithoutKEK(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if store.ReportsEncrypted() {
			t.Error("ReportsEncrypted = true without a KEK")
		}
		if _, err := store.LoadOrCreate(ctx, NamePasswordPepper, 32); err != nil {
			t.Fatalf("LoadOrCreate: %v", err)
		}
		var material string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind("SELECT material FROM instance_secrets WHERE name = ?"), NamePasswordPepper).Scan(&material); err != nil {
			t.Fatalf("read material: %v", err)
		}
		if !strings.HasPrefix(material, plaintextPrefix) {
			t.Errorf("stored material form = %q prefix, want %q (plaintext)", material, plaintextPrefix)
		}
	})
}

// TestLoadNotFound proves Load of an unknown name returns ErrNotFound.
func TestLoadNotFound(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		store, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if _, err := store.Load(context.Background(), "no-such-key"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Load error = %v, want ErrNotFound", err)
		}
	})
}

// TestKEKLengthValidation proves NewStore rejects a KEK that is not exactly
// 32 bytes.
func TestKEKLengthValidation(t *testing.T) {
	t.Parallel()
	handle := openSecretsTestDB(t, contract.BackendSQLite)
	if _, err := NewStore(handle, handle.Backend, WithKEK([]byte("short"))); err == nil {
		t.Error("NewStore accepted a 5-byte KEK")
	}
}

// TestGenerateMinimumLength proves LoadOrCreate refuses to generate keys
// shorter than 16 bytes.
func TestGenerateMinimumLength(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		store, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if _, err := store.LoadOrCreate(context.Background(), "tiny", 8); err == nil {
			t.Error("LoadOrCreate accepted an 8-byte key request")
		}
	})
}

// TestDeleteRemovesMaterial proves Delete removes the row so a later
// LoadOrCreate generates fresh material (rotation drill primitive).
func TestDeleteRemovesMaterial(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store, err := NewStore(handle, handle.Backend)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		first, err := store.LoadOrCreate(ctx, NamePasswordPepper, 32)
		if err != nil {
			t.Fatalf("LoadOrCreate: %v", err)
		}
		if err := store.Delete(ctx, NamePasswordPepper); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := store.Load(ctx, NamePasswordPepper); !errors.Is(err, ErrNotFound) {
			t.Errorf("Load after Delete error = %v, want ErrNotFound", err)
		}
		second, err := store.LoadOrCreate(ctx, NamePasswordPepper, 32)
		if err != nil {
			t.Fatalf("LoadOrCreate after delete: %v", err)
		}
		if bytes.Equal(first, second) {
			t.Error("key material unchanged after delete+recreate")
		}
	})
}

// TestFixedClockTimestamps proves the store stamps rows from its injected
// clock.
func TestFixedClockTimestamps(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixed := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		store, err := NewStore(handle, handle.Backend, WithClock(func() time.Time { return fixed }))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if _, err := store.LoadOrCreate(ctx, NamePasswordPepper, 32); err != nil {
			t.Fatalf("LoadOrCreate: %v", err)
		}
		var created string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind("SELECT created_at FROM instance_secrets WHERE name = ?"), NamePasswordPepper).Scan(&created); err != nil {
			t.Fatalf("read created_at: %v", err)
		}
		parsed, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			t.Fatalf("parse created_at: %v", err)
		}
		if !parsed.Equal(fixed) {
			t.Errorf("created_at = %v, want %v", parsed, fixed)
		}
	})
}

// TestCiphertextSwapDetected proves the secret name is bound as AES-GCM AAD
// (review M3): copying one row's encrypted material over another row's name
// fails authentication on load, so key material cannot be swapped between
// instance_secrets rows undetected.
func TestCiphertextSwapDetected(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store, err := NewStore(handle, handle.Backend, WithKEK(testKEK))
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		if _, err := store.LoadOrCreate(ctx, NamePasswordPepper, 32); err != nil {
			t.Fatalf("LoadOrCreate pepper: %v", err)
		}
		if _, err := store.LoadOrCreate(ctx, NameOIDCPKCE, 32); err != nil {
			t.Fatalf("LoadOrCreate pkce: %v", err)
		}
		// Swap: copy the pepper's ciphertext over the PKCE row's name.
		var pepperMaterial string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT material FROM instance_secrets WHERE name = ?"), NamePasswordPepper).Scan(&pepperMaterial); err != nil {
			t.Fatalf("read pepper material: %v", err)
		}
		if _, err := handle.ExecContext(ctx, handle.Backend.Rebind(
			"UPDATE instance_secrets SET material = ? WHERE name = ?"), pepperMaterial, NameOIDCPKCE); err != nil {
			t.Fatalf("swap material: %v", err)
		}
		// Loading the PKCE name now fails authentication: the ciphertext was
		// sealed with the pepper name as AAD.
		if _, err := store.Load(ctx, NameOIDCPKCE); !errors.Is(err, ErrInvalidMaterial) {
			t.Errorf("Load swapped row error = %v, want ErrInvalidMaterial (AAD name binding)", err)
		}
		// The untouched pepper row still loads correctly.
		if _, err := store.Load(ctx, NamePasswordPepper); err != nil {
			t.Errorf("Load untouched row: %v", err)
		}
	})
}

// TestEmptyKEKRejected proves WithKEK with an empty or wrong-length key is
// rejected by NewStore rather than silently treated as "no KEK" (review:
// Quality minor#6).
func TestEmptyKEKRejected(t *testing.T) {
	t.Parallel()
	handle := openSecretsTestDB(t, contract.BackendSQLite)
	for _, kek := range [][]byte{nil, {}, []byte("short"), make([]byte, 31), make([]byte, 33)} {
		if _, err := NewStore(handle, handle.Backend, WithKEK(kek)); err == nil {
			t.Errorf("NewStore accepted a %d-byte KEK", len(kek))
		}
	}
	// A correct 32-byte KEK is accepted.
	if _, err := NewStore(handle, handle.Backend, WithKEK(testKEK)); err != nil {
		t.Errorf("NewStore rejected a valid 32-byte KEK: %v", err)
	}
	// No WithKEK call at all is the supported unencrypted mode.
	if _, err := NewStore(handle, handle.Backend); err != nil {
		t.Errorf("NewStore without KEK: %v", err)
	}
}
