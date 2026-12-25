package conformance

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/testutil"
)

// HarnessSmokeSuite exercises the infrastructure itself rather than product
// domain behavior. Its fixture tables are deliberately generic and can be
// replaced by later domain suites without changing the runner.
func HarnessSmokeSuite() Suite {
	return Suite{
		Name:           "harness_smoke",
		MigrationTable: "conformance_migrations",
		Migrations: []storage.Migration{
			{
				Version: 1,
				Name:    "create_harness_records",
				Statements: []string{`CREATE TABLE harness_records (
					id TEXT PRIMARY KEY,
					value TEXT NULL,
					revision BIGINT NOT NULL DEFAULT 1
				)`},
			},
			{
				Version: 2,
				Name:    "create_harness_events",
				Statements: []string{`CREATE TABLE harness_events (
					sequence BIGINT PRIMARY KEY,
					payload TEXT NOT NULL
				)`},
			},
			{
				Version:    3,
				Name:       "backend_specific_fixture",
				Statements: []string{"CREATE TABLE harness_default_sql (id TEXT PRIMARY KEY)"},
				BackendStatements: map[storage.Backend][]string{
					storage.BackendSQLite:     {"CREATE TABLE harness_backend_sql (id TEXT PRIMARY KEY, sqlite_value TEXT)"},
					storage.BackendPostgreSQL: {"CREATE TABLE harness_backend_sql (id TEXT PRIMARY KEY, postgres_value TEXT)"},
				},
			},
		},
		Cases: []Case{
			{Name: "migration_and_crud", Requirements: []string{"ARC-002", "ARC-003"}, Run: smokeMigrationAndCRUD},
			{Name: "migration_hook_rollback", Requirements: []string{"ARC-003", "OPS-002"}, Run: smokeMigrationHookRollback},
			{Name: "transaction_rollback_and_failure_injection", Requirements: []string{"DFF-005", "RT-003"}, Run: smokeTransactionRollback},
			{Name: "isolated_targets", Requirements: []string{"ARC-003"}, Run: smokeIsolatedTargets},
		},
	}
}

// SuiteManifest lets the verification entry-point owner map logical suite
// names to executable suites without duplicating fixture definitions.
var SuiteManifest = map[string]func() Suite{
	"harness_smoke":                HarnessSmokeSuite,
	"config":                       ConfigSuite,
	"migrations":                   MigrationsSuite,
	"local_sessions":               LocalSessionsSuite,
	"application_primitives":       ApplicationPrimitivesSuite,
	"oidc":                         OIDCSuite,
	"namespaces":                   NamespacesSuite,
	"languages":                    LanguagesSuite,
	"environments":                 EnvironmentsSuite,
	"deletion_primitives":          DeletionPrimitivesSuite,
	"bootstrap_audit_append":       BootstrapAuditAppendSuite,
	"bootstrap_recovery":           BootstrapRecoverySuite,
	"translation_semantics":        TranslationSemanticsSuite,
	"translation_crud_filters":     TranslationCRUDFiltersSuite,
	"optimistic_writes":            OptimisticWritesSuite,
	"canonical_translation_api":    CanonicalTranslationAPISuite,
	"bulk_upsert":                  BulkUpsertSuite,
	"snapshot_reads":               SnapshotReadsSuite,
	"snapshot_files":               SnapshotFilesSuite,
	"canonical_exports":            CanonicalExportsSuite,
	"locale_json_exports":          LocaleJSONExportsSuite,
	"cli_translation_slice":        CLITranslationSliceSuite,
	"cli_write_idempotency":        CLIWriteIdempotencySuite,
	"cli_auth":                     CLIAuthSuite,
	"cli_diff_copy":                CLIDiffCopySuite,
	"cli_diff_copy_idempotency":    CLIDiffCopyIdempotencySuite,
	"spa_translation_slice":        SPATranslationSliceSuite,
	"spa_write_idempotency":        SPAWriteIdempotencySuite,
	"spa_diff_copy":                SPADiffCopySuite,
	"spa_diff_copy_idempotency":    SPADiffCopyIdempotencySuite,
	"bulk_workflows":               BulkWorkflowsSuite,
	"bulk_workflows_idempotency":   BulkWorkflowsIdempotencySuite,
	"mutation_audit":               MutationAuditSuite,
	"application_creation":         ApplicationCreationSuite,
	"structure_api":                StructureAPISuite,
	"structure_authorization":      StructureAuthorizationSuite,
	"authorization_matrix":         AuthorizationMatrixSuite,
	"write_idempotency":            WriteIdempotencySuite,
	"public_logout":                PublicLogoutSuite,
	"roles":                        RolesSuite,
	"delegation":                   DelegationSuite,
	"api_keys":                     APIKeysSuite,
	"request_scopes":               RequestScopesSuite,
	"exact_replace_contract":       ExactReplaceContractSuite,
	"bulk_overload":                BulkOverloadSuite,
	"outbox_primitive":             OutboxPrimitiveSuite,
	"diff_taxonomy":                DiffTaxonomySuite,
	"diff_presentations":           DiffPresentationsSuite,
	"diff_receipts":                DiffReceiptsSuite,
	"copy_planning":                CopyPlanningSuite,
	"atomic_copy":                  AtomicCopySuite,
	"copy_outbox_integration":      CopyOutboxIntegrationSuite,
	"exact_replace":                ExactReplaceSuite,
	"change_feed":                  ChangeFeedSuite,
	"realtime_recovery":            RealtimeRecoverySuite,
	"replay_compaction":            ReplayCompactionSuite,
	"websocket_authorization":      WebSocketAuthorizationSuite,
	"auto_translation":             AutoTranslationSuite,
	"realtime_chaos":               RealtimeChaosSuite,
	"auto_translation_chaos":       AutoTranslationChaosSuite,
	"retention_compaction":         RetentionCompactionSuite,
	"audit_reading":                AuditReadingSuite,
	"auto_translate_endpoints":     AutoTranslateEndpointsSuite,
	"audit_integrity":              AuditIntegritySuite,
	"account_recovery":             AccountRecoverySuite,
	"telemetry_redaction":          TelemetryRedactionSuite,
	"upgrades":                     UpgradesSuite,
	"operations_failure_injection": OperationsFailureInjectionSuite,
	"version_compatibility":        VersionCompatibilitySuite,
	"deployment_encryption":        DeploymentEncryptionSuite,
	"overload_protection":          OverloadProtectionSuite,
}

