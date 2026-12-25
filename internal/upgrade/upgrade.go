package upgrade

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/backup"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// Stage identifies the controlled-upgrade phase that produced an error. The
// phase is part of the error identity so operators and failure-injection
// suites can assert exactly where an upgrade stopped (OPS-002).
type Stage string

const (
	StagePreflight Stage = "preflight"
	StageStatus    Stage = "status"
	StageBackup    Stage = "backup"
	StageMigrate   Stage = "migrate"
	StageHealth    Stage = "health"
)

// Error is a controlled-upgrade failure annotated with the phase that
// produced it. The report returned alongside it always carries the evidence
// gathered before the failure (pre-upgrade backup location, status before).
type Error struct {
	Stage Stage
	Err   error
}

func (e *Error) Error() string { return fmt.Sprintf("upgrade %s: %v", e.Stage, e.Err) }

func (e *Error) Unwrap() error { return e.Err }

// ErrDowngradeRestricted marks the refused-downgrade failure: the target
// database has applied schema versions this binary does not know. The only
// supported downgrade path is restoring a pre-upgrade backup created by Run
// (docs/operations.md); silently running an older binary against a newer
// schema is never permitted.
var ErrDowngradeRestricted = errors.New("downgrade restricted: database schema is newer than this binary")

// HealthCheck is one post-upgrade verification. Check runs against the
// upgraded database; a non-nil error fails the upgrade at StageHealth.
type HealthCheck struct {
	Name  string
	Check func(ctx context.Context, db contract.DBTX) error
}

// HealthResult records the outcome of one post-upgrade health check.
type HealthResult struct {
	Name   string
	Passed bool
	Detail string
}

// Config customizes one controlled upgrade run.
type Config struct {
	// BackupRoot is the parent directory for the pre-upgrade backup. It is
	// REQUIRED whenever the target already has an applied schema and the
	// upgrade would change it; a fresh (never migrated) database needs no
	// backup and skips this requirement with a recorded reason.
	BackupRoot string
	// Migrator overrides the migration set and hooks. Nil means the
	// production migrations embedded in this binary. Tests and
	// failure-injection suites inject extended lists and failing hooks
	// through this field; production callers leave it nil.
	Migrator *contract.Migrator
	// HealthChecks are additional post-upgrade verifications. Nil means the
	// default set for the production migration path (expected tables
	// present); a custom Migrator with nil HealthChecks runs only the
	// implicit migration-status check.
	HealthChecks []HealthCheck
	// Now overrides the clock (tests). Defaults to time.Now UTC.
	Now func() time.Time
}

// Report is the evidence one controlled upgrade run produced, including on
// failure. BackupDir and BackupManifest locate the pre-upgrade backup that
// the documented rollback policy restores.
type Report struct {
	Backend          contract.Backend
	Noop             bool
	DowngradeRefused bool
	StatusBefore     migrations.Status
	StatusAfter      migrations.Status
	BackupDir        string
	BackupSkipped    string
	BackupManifest   *backup.Manifest
	Health           []HealthResult
}

// DefaultHealthChecks returns the default post-upgrade verifications for the
// production migration path: every expected production table must be present
// after the upgrade.
func DefaultHealthChecks(backend contract.Backend) []HealthCheck {
	return []HealthCheck{{
		Name: "expected-tables-present",
		Check: func(ctx context.Context, db contract.DBTX) error {
			names, err := migrations.TableNames(ctx, db, backend)
			if err != nil {
				return err
			}
			present := make(map[string]bool, len(names))
			for _, name := range names {
				present[name] = true
			}
			var missing []string
			for _, want := range migrations.ExpectedTables() {
				if !present[want] {
					missing = append(missing, want)
				}
			}
			if len(missing) > 0 {
				return fmt.Errorf("missing expected tables: %v", missing)
			}
			return nil
		},
	}}
}

