package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// openSQLite opens a private file-backed SQLite database through the real
// adapter, so tests exercise the same connection invariants (WAL, foreign
// keys, busy timeout) as production.
func openSQLite(t *testing.T) *contract.Handle {
	t.Helper()
	handle, err := sqlite.OpenIsolated(context.Background(), contract.Config{
		Backend:   contract.BackendSQLite,
		Directory: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("open isolated SQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close SQLite handle: %v", err)
		}
	})
	return handle
}

// postgresDSN resolves the harness PostgreSQL DSN (canonical name first, then
// the deprecated alias) and skips the test when no server is configured.
func postgresDSN(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"I18N_CONFORMANCE_POSTGRES_DSN", "I18N_POSTGRES_DSN"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
	return ""
}

// openPostgres opens a private schema through the real adapter.
func openPostgres(t *testing.T) *contract.Handle {
	t.Helper()
	handle, err := postgres.OpenIsolated(context.Background(), contract.Config{
		Backend: contract.BackendPostgreSQL,
		DSN:     postgresDSN(t),
	})
	if err != nil {
		t.Fatalf("open isolated PostgreSQL schema: %v", err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close PostgreSQL handle: %v", err)
		}
	})
	return handle
}

// forEachBackend runs the test body against SQLite always and against
// PostgreSQL when a DSN is configured, so dual-backend behavior is verified
// identically whenever a server is available.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		body(t, openSQLite(t))
	})
	t.Run("postgres", func(t *testing.T) {
		body(t, openPostgres(t))
	})
}

func TestEmbeddedMigrationsParseForBothBackends(t *testing.T) {
	t.Parallel()
	perBackend := map[contract.Backend][]contract.Migration{}
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		list, err := migrations.Migrations(backend)
		if err != nil {
			t.Fatalf("Migrations(%s): %v", backend, err)
		}
		if len(list) == 0 {
			t.Fatalf("Migrations(%s) is empty", backend)
		}
		perBackend[backend] = list
		for _, migration := range list {
			if migration.Version <= 0 || migration.Name == "" || len(migration.Statements) == 0 {
				t.Errorf("Migrations(%s) contains an invalid migration: %+v", backend, migration)
			}
			if migration.Up != nil || len(migration.BackendStatements) != 0 {
				t.Errorf("Migrations(%s) migration %d must use plain per-backend statements", backend, migration.Version)
			}
		}
	}
	sqliteList := perBackend[contract.BackendSQLite]
	postgresList := perBackend[contract.BackendPostgreSQL]
	if len(sqliteList) != len(postgresList) {
		t.Fatalf("backend migration counts differ: sqlite %d, postgres %d", len(sqliteList), len(postgresList))
	}
	for index := range sqliteList {
		if sqliteList[index].Version != postgresList[index].Version || sqliteList[index].Name != postgresList[index].Name {
			t.Errorf("migration %d differs between backends: sqlite %+v, postgres %+v",
				index, sqliteList[index], postgresList[index])
		}
	}
	if got := migrations.LatestVersion(); got != sqliteList[len(sqliteList)-1].Version {
		t.Errorf("LatestVersion = %d, want %d", got, sqliteList[len(sqliteList)-1].Version)
	}
	if _, err := migrations.Migrations(contract.Backend("oracle")); err == nil {
		t.Error("Migrations accepted an unsupported backend")
	}
}

