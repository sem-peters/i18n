package conformance

import (
	"context"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/health"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage"
)

// MigrationsSuite is the executable mapping for `make conformance
// SUITE=migrations` (implementation plan P1-002, REQ ARC-002, ARC-003,
// OPS-002, OPS-003). It runs the production migration chain itself against
// fresh isolated targets on both backends: the suite deliberately declares no
// fixture migrations, because the production migrations under test are the
// subject, not the harness.
//
// The cases verify real dual-backend DDL behavior only: migration up, down
// (transactional rollback), idempotency, history tracking, preflight hooks,
// identity/marker and audit schema foundations, structure constraints, the
// allowed-row and prohibited-shell-row catalogs, and readiness reporting.
// They claim no AuditAppender implementation (P1-005), no identity or
// translation semantics (P1-003/P2-006), and no public routes.
func MigrationsSuite() Suite {
	return Suite{
		Name: "migrations",
		Cases: []Case{
			{Name: "production_migrations_apply", Requirements: []string{"ARC-002", "ARC-003", "OPS-002"}, Run: migrationsApply},
			{Name: "migration_idempotency", Requirements: []string{"ARC-003", "OPS-002"}, Run: migrationsIdempotency},
			{Name: "migration_history_tracking", Requirements: []string{"ARC-003", "OPS-002"}, Run: migrationsHistoryTracking},
			{Name: "migration_rollback_on_failure", Requirements: []string{"ARC-003", "OPS-002"}, Run: migrationsRollbackOnFailure},
			{Name: "preflight_hooks_run", Requirements: []string{"ARC-003", "OPS-002"}, Run: migrationsPreflightHooks},
			{Name: "identity_marker_schema", Requirements: []string{"ARC-002", "ARC-003"}, Run: migrationsIdentityMarkerSchema},
			{Name: "audit_schema_foundation", Requirements: []string{"ARC-003", "OPS-002"}, Run: migrationsAuditSchemaFoundation},
			{Name: "structure_constraints_enforced", Requirements: []string{"ARC-003"}, Run: migrationsStructureConstraints},
			{Name: "prohibited_shell_row_catalog", Requirements: []string{"ARC-002", "ARC-003"}, Run: migrationsProhibitedShellRowCatalog},
			{Name: "readiness_reports_database_and_migrations", Requirements: []string{"ARC-003", "OPS-003"}, Run: migrationsReadinessReports},
		},
	}
}

// migrateProduction applies the production chain for the leg backend.
func migrateProduction(t *testing.T, ctx *Context) {
	t.Helper()
	if err := migrations.Migrate(context.Background(), ctx.DB, ctx.Backend); err != nil {
		t.Fatalf("apply production migrations: %v", err)
	}
}

// productionMigrator returns the production migrator for the leg backend.
func productionMigrator(t *testing.T, ctx *Context) storage.Migrator {
	t.Helper()
	migrator, err := migrations.Migrator(ctx.Backend)
	if err != nil {
		t.Fatalf("production migrator: %v", err)
	}
	return migrator
}

func migrationsApply(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)

	// The live catalog is exactly the production catalog: every allowed table
	// exists and nothing else was created.
	names, err := migrations.TableNames(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("list tables: %v", err)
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

	status, err := migrations.CheckStatus(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("CheckStatus: %v", err)
	}
	if !status.Current() {
		t.Fatalf("migration status = %+v, want current", status)
	}
	list, err := migrations.Migrations(ctx.Backend)
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if status.AppliedCount != len(list) || status.LatestVersion != migrations.LatestVersion() {
		t.Fatalf("migration status = %+v, want %d applied at latest %d",
			status, len(list), migrations.LatestVersion())
	}
}

func migrationsIdempotency(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	migrator := productionMigrator(t, ctx)
	before, err := migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("history before re-run: %v", err)
	}
	// Running the production chain again must be a safe no-op on both
	// backends.
	migrateProduction(t, ctx)
	after, err := migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("history after re-run: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("re-running migrations changed history: %d -> %d records", len(before), len(after))
	}
	for index := range before {
		if after[index].Version != before[index].Version || after[index].Name != before[index].Name {
			t.Fatalf("history changed at %d: %+v -> %+v", index, before[index], after[index])
		}
	}
}

