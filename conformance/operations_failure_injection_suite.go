package conformance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/backup"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/upgrade"
)

// OperationsFailureInjectionSuite is the executable mapping for `make
// conformance SUITE=operations_failure_injection` (P8-011, REQ OPS-001,
// OPS-002). Every case injects a real failure into the production
// backup/upgrade paths and then asserts the documented recovery policy:
// interrupted or failed backups leave no usable artifact and abort before
// any DDL, failed migrations resume from recorded history after the cause is
// fixed, and failed post-health checks roll back by restoring the pre-upgrade
// backup into a fresh node (the restore-drill path).
func OperationsFailureInjectionSuite() Suite {
	return Suite{
		Name: "operations_failure_injection",
		Cases: []Case{
			{Name: "interrupted_backup_leaves_no_usable_artifact", Requirements: []string{"OPS-001"}, Run: opsInjectionInterruptedBackup},
			{Name: "failed_backup_aborts_before_ddl", Requirements: []string{"OPS-001", "OPS-002"}, Run: opsInjectionFailedBackupAborts},
			{Name: "failed_preflight_then_successful_retry", Requirements: []string{"OPS-002"}, Run: opsInjectionPreflightRetry},
			{Name: "failed_migration_resumes_after_fix", Requirements: []string{"OPS-002"}, Run: opsInjectionMigrationResume},
			{Name: "failed_health_check_rolls_back_via_backup_restore", Requirements: []string{"OPS-001", "OPS-002"}, Run: opsInjectionHealthRollback},
		},
	}
}

// opsInjectionInterruptedBackup proves an interrupted backup leaves no
// usable artifact: the manifest is written LAST, so a partial directory has
// no manifest and backup.Restore refuses it, while the source database is
// untouched.
func opsInjectionInterruptedBackup(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	if _, err := handle.DB.ExecContext(bg, "INSERT INTO audit_keys (key_id, state, created_at) VALUES ('interrupt-key', 'active', '2026-01-02T03:04:05Z')"); err != nil {
		t.Fatalf("seed audit_keys: %v", err)
	}
	destDir := filepath.Join(t.TempDir(), "interrupted")
	cancelled, cancel := context.WithCancel(bg)
	cancel()
	if _, err := backup.Create(cancelled, handle.DB, ctx.Backend, destDir, time.Now().UTC()); err == nil {
		t.Fatal("interrupted backup unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(destDir, "manifest.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted backup left a manifest behind (stat err: %v)", err)
	}
	// Even a partial tables/ payload without a manifest must be refused.
	if err := os.MkdirAll(filepath.Join(destDir, "tables"), 0o700); err != nil {
		t.Fatalf("create partial tables dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "tables", "garbage.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write partial payload: %v", err)
	}
	target := upgradesOpenDB(t, ctx, true)
	if _, err := backup.Restore(bg, target.DB, ctx.Backend, destDir); err == nil {
		t.Fatal("restore accepted an interrupted backup without a manifest")
	}
	var count int
	if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM audit_keys WHERE key_id = 'interrupt-key'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("source database changed during interrupted backup: count=%d err=%v", count, err)
	}
	status, err := migrations.CheckStatus(bg, handle.DB, ctx.Backend)
	if err != nil || !status.Current() {
		t.Fatalf("source schema changed during interrupted backup: status=%+v err=%v", status, err)
	}
}

// opsInjectionFailedBackupAborts proves a failed pre-upgrade backup aborts
// the upgrade BEFORE any DDL: the pending migration is not applied and the
// schema is unchanged.
func opsInjectionFailedBackupAborts(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	version := upgradesNextVersion(ctx.Backend)
	migrator := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{}, upgradesProbeMigration(ctx.Backend, version))
	// A regular file as BackupRoot makes every backup directory creation
	// fail, injecting a real backup-phase failure.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("create blocker file: %v", err)
	}

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{
		BackupRoot: blocker,
		Migrator:   migrator,
	})
	upgradesRequireStage(t, err, upgrade.StageBackup)
	if report.BackupDir != "" {
		t.Fatalf("failed backup recorded a backup directory %q", report.BackupDir)
	}
	if upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("pending migration applied despite the failed pre-upgrade backup")
	}
	status, serr := migrations.CheckStatus(bg, handle.DB, ctx.Backend)
	if serr != nil || !status.Current() {
		t.Fatalf("schema changed during failed backup: status=%+v err=%v", status, serr)
	}
}

