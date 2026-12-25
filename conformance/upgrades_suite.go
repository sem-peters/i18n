package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sempeters/i18n/internal/backup"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/upgrade"
)

// UpgradesSuite is the executable mapping for `make conformance
// SUITE=upgrades` (P8-004, REQ OPS-002, with OPS-001 backup evidence). Every
// case drives the production controlled-upgrade path (internal/upgrade) on
// isolated real targets, including failure injection at each phase: preflight,
// pre-upgrade backup, migration, and post-health.
func UpgradesSuite() Suite {
	return Suite{
		Name: "upgrades",
		Cases: []Case{
			{Name: "fresh_database_upgrade", Requirements: []string{"OPS-002"}, Run: upgradesFreshDatabase},
			{Name: "noop_upgrade_on_current", Requirements: []string{"OPS-002"}, Run: upgradesNoopOnCurrent},
			{Name: "pre_upgrade_backup_existing_data", Requirements: []string{"OPS-002", "OPS-001"}, Run: upgradesPreUpgradeBackup},
			{Name: "downgrade_refused", Requirements: []string{"OPS-002"}, Run: upgradesDowngradeRefused},
			{Name: "failed_preflight_preserves_state", Requirements: []string{"OPS-002"}, Run: upgradesFailedPreflight},
			{Name: "failed_migration_preserves_evidence", Requirements: []string{"OPS-002"}, Run: upgradesFailedMigration},
			{Name: "failed_health_check_preserves_evidence", Requirements: []string{"OPS-002"}, Run: upgradesFailedHealthCheck},
		},
	}
}

// upgradesOpenDB opens an isolated target for one case through the real
// adapter, optionally applying the production migrations first.
func upgradesOpenDB(t *testing.T, ctx *Context, migrate bool) *storage.Handle {
	t.Helper()
	bg := context.Background()
	opener, err := openerForBackend(ctx.Backend)
	if err != nil {
		t.Fatalf("opener for %s: %v", ctx.Backend, err)
	}
	handle, err := storage.OpenIsolated(bg, storage.Config{
		Backend:   ctx.Backend,
		DSN:       ctx.Config.DSN,
		Directory: t.TempDir(),
	}, opener)
	if err != nil {
		t.Fatalf("open isolated %s: %v", ctx.Backend, err)
	}
	t.Cleanup(func() {
		if err := handle.CloseContext(context.Background()); err != nil {
			t.Errorf("close %s upgrade database: %v", ctx.Backend, err)
		}
	})
	if migrate {
		if err := migrations.Migrate(bg, handle.DB, ctx.Backend); err != nil {
			t.Fatalf("migrate %s: %v", ctx.Backend, err)
		}
	}
	return handle
}

func upgradesProbeMigration(backend storage.Backend, version int64) storage.Migration {
	return storage.Migration{
		Version: version,
		Name:    fmt.Sprintf("upgrade_probe_%d", version),
		Statements: []string{
			fmt.Sprintf("CREATE TABLE upgrade_probe_%d (id BIGINT PRIMARY KEY)", version),
		},
	}
}

func upgradesNextVersion(backend storage.Backend) int64 {
	list := migrations.MustMigrations(backend)
	return list[len(list)-1].Version + 1000
}

func upgradesExtendedMigrator(backend storage.Backend, hooks storage.MigrationHooks, extra ...storage.Migration) *storage.Migrator {
	list := append(migrations.MustMigrations(backend), extra...)
	return &storage.Migrator{
		Backend:    backend,
		Migrations: list,
		Table:      migrations.HistoryTable,
		Hooks:      hooks,
	}
}

func upgradesTableExists(t *testing.T, ctx context.Context, handle *storage.Handle, table string) bool {
	t.Helper()
	names, err := migrations.TableNames(ctx, handle.DB, handle.Backend)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	for _, name := range names {
		if name == table {
			return true
		}
	}
	return false
}

