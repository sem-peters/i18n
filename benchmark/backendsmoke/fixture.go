package backendsmoke

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

const (
	FixtureSeed       = 20261222
	FixtureValueCount = 200
)

type FixtureConfig struct {
	Backend   storage.Backend
	DSN       string
	Directory string
}

type FixtureResult struct {
	Backend                string `json:"backend"`
	Version                string `json:"version"`
	IdentityVerified       bool   `json:"identity_verified"`
	Inserted               int    `json:"inserted"`
	ExactReads             int    `json:"exact_reads"`
	Updated                int    `json:"updated"`
	UpdatedExactReads      int    `json:"updated_exact_reads"`
	MissingVsEmptyVerified bool   `json:"missing_vs_empty_verified"`
	CommittedRows          int    `json:"committed_rows"`
	CommittedEvents        int    `json:"committed_events"`
	RollbackRows           int    `json:"rollback_rows"`
	RollbackEvents         int    `json:"rollback_events"`
	SnapshotValue          string `json:"snapshot_value"`
	SnapshotPayload        string `json:"snapshot_payload"`
	FinalStateSHA256       string `json:"final_state_sha256"`
	CleanupVerified        bool   `json:"cleanup_verified"`
}

type FixtureValue struct {
	ID       string  `json:"id"`
	Value    *string `json:"value"`
	Revision int64   `json:"revision"`
}

type FixtureMigration struct {
	Version    int64    `json:"version"`
	Name       string   `json:"name"`
	Statements []string `json:"statements"`
}

type FixtureDefinition struct {
	SchemaVersion string           `json:"schemaVersion"`
	Seed          int64            `json:"seed"`
	Migration     FixtureMigration `json:"migration"`
	Values        []FixtureValue   `json:"values"`
}

func (m FixtureMigration) StorageMigration() storage.Migration {
	return storage.Migration{Version: m.Version, Name: m.Name, Statements: append([]string(nil), m.Statements...)}
}

func Fixture() FixtureDefinition {
	values := make([]FixtureValue, 0, FixtureValueCount)
	for index := 0; index < FixtureValueCount; index++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%d/%d", FixtureSeed, index)))
		value := hex.EncodeToString(digest[:12])
		item := FixtureValue{ID: fmt.Sprintf("key-%03d", index), Value: &value, Revision: 1}
		switch index {
		case 0:
			item.Value = nil
		case 1:
			empty := ""
			item.Value = &empty
		}
		values = append(values, item)
	}
	return FixtureDefinition{
		SchemaVersion: "i18n.storage-backendsmoke-fixture.v1",
		Seed:          FixtureSeed,
		Migration: FixtureMigration{
			Version: 1,
			Name:    "create_backendsmoke_fixture",
			Statements: []string{
				`CREATE TABLE backendsmoke_values (id TEXT PRIMARY KEY, value TEXT NULL, revision BIGINT NOT NULL)`,
				`CREATE TABLE backendsmoke_events (sequence BIGINT PRIMARY KEY, value_id TEXT NOT NULL, payload TEXT NOT NULL, FOREIGN KEY (value_id) REFERENCES backendsmoke_values(id))`,
			},
		},
		Values: values,
	}
}

// RunFixture opens a real isolated target through internal/storage.OpenIsolated,
// executes the shared fixture, closes it, and verifies adapter-owned cleanup.
func RunFixture(ctx context.Context, config FixtureConfig) (FixtureResult, error) {
	result := FixtureResult{Backend: config.Backend.String()}
	isolationRoot := filepath.Join(config.Directory, "isolated-"+config.Backend.String())
	if config.Backend == storage.BackendSQLite {
		if err := os.MkdirAll(isolationRoot, 0o700); err != nil {
			return result, fmt.Errorf("create SQLite isolation parent: %w", err)
		}
		defer func() { _ = os.RemoveAll(isolationRoot) }()
	}
	handle, err := openIsolated(ctx, config, isolationRoot)
	if err != nil {
		return result, redactedError(config.DSN, err)
	}
	result, runErr := ExerciseFixture(ctx, handle)
	version, identityErr := backendVersion(ctx, handle, config.Backend)
	result.Version = version
	result.IdentityVerified = identityErr == nil
	closeErr := handle.Close()
	cleanupErr := verifyCleanup(config, isolationRoot, handle.Schema)
	if cleanupErr == nil {
		result.CleanupVerified = true
	}
	if err := errors.Join(runErr, identityErr, closeErr, cleanupErr); err != nil {
		return result, redactedError(config.DSN, err)
	}
	return result, nil
}