// TestMigrateUpDownIdempotentHistory covers the P1-002 verification list on
// both backends: migration up, migration down (transactional rollback of a
// failing migration), idempotency, and history tracking.
func TestMigrateUpDownIdempotentHistory(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		backend := handle.Backend
		list, err := migrations.Migrations(backend)
		if err != nil {
			t.Fatalf("Migrations: %v", err)
		}

		// Up: the full production chain applies.
		if err := migrations.Migrate(ctx, handle.DB, backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		assertTableCatalog(t, ctx, handle)

		// History tracking: one record per migration, in version order, with
		// the parsed names and parseable timestamps.
		migrator, err := migrations.Migrator(backend)
		if err != nil {
			t.Fatalf("Migrator: %v", err)
		}
		history, err := migrator.History(ctx, handle.DB)
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		if len(history) != len(list) {
			t.Fatalf("history has %d records, want %d", len(history), len(list))
		}
		for index, record := range history {
			if record.Version != list[index].Version || record.Name != list[index].Name {
				t.Errorf("history[%d] = %+v, want version %d name %q",
					index, record, list[index].Version, list[index].Name)
			}
			if record.AppliedAt.IsZero() {
				t.Errorf("history[%d] has a zero applied_at", index)
			}
		}

		// Idempotency: re-running the chain is a no-op.
		if err := migrations.Migrate(ctx, handle.DB, backend); err != nil {
			t.Fatalf("second Migrate: %v", err)
		}
		historyAfter, err := migrator.History(ctx, handle.DB)
		if err != nil {
			t.Fatalf("History after re-run: %v", err)
		}
		if len(historyAfter) != len(history) {
			t.Fatalf("re-running migrations changed history: %d -> %d records", len(history), len(historyAfter))
		}
		assertTableCatalog(t, ctx, handle)

		// Down: a failing migration rolls back its own DDL and history row
		// atomically on both backends (OPS-002 transactional migrations),
		// while previously applied migrations remain intact.
		failing := contract.Migration{
			Version: 9999,
			Name:    "rollback_probe",
			Statements: []string{
				"CREATE TABLE rollback_probe (id TEXT PRIMARY KEY)",
				"THIS IS NOT VALID SQL",
			},
		}
		broken := migrator
		broken.Migrations = append(append([]contract.Migration(nil), list...), failing)
		if err := broken.Migrate(ctx, handle.DB); err == nil {
			t.Fatal("migrate with a failing migration succeeded, want error")
		}
		assertTableAbsent(t, ctx, handle, "rollback_probe")
		historyAfterFailure, err := migrator.History(ctx, handle.DB)
		if err != nil {
			t.Fatalf("History after failure: %v", err)
		}
		if len(historyAfterFailure) != len(list) {
			t.Fatalf("failed migration was recorded in history: %+v", historyAfterFailure)
		}
		assertTableCatalog(t, ctx, handle)

		// Recovery: with the failing migration removed, the chain applies
		// cleanly again from its recorded history.
		if err := migrations.Migrate(ctx, handle.DB, backend); err != nil {
			t.Fatalf("Migrate after rollback: %v", err)
		}
	})
}

// TestProhibitedShellRowCatalog proves the production row catalog: migrations
// create exactly the allowed tables (including the P2-006 translation storage
// tables of migration 0010), no prohibited shell tables, and — except for the
// migration history — no rows at all. environment_languages/
// environment_namespaces shell rows, physical missing-value shell rows, and
// key rows for empty shells cannot exist: a missing value is the absence of a
// row (DOM-009), and the translation tables start empty.
func TestProhibitedShellRowCatalog(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		assertTableCatalog(t, ctx, handle)

		for _, table := range migrations.ExpectedTables() {
			if table == migrations.HistoryTable {
				continue
			}
			var count int
			query := "SELECT COUNT(*) FROM " + table
			if err := handle.DB.QueryRowContext(ctx, query).Scan(&count); err != nil {
				t.Fatalf("count rows in %s: %v", table, err)
			}
			if count != 0 {
				t.Errorf("migration seeded %d rows into %s; production migrations must not create shell or fixture rows", count, table)
			}
		}
	})
}

