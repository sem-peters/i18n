package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/backup"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// fixedNow is the injectable clock for deterministic backup directory names.
func fixedNow() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }

// openUpgradeTestDB opens an isolated database through the real adapter. When
// migrate is true the production migrations are applied first.
func openUpgradeTestDB(t *testing.T, backend contract.Backend, migrate bool) *contract.Handle {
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
	if migrate {
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("migrate %s: %v", backend, err)
		}
	}
	return handle
}

// forEachBackend runs fn on SQLite always and on PostgreSQL when the DSN is
// configured.
func forEachBackend(t *testing.T, fn func(t *testing.T, backend contract.Backend)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { fn(t, contract.BackendSQLite) })
	t.Run("postgres", func(t *testing.T) { fn(t, contract.BackendPostgreSQL) })
}

// probeMigration builds one extra backend-neutral migration creating a probe
// table, used to simulate a pending schema change beyond the production set.
func probeMigration(backend contract.Backend, version int64) contract.Migration {
	return contract.Migration{
		Version: version,
		Name:    fmt.Sprintf("upgrade_probe_%d", version),
		Statements: []string{
			fmt.Sprintf("CREATE TABLE upgrade_probe_%d (id BIGINT PRIMARY KEY)", version),
		},
	}
}

// nextVersion returns a version above every production migration.
func nextVersion(backend contract.Backend) int64 {
	list := migrations.MustMigrations(backend)
	return list[len(list)-1].Version + 1000
}

// extendedMigrator builds an injected migrator over the production list plus
// extra migrations, with optional hooks (failure injection).
func extendedMigrator(backend contract.Backend, hooks contract.MigrationHooks, extra ...contract.Migration) *contract.Migrator {
	list := append(migrations.MustMigrations(backend), extra...)
	return &contract.Migrator{
		Backend:    backend,
		Migrations: list,
		Table:      migrations.HistoryTable,
		Hooks:      hooks,
	}
}

// readManifest loads a backup manifest from disk for evidence assertions.
func readManifest(t *testing.T, dir string) backup.Manifest {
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

func tableExists(t *testing.T, ctx context.Context, handle *contract.Handle, table string) bool {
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

func requireStage(t *testing.T, err error, want Stage) *Error {
	t.Helper()
	var upgradeErr *Error
	if !errors.As(err, &upgradeErr) {
		t.Fatalf("error is not an *upgrade.Error: %v", err)
	}
	if upgradeErr.Stage != want {
		t.Fatalf("error stage = %q, want %q (err: %v)", upgradeErr.Stage, want, err)
	}
	return upgradeErr
}

func TestRunFreshDatabase(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, false)
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Now: fixedNow})
		if err != nil {
			t.Fatalf("Run fresh database: %v", err)
		}
		if report.Noop {
			t.Fatal("fresh database upgrade reported no-op")
		}
		if report.BackupSkipped == "" {
			t.Fatal("fresh database upgrade did not record the backup-skip reason")
		}
		if report.BackupDir != "" {
			t.Fatalf("fresh database upgrade created a backup at %q", report.BackupDir)
		}
		if !report.StatusAfter.Current() {
			t.Fatalf("status after fresh upgrade not current: %+v", report.StatusAfter)
		}
		if len(report.Health) == 0 {
			t.Fatal("no health results recorded")
		}
		for _, result := range report.Health {
			if !result.Passed {
				t.Fatalf("health check %q failed: %s", result.Name, result.Detail)
			}
		}
		if !tableExists(t, ctx, handle, "applications") {
			t.Fatal("applications table missing after fresh upgrade")
		}

		again, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Now: fixedNow})
		if err != nil {
			t.Fatalf("re-run upgrade: %v", err)
		}
		if !again.Noop {
			t.Fatal("re-run on a current database was not a no-op")
		}
	})
}

func TestRunNoopOnCurrent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Now: fixedNow})
		if err != nil {
			t.Fatalf("Run on current database: %v", err)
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
	})
}

func TestRunPreUpgradeBackupExistingData(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		if _, err := handle.DB.ExecContext(ctx, "INSERT INTO audit_keys (key_id, state, created_at) VALUES ('pre-upgrade-key', 'active', '2026-01-02T03:04:05Z')"); err != nil {
			t.Fatalf("seed audit_keys: %v", err)
		}
		version := nextVersion(backend)
		migrator := extendedMigrator(backend, contract.MigrationHooks{}, probeMigration(backend, version))
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Migrator: migrator, Now: fixedNow})
		if err != nil {
			t.Fatalf("Run with pending migration: %v", err)
		}
		if report.Noop {
			t.Fatal("upgrade with a pending migration reported no-op")
		}
		if report.StatusBefore.PendingCount != 1 {
			t.Fatalf("pending before = %d, want 1", report.StatusBefore.PendingCount)
		}
		if report.BackupDir == "" || report.BackupManifest == nil {
			t.Fatal("existing-schema upgrade did not take a pre-upgrade backup")
		}
		manifest := readManifest(t, report.BackupDir)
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
		if !tableExists(t, ctx, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
			t.Fatal("probe table missing after upgrade")
		}
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_keys WHERE key_id = 'pre-upgrade-key'").Scan(&count); err != nil || count != 1 {
			t.Fatalf("seeded row not preserved across upgrade: count=%d err=%v", count, err)
		}
	})
}

