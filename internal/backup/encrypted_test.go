package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// testKeyProvider returns fixed key material per key ID.
func testKeyProvider(material []byte) KeyProvider {
	return KeyProviderFunc(func(_ context.Context, _ string) ([]byte, error) {
		return material, nil
	})
}

var testEncryptionKey = []byte("0123456789abcdef0123456789abcdef")

// TestEncryptedBackupRoundTrip proves the P8-002 encrypted backup flow on
// both backends: EncryptCreate produces an encrypted payload plus outer
// manifest (key identity only, checkpoint hash present, no plaintext
// remainder), and DecryptRestore restores a fresh node with content and
// audit-chain verification.
func TestEncryptedBackupRoundTrip(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			ctx := context.Background()
			source := openBackupTestDB(t, backend)
			keySource := seedReferenceDataset(t, ctx, source)

			destDir := filepath.Join(t.TempDir(), "backup-1")
			manifest, err := EncryptCreate(ctx, source, source.Backend, destDir, "backup-key-1",
				testKeyProvider(testEncryptionKey), time.Date(2026, time.January, 3, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatalf("EncryptCreate: %v", err)
			}
			if manifest.SchemaVersion != EncryptedManifestSchemaVersion || manifest.Cipher != CipherSuite {
				t.Errorf("manifest = %+v, want schema %q cipher %q", manifest, EncryptedManifestSchemaVersion, CipherSuite)
			}
			if manifest.KeyID != "backup-key-1" {
				t.Errorf("keyId = %q, want backup-key-1", manifest.KeyID)
			}
			if manifest.AuditCheckpointHash == "" {
				t.Error("outer manifest lacks the audit checkpoint hash (ADR-0014)")
			}
			if manifest.ChunkCount < 1 {
				t.Error("chunkCount < 1")
			}

			// No plaintext remainder: the .plaintext working directory is
			// removed and no .jsonl files remain in the artifact directory.
			if _, err := os.Stat(filepath.Join(destDir, ".plaintext")); !os.IsNotExist(err) {
				t.Error("plaintext working directory was not removed")
			}
			leftover, _ := filepath.Glob(filepath.Join(destDir, "**", "*.jsonl"))
			if len(leftover) != 0 {
				t.Errorf("plaintext table files remain: %v", leftover)
			}
			// The payload must not contain readable plaintext markers.
			payload, err := os.ReadFile(filepath.Join(destDir, encryptedPayloadName))
			if err != nil {
				t.Fatalf("read payload: %v", err)
			}
			if strings.Contains(string(payload), "admin@example.test") || strings.Contains(string(payload), "manifest.json") {
				t.Error("encrypted payload contains readable plaintext")
			}
			// The outer manifest must not contain key material.
			rawManifest, err := os.ReadFile(filepath.Join(destDir, encryptedManifestName))
			if err != nil {
				t.Fatalf("read outer manifest: %v", err)
			}
			if strings.Contains(string(rawManifest), string(testEncryptionKey)) {
				t.Error("outer manifest leaks key material")
			}

			// Decrypt + restore into a fresh node.
			target := openBackupTestDB(t, backend)
			restored, err := DecryptRestore(ctx, target, target.Backend, destDir, "backup-key-1",
				testKeyProvider(testEncryptionKey))
			if err != nil {
				t.Fatalf("DecryptRestore: %v", err)
			}
			if restored.AuditCheckpointHash != manifest.AuditCheckpointHash {
				t.Error("restored checkpoint hash differs from the outer manifest")
			}
			verifyRestoredDataset(t, ctx, target, keySource)
		})
	}
}

