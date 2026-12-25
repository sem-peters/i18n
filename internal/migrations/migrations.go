// Package migrations owns the production database schema for the i18n
// server: versioned, embedded DDL for both supported backends (SQLite and
// PostgreSQL), registration with the storage migrator, preflight hooks, and
// migration status reporting for readiness (implementation plan P1-002;
// requirements ARC-002, ARC-003, OPS-002, OPS-003).
//
// # Scope
//
// This package owns production schema/DDL/migration registration only. It
// deliberately does NOT implement the AuditAppender (P1-005), identity or
// login logic (P1-003/P1-004), translation semantics (P2-006), deletion
// fixtures or algorithms (P1-010), or any public route. The translation DDL
// (migration 0010) defines storage constraints only; key grammar, exact
// values, missing/empty behavior, and revision semantics belong to the P2-006
// domain primitives in internal/domain.
//
// # Schema shape
//
// The production schema contains identity tables (users, sessions, and the
// instance-administrator marker column), audit foundation tables (schema
// only), application/membership/grant tables (structure only),
// application-owned language and namespace tables, environment
// identity/linear-order metadata, approved revision metadata, environment-
// local translation key/value storage (migration 0010, P2-006), and the
// migration history table maintained by the storage migrator.
//
// Structure-projection physical rows are limited to the structure categories.
// There are deliberately NO environment_languages or environment_namespaces
// tables, NO physical missing-value shell rows, and NO key rows for empty
// shells: language/namespace availability in an environment is a virtual
// projection synthesized at read time, and a missing translation value is the
// absence of a row (DOM-009), never a stored shell.
//
// # Backend parity
//
// Both backends carry the same logical schema in separate embedded file sets
// so each can use native types (for example BOOLEAN on PostgreSQL versus
// checked INTEGER on SQLite). Timestamps are TEXT in RFC3339Nano UTC on both
// backends, matching the migration history table, so timestamp semantics
// cannot drift (ARC-003). Every statement runs inside the migrator's
// per-migration transaction on both backends (OPS-002).
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// HistoryTable is the migration history table created and maintained by the
// storage migrator (contract.Migrator). It records one row per applied
// production migration and is part of the production schema.
const HistoryTable = "schema_migrations"

//go:embed sqlite postgres
var embedded embed.FS

var (
	cacheMu sync.Mutex
	cache   = map[contract.Backend][]contract.Migration{}
)

// Migrations returns the production migrations for backend, parsed from the
// embedded SQL files and ordered by version. Each call returns an independent
// copy: callers may modify the returned slice and its statements without
// corrupting the package cache or other callers.
func Migrations(backend contract.Backend) ([]contract.Migration, error) {
	directory, err := backendDirectory(backend)
	if err != nil {
		return nil, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if cached, ok := cache[backend]; ok {
		return cloneMigrations(cached), nil
	}
	parsed, err := loadBackend(directory)
	if err != nil {
		return nil, err
	}
	cache[backend] = parsed
	return cloneMigrations(parsed), nil
}

// cloneMigrations deep-copies a migration slice, including the statement
// lists, so cached embedded content cannot be mutated through a returned
// slice.
func cloneMigrations(input []contract.Migration) []contract.Migration {
	output := make([]contract.Migration, len(input))
	for index, migration := range input {
		output[index] = migration
		output[index].Statements = append([]string(nil), migration.Statements...)
		if migration.BackendStatements != nil {
			statements := make(map[contract.Backend][]string, len(migration.BackendStatements))
			for backend, list := range migration.BackendStatements {
				statements[backend] = append([]string(nil), list...)
			}
			output[index].BackendStatements = statements
		}
	}
	return output
}

// MustMigrations is like Migrations but panics on error. The embedded content
// is compile-time known and validated by this package's tests, so a failure
// indicates a programming error rather than a runtime condition.
func MustMigrations(backend contract.Backend) []contract.Migration {
	migrations, err := Migrations(backend)
	if err != nil {
		panic(err)
	}
	return migrations
}

func backendDirectory(backend contract.Backend) (string, error) {
	switch backend {
	case contract.BackendSQLite:
		return "sqlite", nil
	case contract.BackendPostgreSQL:
		return "postgres", nil
	default:
		return "", fmt.Errorf("migrations: unsupported backend %q", backend)
	}
}

func loadBackend(directory string) ([]contract.Migration, error) {
	entries, err := embedded.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("migrations: read embedded %s directory: %w", directory, err)
	}
	var migrations []contract.Migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		content, err := embedded.ReadFile(directory + "/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("migrations: read embedded file %s: %w", entry.Name(), err)
		}
		migration, err := parseMigrationFile(entry.Name(), string(content))
		if err != nil {
			return nil, fmt.Errorf("migrations: %s: %w", directory, err)
		}
		migrations = append(migrations, migration)
	}
	if len(migrations) == 0 {
		return nil, fmt.Errorf("migrations: no embedded migration files for %s", directory)
	}
	ordered, err := sortMigrations(migrations)
	if err != nil {
		return nil, fmt.Errorf("migrations: %s: %w", directory, err)
	}
	return ordered, nil
}