func LookupSuite(name string) (Suite, bool) {
	factory, ok := SuiteManifest[name]
	if !ok {
		return Suite{}, false
	}
	return factory(), true
}

func smokeMigrationAndCRUD(t *testing.T, ctx *Context) {
	history, err := ctx.Migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("read migration history: %v", err)
	}
	if len(history) != 3 || history[0].Version != 1 || history[1].Version != 2 || history[2].Version != 3 {
		t.Fatalf("unexpected migration history: %+v", history)
	}
	for _, record := range history {
		if !record.AppliedAt.Equal(ctx.Clock.Now()) {
			t.Fatalf("migration timestamps are not controlled by the fixture clock: %+v", history)
		}
	}
	var backendRows int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM harness_backend_sql").Scan(&backendRows); err != nil {
		t.Fatalf("backend-specific migration was not selected: %v", err)
	}
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM harness_default_sql").Scan(&backendRows); err == nil {
		t.Fatal("default SQL ran in addition to the backend-specific override")
	}
	// Running the same migrator again must be a no-op.
	if err := ctx.Migrator.Migrate(context.Background(), ctx.DB); err != nil {
		t.Fatalf("reapply migrations: %v", err)
	}

	missingID := ctx.NextULID().String()
	emptyID := ctx.NextULID().String()
	insert := ctx.Rebind("INSERT INTO harness_records (id, value, revision) VALUES (?, ?, ?)")
	if _, err := ctx.DB.ExecContext(context.Background(), insert, missingID, nil, 1); err != nil {
		t.Fatalf("insert missing fixture: %v", err)
	}
	if _, err := ctx.DB.ExecContext(context.Background(), insert, emptyID, "", 1); err != nil {
		t.Fatalf("insert empty fixture: %v", err)
	}
	assertNullValue(t, ctx.DB, ctx.Rebind("SELECT value FROM harness_records WHERE id = ?"), missingID, false)
	assertNullValue(t, ctx.DB, ctx.Rebind("SELECT value FROM harness_records WHERE id = ?"), emptyID, true)
}

func smokeMigrationHookRollback(t *testing.T, ctx *Context) {
	injected := errors.New("injected migration hook failure")
	migrator := ctx.Migrator
	migrator.Migrations = []storage.Migration{{
		Version:    99,
		Name:       "must_roll_back",
		Statements: []string{"CREATE TABLE harness_migration_rollback (id TEXT PRIMARY KEY)"},
	}}
	migrator.Hooks.BeforeMigration = func(_ context.Context, _ storage.DBTX, migration storage.Migration) error {
		if migration.Version == 99 {
			return injected
		}
		return nil
	}
	if err := migrator.Migrate(context.Background(), ctx.DB); !errors.Is(err, injected) {
		t.Fatalf("migration hook error = %v, want injected failure", err)
	}
	history, err := migrator.History(context.Background(), ctx.DB)
	if err != nil {
		t.Fatalf("read history after failed migration: %v", err)
	}
	if len(history) != 3 {
		t.Fatalf("failed migration was recorded: %+v", history)
	}
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM harness_migration_rollback").Scan(&count); err == nil {
		t.Fatalf("failed migration table exists with %d rows; DDL was not rolled back", count)
	}
}