func TestRunDowngradeRefused(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		if _, err := handle.DB.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (999999, 'future-schema', '2026-01-02T03:04:05Z')"); err != nil {
			t.Fatalf("seed future history row: %v", err)
		}
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Now: fixedNow})
		if !errors.Is(err, ErrDowngradeRestricted) {
			t.Fatalf("downgrade error = %v, want ErrDowngradeRestricted", err)
		}
		requireStage(t, err, StageStatus)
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
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
			t.Fatalf("count history: %v", err)
		}
		status, serr := migrations.CheckStatus(ctx, handle.DB, backend)
		if serr != nil {
			t.Fatalf("status after refusal: %v", serr)
		}
		if len(status.UnknownVersions) != 1 || status.UnknownVersions[0] != 999999 {
			t.Fatalf("history changed during refused downgrade: %+v", status)
		}
	})
}

func TestRunFailedPreflight(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		handle := openUpgradeTestDB(t, backend, true)
		backupRoot := t.TempDir()
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()

		report, err := Run(cancelled, handle.DB, backend, Config{BackupRoot: backupRoot, Now: fixedNow})
		requireStage(t, err, StagePreflight)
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
		status, serr := migrations.CheckStatus(context.Background(), handle.DB, backend)
		if serr != nil || !status.Current() {
			t.Fatalf("database changed during failed preflight: status=%+v err=%v", status, serr)
		}
	})
}

func TestRunBackupRequired(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		version := nextVersion(backend)
		migrator := extendedMigrator(backend, contract.MigrationHooks{}, probeMigration(backend, version))

		_, err := Run(ctx, handle.DB, backend, Config{Migrator: migrator, Now: fixedNow})
		requireStage(t, err, StageBackup)
		if tableExists(t, ctx, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
			t.Fatal("probe table created despite the missing pre-upgrade backup")
		}
	})
}

func TestRunFailedMigration(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		version := nextVersion(backend)
		hooks := contract.MigrationHooks{
			BeforeMigration: func(_ context.Context, _ contract.DBTX, m contract.Migration) error {
				if m.Version == version {
					return errors.New("injected migration failure")
				}
				return nil
			},
		}
		migrator := extendedMigrator(backend, hooks, probeMigration(backend, version))
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{BackupRoot: backupRoot, Migrator: migrator, Now: fixedNow})
		requireStage(t, err, StageMigrate)
		if report.BackupDir == "" {
			t.Fatal("failed migration lost the pre-upgrade backup evidence")
		}
		readManifest(t, report.BackupDir)
		if tableExists(t, ctx, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
			t.Fatal("failed migration left its probe table behind (atomicity broken)")
		}
		status, serr := migrations.CheckStatus(ctx, handle.DB, backend)
		if serr != nil || !status.Current() {
			t.Fatalf("production schema not intact after failed migration: status=%+v err=%v", status, serr)
		}
	})
}

func TestRunFailedHealthCheck(t *testing.T) {
	forEachBackend(t, func(t *testing.T, backend contract.Backend) {
		ctx := context.Background()
		handle := openUpgradeTestDB(t, backend, true)
		version := nextVersion(backend)
		migrator := extendedMigrator(backend, contract.MigrationHooks{}, probeMigration(backend, version))
		backupRoot := t.TempDir()

		report, err := Run(ctx, handle.DB, backend, Config{
			BackupRoot: backupRoot,
			Migrator:   migrator,
			Now:        fixedNow,
			HealthChecks: []HealthCheck{{
				Name: "injected-health-failure",
				Check: func(context.Context, contract.DBTX) error {
					return errors.New("injected health failure")
				},
			}},
		})
		requireStage(t, err, StageHealth)
		if report.BackupDir == "" {
			t.Fatal("failed health check lost the pre-upgrade backup evidence (rollback input)")
		}
		readManifest(t, report.BackupDir)
		if !tableExists(t, ctx, handle, fmt.Sprintf("upgrade_probe_%d", version)) {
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
	})
}