// LatestVersion returns the highest production migration version embedded in
// this binary. Both backends carry the same versions; tests verify that
// invariant.
func LatestVersion() int64 {
	migrations := MustMigrations(contract.BackendSQLite)
	return migrations[len(migrations)-1].Version
}

// Migrator returns a contract.Migrator configured with the production
// migrations for backend, the production history table, and the preflight
// hook that runs on both backends before any DDL is applied (OPS-002).
func Migrator(backend contract.Backend) (contract.Migrator, error) {
	migrations, err := Migrations(backend)
	if err != nil {
		return contract.Migrator{}, err
	}
	return contract.Migrator{
		Backend:    backend,
		Migrations: migrations,
		Table:      HistoryTable,
		Hooks: contract.MigrationHooks{
			BeforeMigrate: func(ctx context.Context, db contract.DBTX) error {
				return Preflight(ctx, db, backend)
			},
		},
	}, nil
}

// Migrate applies all pending production migrations to db. Each migration and
// its history row commit atomically on both backends; running Migrate again
// after success is a no-op. Failures carry the migration name, the failing
// statement, and resolution guidance from the migrator; this function adds no
// further prefix so callers can wrap once with their own context.
func Migrate(ctx context.Context, db *sql.DB, backend contract.Backend) error {
	migrator, err := Migrator(backend)
	if err != nil {
		return err
	}
	if err := migrator.Migrate(ctx, db); err != nil {
		return fmt.Errorf("%w (hint: if the target already contains schema objects, reconcile its %q history or restore a consistent backup; see docs/operations.md)", err, HistoryTable)
	}
	return nil
}

// Preflight runs the production pre-migration checks for backend against db:
// connectivity plus a backend-native identity query proving that the connected
// server matches the expected backend family. It runs on both backends
// (OPS-002 upgrade preflight) and must succeed before any DDL is applied; the
// production migrator invokes it through its BeforeMigrate hook.
func Preflight(ctx context.Context, db contract.DBTX, backend contract.Backend) error {
	if db == nil {
		return fmt.Errorf("migrations: preflight requires a database")
	}
	switch backend {
	case contract.BackendSQLite:
		var version string
		if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
			return fmt.Errorf("migrations: sqlite preflight query: %w", err)
		}
		if strings.TrimSpace(version) == "" {
			return fmt.Errorf("migrations: sqlite preflight returned an empty server version")
		}
	case contract.BackendPostgreSQL:
		var database, version string
		if err := db.QueryRowContext(ctx, "SELECT current_database(), version()").Scan(&database, &version); err != nil {
			return fmt.Errorf("migrations: postgres preflight query: %w", err)
		}
		if strings.TrimSpace(database) == "" || strings.TrimSpace(version) == "" {
			return fmt.Errorf("migrations: postgres preflight returned incomplete server identity")
		}
	default:
		return fmt.Errorf("migrations: unsupported backend %q", backend)
	}
	return nil
}