func openIsolated(ctx context.Context, config FixtureConfig, isolationRoot string) (*storage.Handle, error) {
	var opener storage.Opener
	switch config.Backend {
	case storage.BackendSQLite:
		opener = sqlite.Opener{}
	case storage.BackendPostgreSQL:
		opener = postgres.Opener{}
	default:
		return nil, fmt.Errorf("unsupported real backend %q", config.Backend)
	}
	return storage.OpenIsolated(ctx, storage.Config{
		Backend: config.Backend, DSN: config.DSN, Directory: isolationRoot,
		MaxOpenConns: 4, MaxIdleConns: 4,
	}, opener)
}

func backendVersion(ctx context.Context, handle *storage.Handle, expected storage.Backend) (string, error) {
	if handle == nil {
		return "", fmt.Errorf("wrong backend identity: nil handle, want %q", expected)
	}
	if handle.Backend != expected {
		return "", fmt.Errorf("wrong backend identity: got %q, want %q", handle.Backend, expected)
	}
	query := "SELECT sqlite_version()"
	if expected == storage.BackendPostgreSQL {
		query = "SHOW server_version"
	}
	var version string
	if err := handle.DB.QueryRowContext(ctx, query).Scan(&version); err != nil {
		return "", fmt.Errorf("read %s server identity: %w", expected, err)
	}
	if version == "" {
		return "", fmt.Errorf("empty %s server version", expected)
	}
	return version, nil
}

func verifyCleanup(config FixtureConfig, isolationRoot, schema string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if config.Backend == storage.BackendSQLite {
		entries, err := os.ReadDir(isolationRoot)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("verify SQLite cleanup: %w", err)
		}
		if len(entries) != 0 {
			return fmt.Errorf("SQLite isolation directory retains %d entries", len(entries))
		}
		return nil
	}
	if config.Backend != storage.BackendPostgreSQL {
		return fmt.Errorf("unsupported cleanup backend %q", config.Backend)
	}
	admin, err := postgres.Open(ctx, storage.Config{Backend: storage.BackendPostgreSQL, DSN: config.DSN, MaxOpenConns: 1, MaxIdleConns: 1})
	if err != nil {
		return fmt.Errorf("open PostgreSQL cleanup verification: %w", err)
	}
	var count int
	queryErr := admin.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_namespace WHERE nspname = $1", schema).Scan(&count)
	closeErr := admin.Close()
	if queryErr != nil {
		return fmt.Errorf("verify PostgreSQL schema cleanup: %w", queryErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close PostgreSQL cleanup verification: %w", closeErr)
	}
	if count != 0 {
		return fmt.Errorf("PostgreSQL schema still exists after cleanup")
	}
	return nil
}