// TestDecryptRestoreRejectsWrongKey proves a wrong key fails closed with an
// authentication error and restores nothing.
func TestDecryptRestoreRejectsWrongKey(t *testing.T) {
	ctx := context.Background()
	source := openBackupTestDB(t, contract.BackendSQLite)
	seedReferenceDataset(t, ctx, source)

	destDir := filepath.Join(t.TempDir(), "backup-1")
	if _, err := EncryptCreate(ctx, source, source.Backend, destDir, "backup-key-1",
		testKeyProvider(testEncryptionKey), time.Now().UTC()); err != nil {
		t.Fatalf("EncryptCreate: %v", err)
	}

	target := openBackupTestDB(t, contract.BackendSQLite)
	wrongKey := []byte("fedcba9876543210fedcba9876543210")
	if _, err := DecryptRestore(ctx, target, target.Backend, destDir, "backup-key-1",
		testKeyProvider(wrongKey)); err == nil {
		t.Fatal("DecryptRestore with a wrong key: expected error, got nil")
	}
	// Nothing was restored.
	var count int
	if err := target.DB.QueryRowContext(ctx, target.Backend.Rebind("SELECT COUNT(*) FROM users")).Scan(&count); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 0 {
		t.Errorf("users = %d after failed decrypt, want 0", count)
	}
}

// TestDecryptRestoreDetectsTampering proves payload tampering is detected by
// the payload hash before any decryption.
func TestDecryptRestoreDetectsTampering(t *testing.T) {
	ctx := context.Background()
	source := openBackupTestDB(t, contract.BackendSQLite)
	seedReferenceDataset(t, ctx, source)

	destDir := filepath.Join(t.TempDir(), "backup-1")
	if _, err := EncryptCreate(ctx, source, source.Backend, destDir, "backup-key-1",
		testKeyProvider(testEncryptionKey), time.Now().UTC()); err != nil {
		t.Fatalf("EncryptCreate: %v", err)
	}

	payloadPath := filepath.Join(destDir, encryptedPayloadName)
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	payload[len(payload)/2] ^= 0xff // flip one bit mid-payload
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatalf("write tampered payload: %v", err)
	}

	target := openBackupTestDB(t, contract.BackendSQLite)
	if _, err := DecryptRestore(ctx, target, target.Backend, destDir, "backup-key-1",
		testKeyProvider(testEncryptionKey)); err == nil {
		t.Fatal("DecryptRestore with a tampered payload: expected error, got nil")
	}
}

// TestPruneEncrypted proves retention keeps the newest N artifact sets.
func TestPruneEncrypted(t *testing.T) {
	ctx := context.Background()
	source := openBackupTestDB(t, contract.BackendSQLite)
	seedReferenceDataset(t, ctx, source)

	root := t.TempDir()
	base := time.Date(2026, time.January, 3, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		dir := filepath.Join(root, "backup-"+string(rune('a'+i)))
		if _, err := EncryptCreate(ctx, source, source.Backend, dir, "backup-key-1",
			testKeyProvider(testEncryptionKey), base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatalf("EncryptCreate %d: %v", i, err)
		}
	}

	removed, err := PruneEncrypted(root, 2)
	if err != nil {
		t.Fatalf("PruneEncrypted: %v", err)
	}
	if removed != 3 {
		t.Errorf("removed = %d, want 3", removed)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("remaining artifact sets = %d, want 2", len(entries))
	}
	// The newest two survive.
	names := []string{entries[0].Name(), entries[1].Name()}
	if names[0] != "backup-d" || names[1] != "backup-e" {
		t.Errorf("remaining = %v, want [backup-d backup-e] (newest kept)", names)
	}

	if _, err := PruneEncrypted(root, 0); err == nil {
		t.Error("keep=0: expected error, got nil")
	}
}

// TestScheduleDue proves the schedule boundary semantics with an injectable
// clock: first run always due, then due exactly at the interval.
func TestScheduleDue(t *testing.T) {
	schedule := Schedule{Interval: time.Hour}
	now := time.Date(2026, time.January, 3, 12, 0, 0, 0, time.UTC)
	if !schedule.Due(time.Time{}, now) {
		t.Error("first run (zero lastRun) must be due")
	}
	lastRun := now.Add(-time.Hour)
	if !schedule.Due(lastRun, now) {
		t.Error("exactly at the interval must be due")
	}
	if schedule.Due(lastRun, now.Add(-time.Nanosecond)) {
		t.Error("one instant before the interval must not be due")
	}
	if (Schedule{}).Due(time.Time{}, now) {
		t.Error("zero interval must never be due")
	}
}
