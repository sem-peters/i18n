package backup

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// testKeyMaterial is a fixed 32-byte HMAC key for the audit appender.
var testKeyMaterial = []byte("0123456789abcdef0123456789abcdef")

// openBackupTestDB opens an isolated database through the real adapter and
// applies the production migrations.
func openBackupTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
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

// seedReferenceDataset populates a reference dataset exercising the
// foreign-key chains across identity, structure, translation, and audit
// tables, and returns the audit key source for post-restore verification.
func seedReferenceDataset(t *testing.T, ctx context.Context, handle *contract.Handle) audit.KeyMaterialSource {
	t.Helper()
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339Nano)
	// Boolean columns are INTEGER with CHECK constraints on SQLite and
	// BOOLEAN on PostgreSQL; the seed literals follow the leg backend.
	trueLiteral, falseLiteral := "1", "0"
	if handle.Backend == contract.BackendPostgreSQL {
		trueLiteral, falseLiteral = "TRUE", "FALSE"
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(query), args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}

	exec(`INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at)
		VALUES ('user-1', 'admin@example.test', 'Admin', `+trueLiteral+`, `+falseLiteral+`, ?, ?)`, now, now)
	exec(`INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at)
		VALUES ('user-2', 'user@example.test', 'User', `+falseLiteral+`, `+falseLiteral+`, ?, ?)`, now, now)
	exec(`INSERT INTO applications (id, slug, display_name, created_at, updated_at)
		VALUES ('app-1', 'acme', 'Acme', ?, ?)`, now, now)
	exec(`INSERT INTO environments (application_id, slug, display_name, position, content_revision, created_at, updated_at)
		VALUES ('app-1', 'prod', 'Production', 1, 7, ?, ?)`, now, now)
	exec(`INSERT INTO application_namespaces (application_id, slug, display_name, created_at, updated_at)
		VALUES ('app-1', 'ui', 'UI', ?, ?)`, now, now)
	exec(`INSERT INTO application_languages (application_id, locale, position, is_default_source, created_at)
		VALUES ('app-1', 'en', 1, `+trueLiteral+`, ?)`, now)
	exec(`INSERT INTO application_languages (application_id, locale, position, is_default_source, created_at)
		VALUES ('app-1', 'de', 2, `+falseLiteral+`, ?)`, now)
	exec(`INSERT INTO translation_keys (application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at)
		VALUES ('app-1', 'prod', 'ui', 'hello', ?, ?)`, now, now)
	exec(`INSERT INTO translation_values (application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at)
		VALUES ('app-1', 'prod', 'ui', 'hello', 'en', 'Hello', 3, ?, ?)`, now, now)
	exec(`INSERT INTO translation_values (application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at)
		VALUES ('app-1', 'prod', 'ui', 'hello', 'de', 'Hallo', 1, ?, ?)`, now, now)
	exec(`INSERT INTO sessions (id_hash, user_id, family_id, state, created_at, last_seen_at, idle_expires_at, absolute_expires_at)
		VALUES ('hash-1', 'user-2', 'family-1', 'active', ?, ?, ?, ?)`, now, now, now, now)
	exec(`INSERT INTO instance_secrets (name, material, created_at, updated_at)
		VALUES ('audit-hmac/test', 'c2VjcmV0LW1hdGVyaWFs', ?, ?)`, now, now)
	exec(`INSERT INTO bootstrap_state (id, completed_at) VALUES (1, ?)`, now)

	// Durable audit chain with a checkpoint: the manifest must carry the
	// checkpoint hash and the restored chain must still verify.
	keySource := audit.KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
		return testKeyMaterial, nil
	})
	appender, err := audit.NewAppender(handle, handle.Backend, keySource,
		audit.WithClock(func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }))
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	if _, err := appender.EnsureActiveKey(ctx); err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	for _, action := range []string{"identity.login.succeeded", "translation.value.written"} {
		if _, err := appender.Append(ctx, audit.Event{
			ActorType: audit.ActorTypeUser,
			ActorID:   "user-1",
			ScopeType: audit.ScopeTypeInstance,
			Action:    action,
		}); err != nil {
			t.Fatalf("Append %s: %v", action, err)
		}
	}
	if _, err := appender.WriteCheckpoint(ctx); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	return keySource
}