// ExerciseFixture is the entire backend-neutral test body. The only SQL
// adaptation is the production backend's placeholder rebinding.
func ExerciseFixture(ctx context.Context, handle *storage.Handle) (FixtureResult, error) {
	result := FixtureResult{Backend: handle.Backend.String()}
	fixture := Fixture()
	migrator := storage.Migrator{
		Backend: handle.Backend, Table: "backendsmoke_migrations",
		Migrations: []storage.Migration{fixture.Migration.StorageMigration()},
		Now:        func() time.Time { return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) },
	}
	if err := migrator.Migrate(ctx, handle.DB); err != nil {
		return result, fmt.Errorf("apply shared fixture migration: %w", err)
	}
	insert := handle.Backend.Rebind("INSERT INTO backendsmoke_values (id, value, revision) VALUES (?, ?, ?)")
	if err := storage.WithTx(ctx, handle, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		for _, item := range fixture.Values {
			var value any
			if item.Value != nil {
				value = *item.Value
			}
			if _, err := tx.ExecContext(txCtx, insert, item.ID, value, item.Revision); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return result, fmt.Errorf("insert shared fixture: %w", err)
	}
	result.Inserted = len(fixture.Values)

	read := handle.Backend.Rebind("SELECT value, revision FROM backendsmoke_values WHERE id = ?")
	for _, item := range fixture.Values {
		var value sql.NullString
		var revision int64
		if err := handle.DB.QueryRowContext(ctx, read, item.ID).Scan(&value, &revision); err != nil {
			return result, fmt.Errorf("exact read %s: %w", item.ID, err)
		}
		if revision != item.Revision || !nullStringEqual(value, item.Value) {
			return result, fmt.Errorf("exact read %s returned value=%+v revision=%d", item.ID, value, revision)
		}
		result.ExactReads++
	}
	update := handle.Backend.Rebind("UPDATE backendsmoke_values SET revision = revision + 1 WHERE id = ?")
	for _, item := range fixture.Values {
		updateResult, err := handle.DB.ExecContext(ctx, update, item.ID)
		if err != nil {
			return result, fmt.Errorf("update %s: %w", item.ID, err)
		}
		rows, err := updateResult.RowsAffected()
		if err != nil || rows != 1 {
			return result, fmt.Errorf("update %s affected %d rows (error %v), want 1", item.ID, rows, err)
		}
		result.Updated++
		var value sql.NullString
		var revision int64
		if err := handle.DB.QueryRowContext(ctx, read, item.ID).Scan(&value, &revision); err != nil {
			return result, fmt.Errorf("updated exact read %s: %w", item.ID, err)
		}
		if revision != item.Revision+1 || !nullStringEqual(value, item.Value) {
			return result, fmt.Errorf("updated exact read %s returned value=%+v revision=%d", item.ID, value, revision)
		}
		result.UpdatedExactReads++
	}
	if err := verifyMissingVersusEmpty(ctx, handle); err != nil {
		return result, err
	}
	result.MissingVsEmptyVerified = true

	insertRow := handle.Backend.Rebind("INSERT INTO backendsmoke_values (id, value, revision) VALUES (?, ?, ?)")
	insertEvent := handle.Backend.Rebind("INSERT INTO backendsmoke_events (sequence, value_id, payload) VALUES (?, ?, ?)")
	if err := storage.WithTx(ctx, handle, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(txCtx, insertRow, "committed-row", "committed", 1); err != nil {
			return err
		}
		_, err := tx.ExecContext(txCtx, insertEvent, 1, "committed-row", "committed-event")
		return err
	}); err != nil {
		return result, fmt.Errorf("commit fixture transaction: %w", err)
	}

	injected := errors.New("injected before-commit failure")
	err := storage.WithTx(ctx, handle, storage.TxOptions{Hooks: storage.TxHookFuncs{
		BeforeCommitFunc: func(context.Context) error { return injected },
	}}, func(txCtx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(txCtx, insertRow, "rollback-before-commit", "discard", 1); err != nil {
			return err
		}
		_, err := tx.ExecContext(txCtx, insertEvent, 2, "rollback-before-commit", "discard-event")
		return err
	})
	if !errors.Is(err, injected) {
		return result, fmt.Errorf("before-commit injection error = %v, want injected failure", err)
	}
	callbackFailure := errors.New("injected callback failure")
	err = storage.WithTx(ctx, handle, storage.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(txCtx, insertRow, "rollback-callback", "discard", 1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(txCtx, insertEvent, 3, "rollback-callback", "discard-event"); err != nil {
			return err
		}
		return callbackFailure
	})
	if !errors.Is(err, callbackFailure) {
		return result, fmt.Errorf("callback injection error = %v, want injected failure", err)
	}
	if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM backendsmoke_values WHERE id LIKE 'rollback-%'").Scan(&result.RollbackRows); err != nil {
		return result, fmt.Errorf("count rolled-back rows: %w", err)
	}
	if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM backendsmoke_events WHERE value_id LIKE 'rollback-%'").Scan(&result.RollbackEvents); err != nil {
		return result, fmt.Errorf("count rolled-back events: %w", err)
	}
	if result.RollbackRows != 0 || result.RollbackEvents != 0 {
		return result, fmt.Errorf("rollback left %d rows and %d events", result.RollbackRows, result.RollbackEvents)
	}
	if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM backendsmoke_values WHERE id = 'committed-row'").Scan(&result.CommittedRows); err != nil {
		return result, fmt.Errorf("count committed rows: %w", err)
	}
	if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM backendsmoke_events WHERE value_id = 'committed-row'").Scan(&result.CommittedEvents); err != nil {
		return result, fmt.Errorf("count committed events: %w", err)
	}
	if result.CommittedRows != 1 || result.CommittedEvents != 1 {
		return result, fmt.Errorf("committed counts = %d/%d, want 1/1", result.CommittedRows, result.CommittedEvents)
	}
	if err := readAtomicSnapshot(ctx, handle, &result); err != nil {
		return result, err
	}
	digest, err := finalStateDigest(ctx, handle)
	if err != nil {
		return result, err
	}
	result.FinalStateSHA256 = digest
	return result, nil
}