func upgradesReadManifest(t *testing.T, dir string) backup.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read backup manifest: %v", err)
	}
	var manifest backup.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode backup manifest: %v", err)
	}
	return manifest
}

func upgradesRequireStage(t *testing.T, err error, want upgrade.Stage) {
	t.Helper()
	var upgradeErr *upgrade.Error
	if !errors.As(err, &upgradeErr) {
		t.Fatalf("error is not an *upgrade.Error: %v", err)
	}
	if upgradeErr.Stage != want {
		t.Fatalf("error stage = %q, want %q (err: %v)", upgradeErr.Stage, want, err)
	}
}

func upgradesFreshDatabase(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, false)
	backupRoot := t.TempDir()

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot})
	if err != nil {
		t.Fatalf("run fresh-database upgrade: %v", err)
	}
	if report.Noop {
		t.Fatal("fresh database upgrade reported no-op")
	}
	if report.BackupSkipped == "" || report.BackupDir != "" {
		t.Fatalf("fresh database backup handling wrong: skipped=%q dir=%q", report.BackupSkipped, report.BackupDir)
	}
	if !report.StatusAfter.Current() {
		t.Fatalf("status after upgrade not current: %+v", report.StatusAfter)
	}
	for _, result := range report.Health {
		if !result.Passed {
			t.Fatalf("health check %q failed: %s", result.Name, result.Detail)
		}
	}
	if !upgradesTableExists(t, bg, handle, "applications") {
		t.Fatal("applications table missing after fresh upgrade")
	}

	again, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot})
	if err != nil {
		t.Fatalf("re-run upgrade: %v", err)
	}
	if !again.Noop {
		t.Fatal("re-run on a current database was not a no-op")
	}
}

func upgradesNoopOnCurrent(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	backupRoot := t.TempDir()

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot})
	if err != nil {
		t.Fatalf("run no-op upgrade: %v", err)
	}
	if !report.Noop {
		t.Fatal("current database upgrade was not a no-op")
	}
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		t.Fatalf("read backup root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("no-op upgrade wrote %d backup entries", len(entries))
	}
}

func upgradesPreUpgradeBackup(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	if _, err := handle.DB.ExecContext(bg, "INSERT INTO audit_keys (key_id, state, created_at) VALUES ('pre-upgrade-key', 'active', '2026-01-02T03:04:05Z')"); err != nil {
		t.Fatalf("seed audit_keys: %v", err)
	}
	version := upgradesNextVersion(ctx.Backend)
	migrator := upgradesExtendedMigrator(ctx.Backend, storage.MigrationHooks{}, upgradesProbeMigration(ctx.Backend, version))

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{
		BackupRoot: t.TempDir(),
		Migrator:   migrator,
	})
	if err != nil {
		t.Fatalf("run upgrade with pending migration: %v", err)
	}
	if report.StatusBefore.PendingCount != 1 {
		t.Fatalf("pending before = %d, want 1", report.StatusBefore.PendingCount)
	}
	if report.BackupDir == "" || report.BackupManifest == nil {
		t.Fatal("existing-schema upgrade did not take a pre-upgrade backup")
	}
	manifest := upgradesReadManifest(t, report.BackupDir)
	for _, v := range manifest.MigrationVersions {
		if v == version {
			t.Fatal("pre-upgrade backup manifest already contains the pending version")
		}
	}
	var seeded bool
	for _, table := range manifest.Tables {
		if table.Name == "audit_keys" {
			seeded = table.RowCount == 1
		}
	}
	if !seeded {
		t.Fatal("pre-upgrade backup did not capture the seeded audit_keys row")
	}
	if !upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("probe table missing after upgrade")
	}
	var count int
	if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM audit_keys WHERE key_id = 'pre-upgrade-key'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("seeded row not preserved across upgrade: count=%d err=%v", count, err)
	}
}