// verifyRestoredDataset asserts the restored database matches the source
// content and that the audit chain still verifies after restore.
func verifyRestoredDataset(t *testing.T, ctx context.Context, handle *contract.Handle, keySource audit.KeyMaterialSource) {
	t.Helper()
	query := func(query string, args ...any) string {
		t.Helper()
		var value string
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(query), args...).Scan(&value); err != nil {
			t.Fatalf("verify %q: %v", query, err)
		}
		return value
	}
	if got := query("SELECT email FROM users WHERE id = 'user-2'"); got != "user@example.test" {
		t.Errorf("restored user email = %q", got)
	}
	if got := query("SELECT value FROM translation_values WHERE application_id = 'app-1' AND locale = 'de'"); got != "Hallo" {
		t.Errorf("restored translation value = %q", got)
	}
	if got := query("SELECT content_revision FROM environments WHERE application_id = 'app-1' AND slug = 'prod'"); got != "7" {
		t.Errorf("restored content revision = %q", got)
	}
	if got := query("SELECT material FROM instance_secrets WHERE name = 'audit-hmac/test'"); got != "c2VjcmV0LW1hdGVyaWFs" {
		t.Errorf("restored secret material = %q", got)
	}

	// The restored audit chain verifies end to end, checkpoint included.
	result, err := audit.Verify(ctx, handle, handle.Backend, keySource)
	if err != nil {
		t.Fatalf("Verify restored audit chain: %v", err)
	}
	if result.EventsVerified != 2 || result.CheckpointsVerified != 1 {
		t.Errorf("restored Verify = %+v, want 2 events and 1 checkpoint", result)
	}
}

func TestRestoreOrderCoversCatalog(t *testing.T) {
	expected := map[string]bool{}
	for _, table := range migrations.ExpectedTables() {
		expected[table] = true
	}
	delete(expected, migrations.HistoryTable) // schema state, not data
	if len(restoreOrder) != len(expected) {
		t.Fatalf("restoreOrder has %d tables, catalog has %d data tables", len(restoreOrder), len(expected))
	}
	seen := map[string]bool{}
	for _, table := range restoreOrder {
		if !expected[table] {
			t.Errorf("restoreOrder table %q is not in the production catalog", table)
		}
		if seen[table] {
			t.Errorf("restoreOrder lists %q twice", table)
		}
		seen[table] = true
	}
	for table := range expected {
		if !seen[table] {
			t.Errorf("production table %q is missing from restoreOrder", table)
		}
	}
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			ctx := context.Background()
			source := openBackupTestDB(t, backend)
			keySource := seedReferenceDataset(t, ctx, source)

			destDir := t.TempDir()
			manifest, err := Create(ctx, source, source.Backend, destDir, time.Date(2026, time.January, 3, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if manifest.SchemaVersion != ManifestSchemaVersion {
				t.Errorf("manifest schemaVersion = %q", manifest.SchemaVersion)
			}
			if manifest.AuditCheckpointHash == "" {
				t.Error("manifest lacks the audit checkpoint hash (ADR-0014)")
			}
			if len(manifest.MigrationVersions) == 0 {
				t.Error("manifest lacks migration versions")
			}

			// Restore into a FRESH migrated database.
			target := openBackupTestDB(t, backend)
			restored, err := Restore(ctx, target, target.Backend, destDir)
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if restored.AuditCheckpointHash != manifest.AuditCheckpointHash {
				t.Errorf("restored manifest checkpoint hash differs")
			}
			verifyRestoredDataset(t, ctx, target, keySource)
		})
	}
}

// TestRestoreDrill is the P8-001/P8-003 restore-drill entry point invoked by
// scripts/restore-drill/<backend>.sh: it backs up a reference dataset and
// restores it to a fresh node, reporting the wall time as RTO evidence. The
// backend comes from I18N_RESTORE_DRILL_BACKEND (default sqlite).
func TestRestoreDrill(t *testing.T) {
	backend := contract.Backend(strings.TrimSpace(os.Getenv("I18N_RESTORE_DRILL_BACKEND")))
	if backend == "" {
		backend = contract.BackendSQLite
	}
	if backend != contract.BackendSQLite && backend != contract.BackendPostgreSQL {
		t.Fatalf("unsupported I18N_RESTORE_DRILL_BACKEND %q", backend)
	}
	ctx := context.Background()

	source := openBackupTestDB(t, backend)
	keySource := seedReferenceDataset(t, ctx, source)

	destDir := t.TempDir()
	backupStart := time.Now()
	manifest, err := Create(ctx, source, source.Backend, destDir, time.Now().UTC())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	backupElapsed := time.Since(backupStart)

	// Fresh node: a new isolated database, migrated, then restored.
	target := openBackupTestDB(t, backend)
	restoreStart := time.Now()
	if _, err := Restore(ctx, target, target.Backend, destDir); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoreElapsed := time.Since(restoreStart)

	verifyRestoredDataset(t, ctx, target, keySource)
	t.Logf("restore drill %s: backup %s, restore %s, %d tables, checkpoint %s",
		backend, backupElapsed.Round(time.Millisecond), restoreElapsed.Round(time.Millisecond),
		len(manifest.Tables), manifest.AuditCheckpointHash)
}