func assertNullValue(t *testing.T, db *sql.DB, query, id string, wantValid bool) {
	t.Helper()
	var value sql.NullString
	if err := db.QueryRowContext(context.Background(), query, id).Scan(&value); err != nil {
		t.Fatalf("read fixture %s: %v", id, err)
	}
	if value.Valid != wantValid || (wantValid && value.String != "") {
		t.Fatalf("fixture %s: got %+v, want valid=%t empty", id, value, wantValid)
	}
}

func smokeTransactionRollback(t *testing.T, ctx *Context) {
	callbackErr := errors.New("fixture callback failed")
	err := ctx.WithTx(context.Background(), storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(txCtx, ctx.Rebind("INSERT INTO harness_records (id, value) VALUES (?, ?)"), "rollback-callback", "not committed")
		if err != nil {
			return err
		}
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("callback error = %v, want %v", err, callbackErr)
	}
	assertRecordCount(t, ctx.DB, 0)

	ctx.Failures.FailOnce(testutil.CrashBeforeCommit, testutil.ErrInjectedFailure)
	err = ctx.WithTx(context.Background(), storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(txCtx, ctx.Rebind("INSERT INTO harness_records (id, value) VALUES (?, ?)"), "rollback-injected", "not committed")
		return err
	})
	if !errors.Is(err, testutil.ErrInjectedFailure) {
		t.Fatalf("injected commit error = %v", err)
	}
	assertRecordCount(t, ctx.DB, 0)
	// One rollback hook belongs to the callback failure above and one to
	// the injected before-commit failure.
	if ctx.Failures.Hits(testutil.CrashBeforeCommit) != 1 || ctx.Failures.Hits(testutil.CrashBeforeRollback) != 2 {
		t.Fatalf("unexpected crash-point hits: before_commit=%d before_rollback=%d", ctx.Failures.Hits(testutil.CrashBeforeCommit), ctx.Failures.Hits(testutil.CrashBeforeRollback))
	}

	if err := ctx.WithTx(context.Background(), storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(txCtx, ctx.Rebind("INSERT INTO harness_records (id, value) VALUES (?, ?)"), "committed", "yes")
		return err
	}); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}
	assertRecordCount(t, ctx.DB, 1)

	// An after-commit failure is explicitly not represented as a rollback.
	ctx.Failures.FailOnce(testutil.CrashAfterCommit, testutil.ErrInjectedFailure)
	err = ctx.WithTx(context.Background(), storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(txCtx, ctx.Rebind("INSERT INTO harness_records (id, value) VALUES (?, ?)"), "committed-before-hook", "yes")
		return err
	})
	var postCommit *storage.PostCommitError
	if !errors.As(err, &postCommit) || !postCommit.CommitCompleted {
		t.Fatalf("after-commit error = %#v, want PostCommitError with completed commit", err)
	}
	assertRecordCount(t, ctx.DB, 2)
}

func assertRecordCount(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM harness_records").Scan(&got); err != nil {
		t.Fatalf("count fixtures: %v", err)
	}
	if got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}
}

func smokeIsolatedTargets(t *testing.T, ctx *Context) {
	opener, err := openerForBackend(ctx.Backend)
	if err != nil {
		t.Fatalf("select second target opener: %v", err)
	}
	other, err := storage.OpenIsolated(context.Background(), storage.Config{
		Backend:   ctx.Backend,
		DSN:       ctx.Config.DSN,
		Directory: t.TempDir(),
	}, opener)
	if err != nil {
		t.Fatalf("open second isolated target: %v", err)
	}
	defer func() {
		if err := other.Close(); err != nil {
			t.Errorf("close second isolated target: %v", err)
		}
	}()
	otherMigrator := ctx.Migrator
	if err := otherMigrator.Migrate(context.Background(), other.DB); err != nil {
		t.Fatalf("migrate second isolated target: %v", err)
	}
	if _, err := other.DB.ExecContext(context.Background(), "INSERT INTO harness_records (id, value) VALUES ('other', 'other')"); err != nil {
		t.Fatalf("insert into second target: %v", err)
	}
	assertRecordCount(t, ctx.DB, 0)
	var otherCount int
	if err := other.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM harness_records").Scan(&otherCount); err != nil {
		t.Fatalf("count second target: %v", err)
	}
	if otherCount != 1 {
		t.Fatalf("second target count = %d, want 1", otherCount)
	}
	if ctx.Backend == storage.BackendPostgreSQL && (ctx.Storage.Schema == "" || ctx.Storage.Schema == other.Schema) {
		t.Fatalf("PostgreSQL schemas are not isolated: %q and %q", ctx.Storage.Schema, other.Schema)
	}
}