// TestIdentityAndMarkerColumns verifies the identity foundation: the users
// table with the instance-administrator marker column and the sessions table,
// including marker default and round-trip behavior at the storage level.
func TestIdentityAndMarkerColumns(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		assertColumns(t, ctx, handle, "users",
			"id", "email", "display_name", "is_instance_administrator", "disabled", "created_at", "updated_at")
		assertColumns(t, ctx, handle, "sessions",
			"id_hash", "user_id", "family_id", "state", "created_at", "last_seen_at",
			"idle_expires_at", "absolute_expires_at", "rotated_to_hash", "revocation_reason", "revoked_at")

		// The marker column is identity data with a false default; storage
		// round-trips it on both backends. Authorization enforcement is
		// deliberately out of scope (P2-001). SQLite stores the marker as a
		// checked INTEGER and PostgreSQL as BOOLEAN, so the scan normalizes
		// both driver representations.
		now := time.Now().UTC().Format(time.RFC3339Nano)
		insert := handle.Backend.Rebind(
			"INSERT INTO users (id, email, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
		if _, err := handle.DB.ExecContext(ctx, insert, "01USER0000000000000000000001", "admin@example.com", "Admin", now, now); err != nil {
			t.Fatalf("insert user with default marker: %v", err)
		}
		if marker := scanBool(t, handle, "SELECT is_instance_administrator FROM users WHERE id = '01USER0000000000000000000001'"); marker {
			t.Error("is_instance_administrator default = true, want false")
		}
		update := handle.Backend.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?")
		if _, err := handle.DB.ExecContext(ctx, update, true, "01USER0000000000000000000001"); err != nil {
			t.Fatalf("set instance-administrator marker: %v", err)
		}
		if marker := scanBool(t, handle, "SELECT is_instance_administrator FROM users WHERE id = '01USER0000000000000000000001'"); !marker {
			t.Error("is_instance_administrator did not round-trip true")
		}
	})
}

// scanBool reads one boolean-ish column, normalizing the SQLite INTEGER and
// PostgreSQL BOOLEAN driver representations.
func scanBool(t *testing.T, handle *contract.Handle, query string) bool {
	t.Helper()
	var raw any
	if err := handle.DB.QueryRowContext(context.Background(), query).Scan(&raw); err != nil {
		t.Fatalf("scan %q: %v", query, err)
	}
	switch value := raw.(type) {
	case bool:
		return value
	case int64:
		return value != 0
	default:
		t.Fatalf("scan %q returned %T(%v), want bool or int64", query, raw, raw)
		return false
	}
}

