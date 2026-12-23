package contract

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// DBTX is the common database/sql surface implemented by *sql.DB and *sql.Tx.
// Domain repositories can accept it to remain usable inside atomic operations.
type DBTX interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Migration is a versioned unit of schema change. Statements are executed in
// order. BackendStatements optionally overrides Statements for one backend,
// allowing the same suite to use native DDL without changing its test cases.
// Up may be used for a Go migration and is mutually exclusive with all SQL
// statement forms. The runner supplies transactions and history.
type Migration struct {
	Version           int64
	Name              string
	Statements        []string
	BackendStatements map[Backend][]string
	Up                func(context.Context, DBTX) error
}

// MigrationHooks provides failure-injection and verification points without
// coupling the migrator to a test package. BeforeMigration and AfterMigration
// run inside that migration's transaction; AfterMigration runs before commit.
type MigrationHooks struct {
	BeforeMigrate   func(context.Context, DBTX) error
	AfterMigrate    func(context.Context, DBTX) error
	BeforeMigration func(context.Context, DBTX, Migration) error
	AfterMigration  func(context.Context, DBTX, Migration) error
}

// Migrator applies migrations in version order and records applied versions.
// Table must be one unqualified identifier; it defaults to schema_migrations.
type Migrator struct {
	Backend    Backend
	Migrations []Migration
	Hooks      MigrationHooks
	Table      string
	Now        func() time.Time
}

// MigrationRecord is one row in the migration history table.
type MigrationRecord struct {
	Version   int64
	Name      string
	AppliedAt time.Time
}

// Migrate runs migrations with the default history table and no hooks.
func Migrate(ctx context.Context, db *sql.DB, backend Backend, migrations []Migration) error {
	m := Migrator{Backend: backend, Migrations: migrations}
	return m.Migrate(ctx, db)
}

// Migrate applies all pending migrations. Each migration and its history row
// commit atomically on both supported databases.
func (m Migrator) Migrate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("migrate: nil database")
	}
	backend, err := ParseBackend(m.Backend.String())
	if err != nil {
		return err
	}
	table := m.Table
	if table == "" {
		table = "schema_migrations"
	}
	quotedTable, err := QuoteIdentifier(table)
	if err != nil {
		return fmt.Errorf("migration history table: %w", err)
	}
	migrations, err := validatedMigrations(m.Migrations, backend)
	if err != nil {
		return err
	}
	now := m.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}

	if m.Hooks.BeforeMigrate != nil {
		if err := m.Hooks.BeforeMigrate(ctx, db); err != nil {
			return fmt.Errorf("before migrate: %w", err)
		}
	}
	create := `CREATE TABLE IF NOT EXISTS ` + quotedTable + ` (
		version BIGINT PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`
	if _, err := db.ExecContext(ctx, create); err != nil {
		return fmt.Errorf("create migration history: %w", err)
	}
	applied, err := migrationHistory(ctx, db, quotedTable)
	if err != nil {
		return err
	}

	for _, migration := range migrations {
		if _, ok := applied[migration.Version]; ok {
			continue
		}
		if err := applyMigration(ctx, db, backend, quotedTable, migration, m.Hooks, now); err != nil {
			return err
		}
	}
	if m.Hooks.AfterMigrate != nil {
		if err := m.Hooks.AfterMigrate(ctx, db); err != nil {
			return fmt.Errorf("after migrate: %w", err)
		}
	}
	return nil
}

func validatedMigrations(input []Migration, backend Backend) ([]Migration, error) {
	migrations := append([]Migration(nil), input...)
	sort.SliceStable(migrations, func(i, j int) bool { return migrations[i].Version < migrations[j].Version })
	for i, migration := range migrations {
		if migration.Version <= 0 {
			return nil, fmt.Errorf("migration version must be positive: %d", migration.Version)
		}
		if strings.TrimSpace(migration.Name) == "" {
			return nil, fmt.Errorf("migration %d has an empty name", migration.Version)
		}
		hasStatements := len(migration.Statements) != 0 || len(migration.BackendStatements) != 0
		if migration.Up != nil && hasStatements {
			return nil, fmt.Errorf("migration %d cannot define both Up and SQL statements", migration.Version)
		}
		if migration.Up == nil && !hasStatements {
			return nil, fmt.Errorf("migration %d has no statements or Up function", migration.Version)
		}
		if err := validateStatements(migration.Version, migration.Statements); err != nil {
			return nil, err
		}
		for statementBackend, statements := range migration.BackendStatements {
			parsed, err := ParseBackend(statementBackend.String())
			if err != nil || parsed != statementBackend {
				return nil, fmt.Errorf("migration %d has invalid backend %q", migration.Version, statementBackend)
			}
			if len(statements) == 0 {
				return nil, fmt.Errorf("migration %d has an empty statement list for %s", migration.Version, statementBackend)
			}
			if err := validateStatements(migration.Version, statements); err != nil {
				return nil, err
			}
		}
		if migration.Up == nil {
			if _, err := migration.statementsFor(backend); err != nil {
				return nil, err
			}
		}
		if i > 0 && migrations[i-1].Version == migration.Version {
			return nil, fmt.Errorf("duplicate migration version %d", migration.Version)
		}
	}
	return migrations, nil
}