// Run executes one controlled upgrade of db to the effective migration set:
//
//  1. Preflight — connectivity plus backend-native identity (OPS-002); any
//     failure stops before anything is written.
//  2. Status — the applied/pending/unknown comparison against the effective
//     migration list. Unknown applied versions mean the database is NEWER
//     than this binary: the downgrade is refused (ErrDowngradeRestricted)
//     and nothing is written. Nothing pending means a no-op success.
//  3. Pre-upgrade backup — for a database with an existing schema, a logical
//     backup (internal/backup) is taken BEFORE any DDL and its location is
//     recorded in the report; a fresh database skips it with a recorded
//     reason. A missing BackupRoot on an existing schema fails at StageBackup.
//  4. Migrate — the effective migrator applies pending migrations; each
//     migration and its history row commit atomically on both backends
//     (transactional DDL), so a failure leaves the database at the last
//     committed migration.
//  5. Post-health — the status must be current and every configured health
//     check must pass. A failure here happens AFTER the DDL committed, so the
//     report's BackupDir is the documented rollback input.
//
// Rollback policy (docs/operations.md): a StageMigrate failure needs no
// rollback beyond re-running after the cause is fixed (atomic per-migration
// commits); a StageHealth failure is rolled back by restoring the pre-upgrade
// backup with backup.Restore, exactly as the restore drills prove.
func Run(ctx context.Context, db *sql.DB, backend contract.Backend, cfg Config) (Report, error) {
	report := Report{Backend: backend}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}

	production := cfg.Migrator == nil
	var migrator contract.Migrator
	if production {
		m, err := migrations.Migrator(backend)
		if err != nil {
			return report, &Error{Stage: StagePreflight, Err: err}
		}
		migrator = m
	} else {
		migrator = *cfg.Migrator
		if migrator.Backend != backend {
			return report, &Error{Stage: StageStatus, Err: fmt.Errorf("injected migrator backend %q does not match target backend %q", migrator.Backend, backend)}
		}
	}
	list := migrator.Migrations
	if len(list) == 0 {
		return report, &Error{Stage: StageStatus, Err: errors.New("effective migration list is empty")}
	}

	if err := migrations.Preflight(ctx, db, backend); err != nil {
		return report, &Error{Stage: StagePreflight, Err: err}
	}

	statusBefore, err := migrations.CheckStatusFor(ctx, db, backend, list)
	if err != nil {
		return report, &Error{Stage: StageStatus, Err: err}
	}
	report.StatusBefore = statusBefore

	if len(statusBefore.UnknownVersions) > 0 {
		report.DowngradeRefused = true
		return report, &Error{Stage: StageStatus, Err: fmt.Errorf("%w (unknown applied versions: %v); the only supported downgrade path is restoring a pre-upgrade backup (docs/operations.md)", ErrDowngradeRestricted, statusBefore.UnknownVersions)}
	}

	if statusBefore.PendingCount == 0 {
		report.Noop = true
		report.StatusAfter = statusBefore
		return report, nil
	}

	if statusBefore.AppliedCount == 0 {
		report.BackupSkipped = "fresh database: no prior schema or data to preserve"
	} else {
		if strings.TrimSpace(cfg.BackupRoot) == "" {
			return report, &Error{Stage: StageBackup, Err: errors.New("pre-upgrade backup required for a database with an existing schema: set Config.BackupRoot")}
		}
		stamp := now().UTC()
		dir := filepath.Join(cfg.BackupRoot, "pre-upgrade-"+stamp.Format("20060102T150405Z")+fmt.Sprintf("-%09d", stamp.Nanosecond()))
		manifest, err := backup.Create(ctx, db, backend, dir, stamp)
		if err != nil {
			return report, &Error{Stage: StageBackup, Err: err}
		}
		report.BackupDir = dir
		report.BackupManifest = &manifest
	}

	if err := migrator.Migrate(ctx, db); err != nil {
		return report, &Error{Stage: StageMigrate, Err: err}
	}

	statusAfter, err := migrations.CheckStatusFor(ctx, db, backend, list)
	if err != nil {
		return report, &Error{Stage: StageHealth, Err: err}
	}
	report.StatusAfter = statusAfter
	if !statusAfter.Current() {
		report.Health = append(report.Health, HealthResult{
			Name:   "migration-status-current",
			Passed: false,
			Detail: fmt.Sprintf("pending=%v unknown=%v", statusAfter.PendingVersions, statusAfter.UnknownVersions),
		})
		return report, &Error{Stage: StageHealth, Err: fmt.Errorf("post-upgrade status not current: pending %v unknown %v", statusAfter.PendingVersions, statusAfter.UnknownVersions)}
	}
	report.Health = append(report.Health, HealthResult{Name: "migration-status-current", Passed: true})

	checks := cfg.HealthChecks
	if checks == nil && production {
		checks = DefaultHealthChecks(backend)
	}
	for _, check := range checks {
		result := HealthResult{Name: check.Name, Passed: true}
		if err := check.Check(ctx, db); err != nil {
			result.Passed = false
			result.Detail = err.Error()
			report.Health = append(report.Health, result)
			return report, &Error{Stage: StageHealth, Err: fmt.Errorf("health check %q: %w", check.Name, err)}
		}
		report.Health = append(report.Health, result)
	}
	return report, nil
}