// Status describes the migration state of one database relative to the
// production migrations embedded in this binary.
type Status struct {
	Backend         contract.Backend
	LatestVersion   int64 // highest version embedded in this binary
	AppliedVersion  int64 // highest version recorded in the history table; 0 when none
	AppliedCount    int
	PendingCount    int
	PendingVersions []int64
	// UnknownVersions lists applied versions this binary does not know. Their
	// presence means the database schema is newer than the binary (a
	// downgrade), which readiness must reject (OPS-002 restricted downgrade
	// paths).
	UnknownVersions []int64
}

// Current reports whether the database has exactly the production migrations
// embedded in this binary applied: nothing pending and nothing unknown.
func (s Status) Current() bool {
	return s.PendingCount == 0 && len(s.UnknownVersions) == 0
}

// CheckStatus reads the migration history table and compares it with the
// production migrations embedded in this binary. A database whose history
// table does not exist yet is reported with every migration pending, not as
// an error, so readiness can distinguish "never migrated" from "broken".
func CheckStatus(ctx context.Context, db *sql.DB, backend contract.Backend) (Status, error) {
	migrations, err := Migrations(backend)
	if err != nil {
		return Status{}, err
	}
	return CheckStatusFor(ctx, db, backend, migrations)
}

// CheckStatusFor is CheckStatus against an explicit migration list instead of
// the production migrations embedded in this binary. Controlled upgrades
// (internal/upgrade) use it to evaluate the effective migration set,
// including injected or extended lists, with identical semantics.
func CheckStatusFor(ctx context.Context, db *sql.DB, backend contract.Backend, migrationList []contract.Migration) (Status, error) {
	if len(migrationList) == 0 {
		return Status{}, fmt.Errorf("migrations: status requires a non-empty migration list")
	}
	status := Status{Backend: backend, LatestVersion: migrationList[len(migrationList)-1].Version}
	exists, err := historyTableExists(ctx, db, backend)
	if err != nil {
		return Status{}, err
	}
	applied := map[int64]bool{}
	if exists {
		migrator := contract.Migrator{Backend: backend, Table: HistoryTable}
		records, err := migrator.History(ctx, db)
		if err != nil {
			return Status{}, fmt.Errorf("migrations: read history: %w", err)
		}
		for _, record := range records {
			applied[record.Version] = true
			status.AppliedCount++
			if record.Version > status.AppliedVersion {
				status.AppliedVersion = record.Version
			}
		}
	}
	known := make(map[int64]bool, len(migrationList))
	for _, migration := range migrationList {
		known[migration.Version] = true
		if !applied[migration.Version] {
			status.PendingVersions = append(status.PendingVersions, migration.Version)
		}
	}
	status.PendingCount = len(status.PendingVersions)
	for version := range applied {
		if !known[version] {
			status.UnknownVersions = append(status.UnknownVersions, version)
		}
	}
	sort.Slice(status.UnknownVersions, func(i, j int) bool { return status.UnknownVersions[i] < status.UnknownVersions[j] })
	return status, nil
}

// historyTableExists reports whether the migration history table exists in
// the current schema, using backend-native catalog queries so the check is
// identical on both backends.
func historyTableExists(ctx context.Context, db contract.DBTX, backend contract.Backend) (bool, error) {
	var query string
	switch backend {
	case contract.BackendSQLite:
		query = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = " + quoteString(HistoryTable)
	case contract.BackendPostgreSQL:
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = " + quoteString(HistoryTable)
	default:
		return false, fmt.Errorf("migrations: unsupported backend %q", backend)
	}
	var count int
	if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return false, fmt.Errorf("migrations: check history table existence: %w", err)
	}
	return count > 0, nil
}