func validateStatements(version int64, statements []string) error {
	for _, statement := range statements {
		if strings.TrimSpace(statement) == "" {
			return fmt.Errorf("migration %d contains an empty statement", version)
		}
	}
	return nil
}

func (m Migration) statementsFor(backend Backend) ([]string, error) {
	if statements, ok := m.BackendStatements[backend]; ok {
		return statements, nil
	}
	if len(m.Statements) == 0 {
		return nil, fmt.Errorf("migration %d has no SQL statements for %s", m.Version, backend)
	}
	return m.Statements, nil
}

func applyMigration(
	ctx context.Context,
	db *sql.DB,
	backend Backend,
	quotedTable string,
	migration Migration,
	hooks MigrationHooks,
	now func() time.Time,
) (returnErr error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d (%s): %w", migration.Version, migration.Name, err)
	}
	committed := false
	commitOutcomeUnknown := false
	defer func() {
		if !committed && !commitOutcomeUnknown {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				returnErr = errors.Join(returnErr, fmt.Errorf("rollback migration %d: %w", migration.Version, rollbackErr))
			}
		}
	}()
	if hooks.BeforeMigration != nil {
		if err := hooks.BeforeMigration(ctx, tx, migration); err != nil {
			return fmt.Errorf("before migration %d (%s): %w", migration.Version, migration.Name, err)
		}
	}
	if migration.Up != nil {
		err = migration.Up(ctx, tx)
	} else {
		statements, statementErr := migration.statementsFor(backend)
		if statementErr != nil {
			return statementErr
		}
		for _, statement := range statements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				// Name the migration and quote the failing statement (bounded)
				// so operators can act on the error without digging through
				// migration files (OPS-002 upgrade diagnostics).
				return fmt.Errorf("migration %d (%s) statement %q: %w",
					migration.Version, migration.Name, describeStatement(statement), err)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("migration %d (%s): %w", migration.Version, migration.Name, err)
	}
	insert := "INSERT INTO " + quotedTable + " (version, name, applied_at) VALUES (" +
		backend.Placeholder(1) + ", " + backend.Placeholder(2) + ", " + backend.Placeholder(3) + ")"
	if _, err := tx.ExecContext(ctx, insert, migration.Version, migration.Name, now().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("record migration %d (%s): %w", migration.Version, migration.Name, err)
	}
	if hooks.AfterMigration != nil {
		if err := hooks.AfterMigration(ctx, tx, migration); err != nil {
			return fmt.Errorf("after migration %d (%s): %w", migration.Version, migration.Name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		commitOutcomeUnknown = true
		return &CommitOutcomeUnknown{Err: fmt.Errorf("commit migration %d (%s): %w", migration.Version, migration.Name, err)}
	}
	committed = true
	return nil
}

// describeStatement renders one SQL statement as a single-line,
// length-bounded quoted fragment for migration error messages. Whitespace is
// collapsed so multi-line DDL stays readable in structured logs, and the
// result is truncated so a large statement cannot flood log lines.
func describeStatement(statement string) string {
	const maxRunes = 160
	joined := strings.Join(strings.Fields(statement), " ")
	runes := []rune(joined)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return joined
}

func migrationHistory(ctx context.Context, db *sql.DB, quotedTable string) (map[int64]MigrationRecord, error) {
	rows, err := db.QueryContext(ctx, "SELECT version, name, applied_at FROM "+quotedTable+" ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("read migration history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	records := make(map[int64]MigrationRecord)
	for rows.Next() {
		var record MigrationRecord
		var appliedAt string
		if err := rows.Scan(&record.Version, &record.Name, &appliedAt); err != nil {
			return nil, fmt.Errorf("scan migration history: %w", err)
		}
		record.AppliedAt, err = time.Parse(time.RFC3339Nano, appliedAt)
		if err != nil {
			return nil, fmt.Errorf("parse migration %d timestamp: %w", record.Version, err)
		}
		records[record.Version] = record
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read migration history: %w", err)
	}
	return records, nil
}

// History returns the currently applied migration records in version order.
func (m Migrator) History(ctx context.Context, db *sql.DB) ([]MigrationRecord, error) {
	table := m.Table
	if table == "" {
		table = "schema_migrations"
	}
	quotedTable, err := QuoteIdentifier(table)
	if err != nil {
		return nil, err
	}
	byVersion, err := migrationHistory(ctx, db, quotedTable)
	if err != nil {
		return nil, err
	}
	records := make([]MigrationRecord, 0, len(byVersion))
	for _, record := range byVersion {
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Version < records[j].Version })
	return records, nil
}