// opsInjectionPreflightRetry proves a preflight failure writes nothing and a
// later retry on the same target succeeds (the documented fix-and-re-run
// policy).
func opsInjectionPreflightRetry(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	version := upgradesNextVersion(ctx.Backend)
	migrator := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{}, upgradesProbeMigration(ctx.Backend, version))
	backupRoot := t.TempDir()
	cancelled, cancel := context.WithCancel(bg)
	cancel()

	if _, err := upgrade.Run(cancelled, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot, Migrator: migrator}); err == nil {
		t.Fatal("cancelled-context upgrade unexpectedly succeeded")
	} else {
		upgradesRequireStage(t, err, upgrade.StagePreflight)
	}
	if upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("failed preflight applied DDL")
	}

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot, Migrator: migrator})
	if err != nil {
		t.Fatalf("retry after preflight failure: %v", err)
	}
	if report.Noop {
		t.Fatal("retry on a database with a pending migration reported no-op")
	}
	if !upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("retry did not apply the pending migration")
	}
}

// opsInjectionMigrationResume proves a failed migration leaves the database
// at the last committed migration with the pre-upgrade backup as evidence,
// and that re-running after the cause is fixed resumes from recorded history
// and completes the upgrade.
func opsInjectionMigrationResume(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	if _, err := handle.DB.ExecContext(bg, "INSERT INTO audit_keys (key_id, state, created_at) VALUES ('resume-key', 'active', '2026-01-02T03:04:05Z')"); err != nil {
		t.Fatalf("seed audit_keys: %v", err)
	}
	version := upgradesNextVersion(ctx.Backend)
	failing := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{
		BeforeMigration: func(_ context.Context, _ storage.DBTX, m storage.Migration) error {
			if m.Version == version {
				return errors.New("injected migration failure")
			}
			return nil
		},
	}, upgradesProbeMigration(ctx.Backend, version))
	backupRoot := t.TempDir()

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot, Migrator: failing})
	upgradesRequireStage(t, err, upgrade.StageMigrate)
	if report.BackupDir == "" {
		t.Fatal("failed migration lost the pre-upgrade backup evidence")
	}
	upgradesReadManifest(t, report.BackupDir)
	if upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("failed migration left partial DDL behind")
	}

	fixed := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{}, upgradesProbeMigration(ctx.Backend, version))
	resumed, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot, Migrator: fixed})
	if err != nil {
		t.Fatalf("resume after fixing the migration cause: %v", err)
	}
	if resumed.Noop {
		t.Fatal("resume reported no-op although the migration was still pending")
	}
	if !upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("resume did not apply the previously failed migration")
	}
	status, serr := migrations.CheckStatusFor(bg, handle.DB, ctx.Backend, fixed.Migrations)
	if serr != nil || !status.Current() {
		t.Fatalf("schema not current after resume: status=%+v err=%v", status, serr)
	}
	var count int
	if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM audit_keys WHERE key_id = 'resume-key'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("seeded row lost across failed migration and resume: count=%d err=%v", count, err)
	}
}

// opsInjectionHealthRollback proves the documented rollback policy for a
// post-health failure: the migration committed, the run failed at the health
// phase with the pre-upgrade backup recorded, and restoring that backup into
// a fresh node (the restore-drill path) recovers the pre-upgrade data with
// none of the new schema.
func opsInjectionHealthRollback(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	if _, err := handle.DB.ExecContext(bg, "INSERT INTO audit_keys (key_id, state, created_at) VALUES ('rollback-key', 'active', '2026-01-02T03:04:05Z')"); err != nil {
		t.Fatalf("seed audit_keys: %v", err)
	}
	version := upgradesNextVersion(ctx.Backend)
	migrator := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{}, upgradesProbeMigration(ctx.Backend, version))

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{
		BackupRoot: t.TempDir(),
		Migrator:   migrator,
		HealthChecks: []upgrade.HealthCheck{{
			Name: "injected-health-failure",
			Check: func(context.Context, storage.DBTX) error {
				return errors.New("injected health failure")
			},
		}},
	})
	upgradesRequireStage(t, err, upgrade.StageHealth)
	if report.BackupDir == "" {
		t.Fatal("failed health check lost the pre-upgrade backup (rollback input)")
	}
	if !upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("migration should have committed before the health failure")
	}

	// Documented rollback: restore the pre-upgrade backup into a fresh node.
	target := upgradesOpenDB(t, ctx, true)
	restored, rerr := backup.Restore(bg, target.DB, ctx.Backend, report.BackupDir)
	if rerr != nil {
		t.Fatalf("rollback restore of the pre-upgrade backup: %v", rerr)
	}
	var recovered bool
	for _, table := range restored.Tables {
		if table.Name == "audit_keys" {
			recovered = table.RowCount == 1
		}
	}
	if !recovered {
		t.Fatal("rollback restore did not recover the seeded audit_keys row")
	}
	var count int
	if err := target.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM audit_keys WHERE key_id = 'rollback-key'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("rolled-back node missing the seeded row: count=%d err=%v", count, err)
	}
	if upgradesTableExists(t, bg, target, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("rolled-back node carries the new schema (backup predates it)")
	}
	status, serr := migrations.CheckStatus(bg, target.DB, ctx.Backend)
	if serr != nil || !status.Current() {
		t.Fatalf("rolled-back node schema not current: status=%+v err=%v", status, serr)
	}
}