// quoteString quotes a string literal for backend-native catalog queries.
// Catalog names come from this package's own constants; single quotes are
// still escaped so the helper is safe for any caller-supplied name.
func quoteString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// ExpectedTables returns the complete production table catalog created by
// this migration chain plus the migration history table, sorted by name. Tests
// and conformance cases compare the live catalog against this list.
func ExpectedTables() []string {
	return []string{
		"application_api_key_grants",
		"application_api_key_role_assignments",
		"application_api_keys",
		"application_grants",
		"application_languages",
		"application_memberships",
		"application_namespaces",
		"application_revisions",
		"application_role_assignments",
		"application_role_grants",
		"application_roles",
		"applications",
		"audit_checkpoints",
		"audit_events",
		"audit_keys",
		"bootstrap_credentials",
		"bootstrap_state",
		"environments",
		"idempotency_records",
		"instance_secrets",
		"local_credentials",
		"logout_replay_records",
		"oidc_flow_states",
		"oidc_identities",
		"outbox_events",
		"outbox_streams",
		"receipt_records",
		HistoryTable,
		"session_csrf_tokens",
		"sessions",
		"translation_keys",
		"translation_namespace_revisions",
		"translation_values",
		"users",
	}
}

// StructureTables returns the tables that may hold structure-projection
// physical rows (P1-002): applications/memberships/grants, application-owned
// languages/namespaces, environment identity/linear-order metadata, and
// approved revision metadata. Identity, audit, and migration history tables
// are deliberately not part of this list.
func StructureTables() []string {
	return []string{
		"application_grants",
		"application_languages",
		"application_memberships",
		"application_namespaces",
		"application_revisions",
		"application_role_assignments",
		"application_role_grants",
		"application_roles",
		"applications",
		"environments",
	}
}

// ProhibitedShellTables lists tables that must never exist in the production
// schema: per-environment language and namespace shell rows are a virtual
// projection synthesized at read time (P1-002, P1-009), never stored.
func ProhibitedShellTables() []string {
	return []string{
		"environment_languages",
		"environment_namespaces",
	}
}

// TranslationTables returns the environment-local translation storage tables
// added by migration 0010 (P2-006): key presence, exact values with their
// per-value versions, and the per-(environment, namespace) content revisions.
// These are content tables, not structure-projection shell rows: a missing
// value is the absence of a row (DOM-009), and revision rows are created
// lazily on the first actual content change, never as pre-created shells.
func TranslationTables() []string {
	return []string{
		"translation_keys",
		"translation_namespace_revisions",
		"translation_values",
	}
}

// TableNames returns the names of all user tables in the current schema,
// sorted by name, using backend-native catalog queries so catalog checks run
// unchanged on both backends (ARC-003).
func TableNames(ctx context.Context, db contract.DBTX, backend contract.Backend) ([]string, error) {
	var query string
	switch backend {
	case contract.BackendSQLite:
		query = "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name"
	case contract.BackendPostgreSQL:
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY table_name"
	default:
		return nil, fmt.Errorf("migrations: unsupported backend %q", backend)
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("migrations: list tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("migrations: scan table name: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrations: list tables: %w", err)
	}
	return names, nil
}

// ColumnNames returns the column names of one table in the current schema in
// ordinal order, using backend-native catalog queries. The table name is
// validated as a single SQL identifier before it is used.
func ColumnNames(ctx context.Context, db contract.DBTX, backend contract.Backend, table string) ([]string, error) {
	if _, err := contract.QuoteIdentifier(table); err != nil {
		return nil, fmt.Errorf("migrations: invalid table name: %w", err)
	}
	var query string
	switch backend {
	case contract.BackendSQLite:
		query = "SELECT name FROM pragma_table_info(" + quoteString(table) + ") ORDER BY cid"
	case contract.BackendPostgreSQL:
		query = "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = " + quoteString(table) + " ORDER BY ordinal_position"
	default:
		return nil, fmt.Errorf("migrations: unsupported backend %q", backend)
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("migrations: list columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("migrations: scan column name: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrations: list columns of %s: %w", table, err)
	}
	return names, nil
}