func migrationsHistoryTracking(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	migrator := productionMigrator(t, ctx)
	history, err := migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	list, err := migrations.Migrations(ctx.Backend)
	if err != nil {
		t.Fatalf("Migrations: %v", err)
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
		if index > 0 && history[index-1].Version >= record.Version {
			t.Errorf("history is not in ascending version order at %d", index)
		}
	}
	// The history table itself is part of the production schema.
	names, err := migrations.TableNames(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	found := false
	for _, name := range names {
		if name == migrations.HistoryTable {
			found = true
		}
	}
	if !found {
		t.Errorf("migration history table %q is missing", migrations.HistoryTable)
	}
}

// migrationsRollbackOnFailure proves OPS-002 transactional schema migrations:
// a failing migration rolls back its own DDL and history row atomically on
// both backends, previously applied migrations remain intact, and the chain
// recovers once the failing migration is removed.
func migrationsRollbackOnFailure(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	migrator := productionMigrator(t, ctx)
	list, err := migrations.Migrations(ctx.Backend)
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}

	failing := storage.Migration{
		Version: 9999,
		Name:    "rollback_probe",
		Statements: []string{
			"CREATE TABLE rollback_probe (id TEXT PRIMARY KEY)",
			"THIS IS NOT VALID SQL",
		},
	}
	broken := migrator
	broken.Migrations = append(append([]storage.Migration(nil), list...), failing)
	if err := broken.Migrate(context.Background(), ctx.DB); err == nil {
		t.Fatal("migrate with a failing migration succeeded, want error")
	}

	// Down: the failed migration left neither its table nor its history row.
	names, err := migrations.TableNames(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	for _, name := range names {
		if name == "rollback_probe" {
			t.Fatal("failed migration table exists; DDL was not rolled back")
		}
	}
	history, err := migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("history after failure: %v", err)
	}
	if len(history) != len(list) {
		t.Fatalf("failed migration was recorded in history: %+v", history)
	}

	// Recovery: the production chain applies cleanly again from history.
	migrateProduction(t, ctx)
	status, err := migrations.CheckStatus(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("CheckStatus: %v", err)
	}
	if !status.Current() {
		t.Fatalf("migration status after recovery = %+v, want current", status)
	}
}

// migrationsPreflightHooks proves the preflight hook runs on both backends
// before any DDL: the backend-native identity query succeeds against the leg
// server, and the production migrator invokes its BeforeMigrate hook.
func migrationsPreflightHooks(t *testing.T, ctx *Context) {
	if err := migrations.Preflight(context.Background(), ctx.DB, ctx.Backend); err != nil {
		t.Fatalf("preflight against the leg server: %v", err)
	}
	migrator := productionMigrator(t, ctx)
	if migrator.Hooks.BeforeMigrate == nil {
		t.Fatal("production migrator has no BeforeMigrate preflight hook")
	}
	if migrator.Table != migrations.HistoryTable {
		t.Fatalf("migrator history table = %q, want %q", migrator.Table, migrations.HistoryTable)
	}
	ran := false
	original := migrator.Hooks.BeforeMigrate
	migrator.Hooks.BeforeMigrate = func(ctx context.Context, db storage.DBTX) error {
		ran = true
		return original(ctx, db)
	}
	if err := migrator.Migrate(context.Background(), ctx.DB); err != nil {
		t.Fatalf("migrate with wrapped preflight hook: %v", err)
	}
	if !ran {
		t.Fatal("BeforeMigrate preflight hook did not run during Migrate")
	}
}

// migrationsIdentityMarkerSchema verifies the identity foundation on both
// backends: the users table with the instance-administrator marker column and
// the sessions table. The marker is identity data only; persistence belongs
// to P1-005 and enforcement to P2-001, and no identity behavior is claimed
// here.
func migrationsIdentityMarkerSchema(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	assertColumnsExist(t, ctx, "users",
		"id", "email", "display_name", "is_instance_administrator", "disabled", "created_at", "updated_at")
	assertColumnsExist(t, ctx, "sessions",
		"id_hash", "user_id", "family_id", "state", "created_at", "last_seen_at",
		"idle_expires_at", "absolute_expires_at", "rotated_to_hash", "revocation_reason", "revoked_at")

	// Storage-level round trip of the marker column on the leg backend.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	insert := ctx.Rebind("INSERT INTO users (id, email, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
	if _, err := ctx.DB.ExecContext(context.Background(), insert, "01CONF0000000000000000000001", "conf@example.com", "Conf", now, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var raw any
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT is_instance_administrator FROM users WHERE id = '01CONF0000000000000000000001'").Scan(&raw); err != nil {
		t.Fatalf("read marker default: %v", err)
	}
	if markerBool(t, raw) {
		t.Error("is_instance_administrator default = true, want false")
	}
	update := ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?")
	if _, err := ctx.DB.ExecContext(context.Background(), update, true, "01CONF0000000000000000000001"); err != nil {
		t.Fatalf("set marker: %v", err)
	}
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT is_instance_administrator FROM users WHERE id = '01CONF0000000000000000000001'").Scan(&raw); err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if !markerBool(t, raw) {
		t.Error("is_instance_administrator did not round-trip true")
	}
}