// TestAuditSchemaFoundation verifies the audit foundation tables exist with
// the ADR-0014 chain columns and that the event->key foreign key is enforced
// on both backends. No appender behavior is implemented or claimed (P1-005 /
// P7-003 own that).
func TestAuditSchemaFoundation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		assertColumns(t, ctx, handle, "audit_keys", "key_id", "state", "created_at", "retired_at")
		assertColumns(t, ctx, handle, "audit_events",
			"sequence", "occurred_at", "schema_version", "kind", "actor_type", "actor_id",
			"scope_type", "scope_id", "action", "request_id", "correlation_id", "idempotency_key",
			"content_revision", "structure_revision", "change_counts", "previous_event_hash",
			"key_id", "event_hmac")
		assertColumns(t, ctx, handle, "audit_checkpoints",
			"sequence", "first_retained_sequence", "last_compacted_sequence", "last_compacted_hash",
			"previous_checkpoint_hash", "created_at", "key_id", "checkpoint_hmac")

		// The event->key foreign key is enforced: an event referencing an
		// unknown key must be rejected on both backends.
		insert := handle.Backend.Rebind(`INSERT INTO audit_events
			(sequence, occurred_at, schema_version, kind, actor_type, actor_id, scope_type, action, change_counts, previous_event_hash, key_id, event_hmac)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		_, err := handle.DB.ExecContext(ctx, insert,
			1, time.Now().UTC().Format(time.RFC3339Nano), "1", "audit-event", "user", "u1", "instance",
			"identity.login.succeeded", "{}", "hmac-sha256:0000", "no-such-key", "hmac-sha256:1111")
		if err == nil {
			t.Error("audit event with unknown key_id was accepted; foreign key is not enforced")
		}
	})
}

// TestStructureConstraints verifies the structure-projection tables enforce
// their keys on both backends: instance-unique application slugs,
// application-scoped environment slug uniqueness, linear-order position
// uniqueness, and foreign keys.
func TestStructureConstraints(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		rebind := handle.Backend.Rebind
		mustExec := func(query string, args ...any) {
			t.Helper()
			if _, err := handle.DB.ExecContext(ctx, rebind(query), args...); err != nil {
				t.Fatalf("exec %q: %v", query, err)
			}
		}
		mustFail := func(query string, args ...any) {
			t.Helper()
			if _, err := handle.DB.ExecContext(ctx, rebind(query), args...); err == nil {
				t.Errorf("exec %q succeeded, want constraint violation", query)
			}
		}

		mustExec("INSERT INTO users (id, email, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			"u1", "u1@example.com", "User One", now, now)
		mustExec("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			"app1", "my-app", "My App", now, now)
		// Application slugs are instance-unique (DOM-002).
		mustFail("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			"app2", "my-app", "Duplicate", now, now)
		// Environment slugs are unique within their application and the
		// linear-order position is unique (DOM-006).
		mustExec("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			"app1", "dev", "Development", 0, now, now)
		mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			"app1", "dev", "Duplicate slug", 1, now, now)
		mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			"app1", "prod", "Duplicate position", 0, now, now)
		// The same slug may exist in a different application.
		mustExec("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			"app2", "other-app", "Other App", now, now)
		mustExec("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			"app2", "dev", "Development", 0, now, now)
		// Foreign keys are enforced.
		mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			"no-such-app", "dev", "Orphan", 0, now, now)
		// Approved revision metadata defaults (DOM-011).
		mustExec("INSERT INTO application_revisions (application_id, updated_at) VALUES (?, ?)", "app1", now)
		var structureRevision, realtimeSequence int64
		if err := handle.DB.QueryRowContext(ctx,
			"SELECT structure_revision, realtime_sequence FROM application_revisions WHERE application_id = 'app1'").
			Scan(&structureRevision, &realtimeSequence); err != nil {
			t.Fatalf("read application_revisions defaults: %v", err)
		}
		if structureRevision != 1 || realtimeSequence != 0 {
			t.Errorf("revision defaults = (%d, %d), want (1, 0)", structureRevision, realtimeSequence)
		}
		var contentRevision int64
		if err := handle.DB.QueryRowContext(ctx,
			"SELECT content_revision FROM environments WHERE application_id = 'app1' AND slug = 'dev'").
			Scan(&contentRevision); err != nil {
			t.Fatalf("read environment content_revision default: %v", err)
		}
		if contentRevision != 0 {
			t.Errorf("environment content_revision default = %d, want 0", contentRevision)
		}
	})
}

// TestCheckStatus verifies migration status reporting for readiness:
// everything pending before the first migrate, current afterwards, and a
// database newer than the binary reported as unknown versions.
func TestCheckStatus(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		backend := handle.Backend
		list, err := migrations.Migrations(backend)
		if err != nil {
			t.Fatalf("Migrations: %v", err)
		}

		before, err := migrations.CheckStatus(ctx, handle.DB, backend)
		if err != nil {
			t.Fatalf("CheckStatus before migrate: %v", err)
		}
		if before.Current() || before.PendingCount != len(list) || before.AppliedCount != 0 {
			t.Errorf("status before migrate = %+v, want all %d pending", before, len(list))
		}

		if err := migrations.Migrate(ctx, handle.DB, backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		after, err := migrations.CheckStatus(ctx, handle.DB, backend)
		if err != nil {
			t.Fatalf("CheckStatus after migrate: %v", err)
		}
		if !after.Current() || after.PendingCount != 0 || after.AppliedCount != len(list) {
			t.Errorf("status after migrate = %+v, want current with %d applied", after, len(list))
		}
		if after.LatestVersion != migrations.LatestVersion() || after.AppliedVersion != migrations.LatestVersion() {
			t.Errorf("status versions = latest %d applied %d, want %d",
				after.LatestVersion, after.AppliedVersion, migrations.LatestVersion())
		}

		// A database newer than this binary (a downgrade) is not current.
		insert := backend.Rebind("INSERT INTO " + migrations.HistoryTable + " (version, name, applied_at) VALUES (?, ?, ?)")
		if _, err := handle.DB.ExecContext(ctx, insert, 88888, "future_migration", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert future history row: %v", err)
		}
		newer, err := migrations.CheckStatus(ctx, handle.DB, backend)
		if err != nil {
			t.Fatalf("CheckStatus with future version: %v", err)
		}
		if newer.Current() || len(newer.UnknownVersions) != 1 || newer.UnknownVersions[0] != 88888 {
			t.Errorf("status with future version = %+v, want unknown version 88888", newer)
		}
	})
}

// TestPreflight verifies the preflight hook that runs on both backends
// before any DDL: it succeeds against a live server of the expected family,
// fails against a closed database, and is wired into the production migrator.
func TestPreflight(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		backend := handle.Backend
		if err := migrations.Preflight(ctx, handle.DB, backend); err != nil {
			t.Fatalf("Preflight against live database: %v", err)
		}
		if err := migrations.Preflight(ctx, handle.DB, contract.Backend("oracle")); err == nil {
			t.Error("Preflight accepted an unsupported backend")
		}
		if err := migrations.Preflight(ctx, nil, backend); err == nil {
			t.Error("Preflight accepted a nil database")
		}

		migrator, err := migrations.Migrator(backend)
		if err != nil {
			t.Fatalf("Migrator: %v", err)
		}
		if migrator.Hooks.BeforeMigrate == nil {
			t.Fatal("production migrator has no BeforeMigrate preflight hook")
		}
		if migrator.Table != migrations.HistoryTable {
			t.Errorf("migrator table = %q, want %q", migrator.Table, migrations.HistoryTable)
		}

		// The hook actually runs during Migrate: wrap it with a counter.
		ran := false
		original := migrator.Hooks.BeforeMigrate
		migrator.Hooks.BeforeMigrate = func(ctx context.Context, db contract.DBTX) error {
			ran = true
			return original(ctx, db)
		}
		if err := migrator.Migrate(ctx, handle.DB); err != nil {
			t.Fatalf("Migrate with wrapped hook: %v", err)
		}
		if !ran {
			t.Error("BeforeMigrate preflight hook did not run during Migrate")
		}
	})
}

// TestPreflightFailsOnClosedDatabase proves preflight fails closed when the
// server is unreachable, so migrations cannot run against a dead target.
func TestPreflightFailsOnClosedDatabase(t *testing.T) {
	t.Parallel()
	handle := openSQLite(t)
	if err := handle.Close(); err != nil {
		t.Fatalf("close handle: %v", err)
	}
	if err := migrations.Preflight(context.Background(), handle.DB, contract.BackendSQLite); err == nil {
		t.Error("Preflight against a closed database succeeded, want error")
	}
	if err := migrations.Migrate(context.Background(), handle.DB, contract.BackendSQLite); err == nil {
		t.Error("Migrate against a closed database succeeded, want error")
	}
}

func assertTableCatalog(t *testing.T, ctx context.Context, handle *contract.Handle) {
	t.Helper()
	names, err := migrations.TableNames(ctx, handle.DB, handle.Backend)
	if err != nil {
		t.Fatalf("TableNames: %v", err)
	}
	want := migrations.ExpectedTables()
	if len(names) != len(want) {
		t.Fatalf("live tables = %v, want exactly %v", names, want)
	}
	for index := range want {
		if names[index] != want[index] {
			t.Fatalf("live tables = %v, want exactly %v", names, want)
		}
	}
	for _, prohibited := range migrations.ProhibitedShellTables() {
		for _, name := range names {
			if name == prohibited {
				t.Errorf("prohibited table %q exists in the production schema", prohibited)
			}
		}
	}
	live := make(map[string]bool, len(names))
	for _, name := range names {
		live[name] = true
	}
	for _, structure := range migrations.StructureTables() {
		if !live[structure] {
			t.Errorf("structure table %q is missing from the production schema", structure)
		}
	}
	// The P2-006 translation storage tables exist (migration 0010) and are
	// part of the expected catalog; migrations create schema only, so they
	// start empty (asserted by TestProhibitedShellRowCatalog).
	for _, translation := range migrations.TranslationTables() {
		if !live[translation] {
			t.Errorf("translation table %q is missing from the production schema", translation)
		}
	}
}

func assertTableAbsent(t *testing.T, ctx context.Context, handle *contract.Handle, table string) {
	t.Helper()
	names, err := migrations.TableNames(ctx, handle.DB, handle.Backend)
	if err != nil {
		t.Fatalf("TableNames: %v", err)
	}
	for _, name := range names {
		if name == table {
			t.Fatalf("table %q exists, want it rolled back", table)
		}
	}
}

func assertColumns(t *testing.T, ctx context.Context, handle *contract.Handle, table string, want ...string) {
	t.Helper()
	columns, err := migrations.ColumnNames(ctx, handle.DB, handle.Backend, table)
	if err != nil {
		t.Fatalf("ColumnNames(%s): %v", table, err)
	}
	if len(columns) != len(want) {
		t.Fatalf("columns of %s = %v, want exactly %v", table, columns, want)
	}
	for index := range want {
		if columns[index] != want[index] {
			t.Fatalf("columns of %s = %v, want exactly %v", table, columns, want)
		}
	}
}

// TestMigrateRejectsUnsupportedBackend verifies fail-closed behavior for
// unknown backends.
func TestMigrateRejectsUnsupportedBackend(t *testing.T) {
	t.Parallel()
	handle := openSQLite(t)
	if err := migrations.Migrate(context.Background(), handle.DB, contract.Backend("oracle")); err == nil {
		t.Fatal("Migrate accepted an unsupported backend")
	}
	if _, err := migrations.Migrator(contract.Backend("oracle")); err == nil {
		t.Fatal("Migrator accepted an unsupported backend")
	}
}

// TestMigrateErrorsAreActionable proves migration failures name the migration,
// quote the failing statement, and carry resolution guidance instead of
// stacking redundant prefixes (P1-002 review F5).
func TestMigrateErrorsAreActionable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		// Simulate a lost history table: the schema exists but the migrator
		// believes nothing was applied, so migration 1 collides with the
		// existing users table.
		if _, err := handle.DB.ExecContext(ctx, "DROP TABLE "+migrations.HistoryTable); err != nil {
			t.Fatalf("drop history table: %v", err)
		}
		err := migrations.Migrate(ctx, handle.DB, handle.Backend)
		if err == nil {
			t.Fatal("Migrate against a schema with lost history succeeded, want error")
		}
		message := err.Error()
		for _, want := range []string{
			"migration 1 (identity)", // version AND name
			"CREATE TABLE users",     // the failing statement
			"hint:",                  // resolution guidance
			migrations.HistoryTable,  // the history table to reconcile
		} {
			if !strings.Contains(message, want) {
				t.Errorf("error missing %q:\n%s", want, message)
			}
		}
		if strings.Contains(message, "apply production migrations: migration") {
			t.Errorf("error stacks redundant prefixes:\n%s", message)
		}
	})
}

// TestMigrationsReturnsIndependentCopies proves callers cannot corrupt the
// package cache through a returned slice (P1-002 review, quality minor).
func TestMigrationsReturnsIndependentCopies(t *testing.T) {
	t.Parallel()
	first, err := migrations.Migrations(contract.BackendSQLite)
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	first[0].Name = "mutated"
	first[0].Statements[0] = "MUTATED"
	second, err := migrations.Migrations(contract.BackendSQLite)
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if second[0].Name == "mutated" || second[0].Statements[0] == "MUTATED" {
		t.Fatal("mutating a returned slice corrupted the package cache")
	}
}