func upgradesDowngradeRefused(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	if _, err := handle.DB.ExecContext(bg, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (999999, 'future-schema', '2026-01-02T03:04:05Z')"); err != nil {
		t.Fatalf("seed future history row: %v", err)
	}
	backupRoot := t.TempDir()

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot})
	if !errors.Is(err, upgrade.ErrDowngradeRestricted) {
		t.Fatalf("downgrade error = %v, want ErrDowngradeRestricted", err)
	}
	upgradesRequireStage(t, err, upgrade.StageStatus)
	if !report.DowngradeRefused {
		t.Fatal("report did not record the refused downgrade")
	}
	entries, rerr := os.ReadDir(backupRoot)
	if rerr != nil {
		t.Fatalf("read backup root: %v", rerr)
	}
	if len(entries) != 0 {
		t.Fatal("refused downgrade wrote backup entries")
	}
	status, serr := migrations.CheckStatus(bg, handle.DB, ctx.Backend)
	if serr != nil {
		t.Fatalf("status after refusal: %v", serr)
	}
	if len(status.UnknownVersions) != 1 || status.UnknownVersions[0] != 999999 {
		t.Fatalf("history changed during refused downgrade: %+v", status)
	}
}

func upgradesFailedPreflight(t *testing.T, ctx *Context) {
	handle := upgradesOpenDB(t, ctx, true)
	backupRoot := t.TempDir()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	report, err := upgrade.Run(cancelled, handle.DB, ctx.Backend, upgrade.Config{BackupRoot: backupRoot})
	upgradesRequireStage(t, err, upgrade.StagePreflight)
	if report.BackupDir != "" {
		t.Fatal("failed preflight created a backup")
	}
	entries, rerr := os.ReadDir(backupRoot)
	if rerr != nil {
		t.Fatalf("read backup root: %v", rerr)
	}
	if len(entries) != 0 {
		t.Fatal("failed preflight wrote backup entries")
	}
	status, serr := migrations.CheckStatus(context.Background(), handle.DB, ctx.Backend)
	if serr != nil || !status.Current() {
		t.Fatalf("database changed during failed preflight: status=%+v err=%v", status, serr)
	}
}

func upgradesFailedMigration(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
	version := upgradesNextVersion(ctx.Backend)
	hooks := storage.MigrationHooks{
		BeforeMigration: func(_ context.Context, _ storage.DBTX, m storage.Migration) error {
			if m.Version == version {
				return errors.New("injected migration failure")
			}
			return nil
		},
	}
	migrator := upgradesExtendedMigrator(ctx.Backend, hooks, upgradesProbeMigration(ctx.Backend, version))

	report, err := upgrade.Run(bg, handle.DB, ctx.Backend, upgrade.Config{
		BackupRoot: t.TempDir(),
		Migrator:   migrator,
	})
	upgradesRequireStage(t, err, upgrade.StageMigrate)
	if report.BackupDir == "" {
		t.Fatal("failed migration lost the pre-upgrade backup evidence")
	}
	upgradesReadManifest(t, report.BackupDir)
	if upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("failed migration left its probe table behind (atomicity broken)")
	}
	status, serr := migrations.CheckStatus(bg, handle.DB, ctx.Backend)
	if serr != nil || !status.Current() {
		t.Fatalf("production schema not intact after failed migration: status=%+v err=%v", status, serr)
	}
}

func upgradesFailedHealthCheck(t *testing.T, ctx *Context) {
	bg := context.Background()
	handle := upgradesOpenDB(t, ctx, true)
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
		t.Fatal("failed health check lost the pre-upgrade backup evidence (rollback input)")
	}
	upgradesReadManifest(t, report.BackupDir)
	if !upgradesTableExists(t, bg, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
		t.Fatal("probe table missing: migration should have committed before the health failure")
	}
	var sawCurrent, sawFailed bool
	for _, result := range report.Health {
		switch result.Name {
		case "migration-status-current":
			sawCurrent = result.Passed
		case "injected-health-failure":
			sawFailed = !result.Passed && result.Detail != ""
		}
	}
	if !sawCurrent || !sawFailed {
		t.Fatalf("health evidence incomplete: %+v", report.Health)
	}
}