// markerBool normalizes the SQLite INTEGER and PostgreSQL BOOLEAN driver
// representations of the marker column.
func markerBool(t *testing.T, raw any) bool {
	t.Helper()
	switch value := raw.(type) {
	case bool:
		return value
	case int64:
		return value != 0
	default:
		t.Fatalf("marker column scanned as %T(%v), want bool or int64", raw, raw)
		return false
	}
}

// migrationsAuditSchemaFoundation verifies the ADR-0014 audit storage
// foundation on both backends: chain, checkpoint, and key tables with their
// required columns, and an enforced event->key foreign key. No appender
// implementation or tamper-evidence completion is claimed (P1-005/P7-003).
func migrationsAuditSchemaFoundation(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	assertColumnsExist(t, ctx, "audit_keys", "key_id", "state", "created_at", "retired_at")
	assertColumnsExist(t, ctx, "audit_events",
		"sequence", "occurred_at", "schema_version", "kind", "actor_type", "actor_id",
		"scope_type", "scope_id", "action", "request_id", "correlation_id", "idempotency_key",
		"content_revision", "structure_revision", "change_counts", "previous_event_hash",
		"key_id", "event_hmac")
	assertColumnsExist(t, ctx, "audit_checkpoints",
		"sequence", "first_retained_sequence", "last_compacted_sequence", "last_compacted_hash",
		"previous_checkpoint_hash", "created_at", "key_id", "checkpoint_hmac")

	// The event->key foreign key is enforced on both backends.
	insert := ctx.Rebind(`INSERT INTO audit_events
		(sequence, occurred_at, schema_version, kind, actor_type, actor_id, scope_type, action, change_counts, previous_event_hash, key_id, event_hmac)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := ctx.DB.ExecContext(context.Background(), insert,
		1, time.Now().UTC().Format(time.RFC3339Nano), "1", "audit-event", "user", "u1", "instance",
		"identity.login.succeeded", "{}", "hmac-sha256:0000", "no-such-key", "hmac-sha256:1111")
	if err == nil {
		t.Error("audit event with unknown key_id was accepted; foreign key is not enforced")
	}
}

// migrationsStructureConstraints verifies real dual-backend DDL behavior for
// the structure-projection tables: instance-unique application slugs,
// application-scoped environment slug and linear-order position uniqueness,
// foreign keys, and approved revision metadata defaults (DOM-011).
func migrationsStructureConstraints(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := ctx.DB.ExecContext(context.Background(), ctx.Rebind(query), args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	mustFail := func(query string, args ...any) {
		t.Helper()
		if _, err := ctx.DB.ExecContext(context.Background(), ctx.Rebind(query), args...); err == nil {
			t.Errorf("exec %q succeeded, want constraint violation", query)
		}
	}

	mustExec("INSERT INTO users (id, email, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		"u1", "u1@example.com", "User One", now, now)
	mustExec("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		"app1", "my-app", "My App", now, now)
	mustFail("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		"app2", "my-app", "Duplicate", now, now)
	mustExec("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		"app1", "dev", "Development", 0, now, now)
	mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		"app1", "dev", "Duplicate slug", 1, now, now)
	mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		"app1", "prod", "Duplicate position", 0, now, now)
	mustExec("INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		"app2", "other-app", "Other App", now, now)
	// The same environment slug may exist in a different application.
	mustExec("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		"app2", "dev", "Development", 0, now, now)
	mustFail("INSERT INTO environments (application_id, slug, display_name, position, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		"no-such-app", "dev", "Orphan", 0, now, now)

	// Approved revision metadata defaults.
	mustExec("INSERT INTO application_revisions (application_id, updated_at) VALUES (?, ?)", "app1", now)
	var structureRevision, realtimeSequence int64
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT structure_revision, realtime_sequence FROM application_revisions WHERE application_id = 'app1'").
		Scan(&structureRevision, &realtimeSequence); err != nil {
		t.Fatalf("read application_revisions defaults: %v", err)
	}
	if structureRevision != 1 || realtimeSequence != 0 {
		t.Errorf("revision defaults = (%d, %d), want (1, 0)", structureRevision, realtimeSequence)
	}
	var contentRevision int64
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT content_revision FROM environments WHERE application_id = 'app1' AND slug = 'dev'").
		Scan(&contentRevision); err != nil {
		t.Fatalf("read environment content_revision default: %v", err)
	}
	if contentRevision != 0 {
		t.Errorf("environment content_revision default = %d, want 0", contentRevision)
	}
}

// migrationsProhibitedShellRowCatalog proves the production row catalog on
// both backends: no environment_languages/environment_namespaces shell
// tables, the P2-006 translation storage tables of migration 0010 exist, and
// no rows are created by migrations outside the migration history. Physical
// missing-value shell rows and key rows for empty shells therefore cannot
// exist: a missing value is the absence of a row (DOM-009).
func migrationsProhibitedShellRowCatalog(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	names, err := migrations.TableNames(context.Background(), ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	prohibited := migrations.ProhibitedShellTables()
	for _, name := range names {
		for _, banned := range prohibited {
			if name == banned {
				t.Errorf("prohibited table %q exists in the production schema", name)
			}
		}
	}
	live := make(map[string]bool, len(names))
	for _, name := range names {
		live[name] = true
	}
	for _, translation := range migrations.TranslationTables() {
		if !live[translation] {
			t.Errorf("translation table %q is missing from the production schema", translation)
		}
	}
	for _, structure := range migrations.StructureTables() {
		if !live[structure] {
			t.Errorf("allowed structure table %q is missing", structure)
		}
	}
	// Migrations create schema only: every production table except the
	// migration history starts empty, so no shell or fixture rows exist.
	for _, table := range migrations.ExpectedTables() {
		if table == migrations.HistoryTable {
			continue
		}
		var count int
		if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count rows in %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("migrations seeded %d rows into %s; production migrations must not create rows", count, table)
		}
	}
}

// migrationsReadinessReports proves the OPS-003 readiness wiring on both
// backends: not ready while migrations are pending, ready once the production
// chain is applied and the database is reachable, and not ready when the
// database becomes unavailable.
func migrationsReadinessReports(t *testing.T, ctx *Context) {
	checker := health.NewDatabaseChecker(ctx.Storage, ctx.Backend)

	before := checker.Check(context.Background())
	if before.Ready() {
		t.Fatalf("readiness before migrate = %+v, want not_ready", before)
	}
	assertReportCheck(t, before, health.CheckDatabase, health.CheckOK, "")
	assertReportCheck(t, before, health.CheckMigrations, health.CheckFail, health.ReasonPendingMigrations)

	migrateProduction(t, ctx)
	after := checker.Check(context.Background())
	if !after.Ready() {
		t.Fatalf("readiness after migrate = %+v, want ready", after)
	}
	assertReportCheck(t, after, health.CheckDatabase, health.CheckOK, "")
	assertReportCheck(t, after, health.CheckMigrations, health.CheckOK, "")

	// An unavailable database fails closed: open a second isolated target,
	// close it, and evaluate readiness against the closed handle.
	opener, err := openerForBackend(ctx.Backend)
	if err != nil {
		t.Fatalf("select opener: %v", err)
	}
	other, err := storage.OpenIsolated(context.Background(), storage.Config{
		Backend:   ctx.Backend,
		DSN:       ctx.Config.DSN,
		Directory: t.TempDir(),
	}, opener)
	if err != nil {
		t.Fatalf("open second isolated target: %v", err)
	}
	if err := other.Close(); err != nil {
		t.Fatalf("close second isolated target: %v", err)
	}
	unavailable := health.NewDatabaseChecker(other, ctx.Backend).Check(context.Background())
	if unavailable.Ready() {
		t.Fatalf("readiness with a closed database = %+v, want not_ready", unavailable)
	}
	assertReportCheck(t, unavailable, health.CheckDatabase, health.CheckFail, health.ReasonUnreachable)
	// Without connectivity the migration status check is short-circuited: it
	// cannot answer, so the report carries only the connectivity failure.
	if len(unavailable.Checks) != 1 {
		t.Errorf("short-circuited report = %+v, want exactly the connectivity failure", unavailable.Checks)
	}
	for _, check := range unavailable.Checks {
		if check.Name == health.CheckMigrations {
			t.Errorf("migration status check ran without connectivity: %+v", check)
		}
	}
}

func assertReportCheck(t *testing.T, report health.Report, name, wantStatus, wantReason string) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			if check.Status != wantStatus || check.Reason != wantReason {
				t.Errorf("check %q = %+v, want status %q reason %q", name, check, wantStatus, wantReason)
			}
			return
		}
	}
	t.Errorf("report has no %q check: %+v", name, report.Checks)
}

// assertColumnsExist verifies that a table exists with exactly the expected
// columns in ordinal order on the leg backend.
func assertColumnsExist(t *testing.T, ctx *Context, table string, want ...string) {
	t.Helper()
	columns, err := migrations.ColumnNames(context.Background(), ctx.DB, ctx.Backend, table)
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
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