func verifyMissingVersusEmpty(ctx context.Context, handle *storage.Handle) error {
	query := handle.Backend.Rebind("SELECT value FROM backendsmoke_values WHERE id = ?")
	var value sql.NullString
	if err := handle.DB.QueryRowContext(ctx, query, "absent-key").Scan(&value); !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("absent row error = %v, want sql.ErrNoRows", err)
	}
	if err := handle.DB.QueryRowContext(ctx, query, "key-000").Scan(&value); err != nil {
		return fmt.Errorf("read NULL fixture: %w", err)
	}
	if value.Valid {
		return fmt.Errorf("NULL fixture was returned as non-NULL %q", value.String)
	}
	if err := handle.DB.QueryRowContext(ctx, query, "key-001").Scan(&value); err != nil {
		return fmt.Errorf("read empty fixture: %w", err)
	}
	if !value.Valid || value.String != "" {
		return fmt.Errorf("empty fixture = %+v, want valid empty string", value)
	}
	return nil
}

func readAtomicSnapshot(ctx context.Context, handle *storage.Handle, result *FixtureResult) error {
	tx, err := handle.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin atomic snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	valueQuery := handle.Backend.Rebind("SELECT value FROM backendsmoke_values WHERE id = ?")
	eventQuery := handle.Backend.Rebind("SELECT payload FROM backendsmoke_events WHERE value_id = ?")
	if err := tx.QueryRowContext(ctx, valueQuery, "committed-row").Scan(&result.SnapshotValue); err != nil {
		return fmt.Errorf("snapshot row read: %w", err)
	}
	if err := tx.QueryRowContext(ctx, eventQuery, "committed-row").Scan(&result.SnapshotPayload); err != nil {
		return fmt.Errorf("snapshot event read: %w", err)
	}
	if result.SnapshotValue != "committed" || result.SnapshotPayload != "committed-event" {
		return fmt.Errorf("snapshot returned %q/%q", result.SnapshotValue, result.SnapshotPayload)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit atomic snapshot: %w", err)
	}
	return nil
}

func finalStateDigest(ctx context.Context, handle *storage.Handle) (string, error) {
	type row struct {
		ID       string  `json:"id"`
		Value    *string `json:"value"`
		Revision int64   `json:"revision"`
	}
	type event struct {
		Sequence int64  `json:"sequence"`
		ValueID  string `json:"value_id"`
		Payload  string `json:"payload"`
	}
	state := struct {
		Rows   []row   `json:"rows"`
		Events []event `json:"events"`
	}{Rows: []row{}, Events: []event{}}
	rows, err := handle.DB.QueryContext(ctx, "SELECT id, value, revision FROM backendsmoke_values ORDER BY id")
	if err != nil {
		return "", fmt.Errorf("read final rows: %w", err)
	}
	for rows.Next() {
		var item row
		var value sql.NullString
		if err := rows.Scan(&item.ID, &value, &item.Revision); err != nil {
			_ = rows.Close()
			return "", fmt.Errorf("scan final row: %w", err)
		}
		if value.Valid {
			copy := value.String
			item.Value = &copy
		}
		state.Rows = append(state.Rows, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", fmt.Errorf("iterate final rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return "", fmt.Errorf("close final rows: %w", err)
	}
	events, err := handle.DB.QueryContext(ctx, "SELECT sequence, value_id, payload FROM backendsmoke_events ORDER BY sequence")
	if err != nil {
		return "", fmt.Errorf("read final events: %w", err)
	}
	for events.Next() {
		var item event
		if err := events.Scan(&item.Sequence, &item.ValueID, &item.Payload); err != nil {
			_ = events.Close()
			return "", fmt.Errorf("scan final event: %w", err)
		}
		state.Events = append(state.Events, item)
	}
	if err := events.Err(); err != nil {
		_ = events.Close()
		return "", fmt.Errorf("iterate final events: %w", err)
	}
	if err := events.Close(); err != nil {
		return "", fmt.Errorf("close final events: %w", err)
	}
	data, err := json.Marshal(state)
	if err != nil {
		return "", fmt.Errorf("encode final state: %w", err)
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func nullStringEqual(actual sql.NullString, expected *string) bool {
	if expected == nil {
		return !actual.Valid
	}
	return actual.Valid && actual.String == *expected
}

func redactedError(dsn string, err error) error {
	if err == nil {
		return nil
	}
	return errors.New(NewRedactor(dsn).Text(err.Error()))
}
