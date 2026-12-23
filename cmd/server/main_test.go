package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// hermeticLoadOptions returns LoadOptions that read no real environment and
// search no default paths, so tests never depend on the host machine. A
// zero-argument call must still pass an empty (non-nil) environment: a nil
// slice would make Load read os.Environ.
func hermeticLoadOptions(env ...string) config.LoadOptions {
	if env == nil {
		env = []string{}
	}
	return config.LoadOptions{Environ: env, SearchPaths: []string{}}
}

// TestDefaultConfigurationPreservesADR0012Timeouts keeps the Phase 0 scaffold
// evidence: the validated configuration produces the same listener defaults
// the scaffold hard-coded, now sourced from internal/config.
func TestDefaultConfigurationPreservesADR0012Timeouts(t *testing.T) {
	cfg, err := config.Load(hermeticLoadOptions())
	if err != nil {
		t.Fatalf("load default configuration: %v", err)
	}
	server, err := newHTTPServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("newHTTPServer: %v", err)
	}
	if server.Addr != "127.0.0.1:8080" {
		t.Fatalf("Addr = %q, want 127.0.0.1:8080", server.Addr)
	}
	if server.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %s, want 10s", server.ReadHeaderTimeout)
	}
	if server.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %s, want 120s", server.IdleTimeout)
	}
	if cfg.HTTP.GracefulShutdownTimeout != 30*time.Second {
		t.Fatalf("graceful shutdown timeout = %s, want 30s", cfg.HTTP.GracefulShutdownTimeout)
	}
	if server.TLSConfig != nil {
		t.Fatal("loopback-http default must not configure TLS")
	}
}

func TestNewHTTPServerUsesConfiguredAddressAndTimeouts(t *testing.T) {
	cfg, err := config.Load(hermeticLoadOptions(
		"I18N_HTTP__ADDR=127.0.0.1:9090",
		"I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS=15",
		"I18N_HTTP__IDLE_TIMEOUT_SECONDS=180",
	))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	server, err := newHTTPServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("newHTTPServer: %v", err)
	}
	if server.Addr != "127.0.0.1:9090" {
		t.Fatalf("Addr = %q, want the configured address", server.Addr)
	}
	if server.ReadHeaderTimeout != 15*time.Second || server.IdleTimeout != 180*time.Second {
		t.Fatalf("timeouts = %s/%s, want the configured values", server.ReadHeaderTimeout, server.IdleTimeout)
	}
}

func TestNewHTTPServerHTTPSConfiguresTLSMinimum_SEC003(t *testing.T) {
	cfg, err := config.Load(hermeticLoadOptions(
		"I18N_HTTP__ADDR=127.0.0.1:8443",
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_HTTP__TLS__MIN_VERSION=1.3",
	))
	if err != nil {
		t.Fatalf("load https configuration: %v", err)
	}
	server, err := newHTTPServer(cfg, nil, nil)
	if err != nil {
		t.Fatalf("newHTTPServer: %v", err)
	}
	if server.TLSConfig == nil || server.TLSConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("TLSConfig = %+v, want a TLS 1.3 minimum", server.TLSConfig)
	}
}

func TestLoadAndPrintConfigPrintsRedactedEffectiveJSON_SEC003(t *testing.T) {
	var stdout bytes.Buffer
	_, err := loadAndPrintConfig(hermeticLoadOptions(
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:super-secret-password@db.example/i18n",
	), &stdout)
	if err != nil {
		t.Fatalf("loadAndPrintConfig: %v", err)
	}
	printed := stdout.String()
	if strings.Contains(printed, "super-secret-password") {
		t.Fatal("effective configuration print leaked the DSN password")
	}
	if !strings.Contains(printed, config.RedactedPlaceholder) {
		t.Fatal("effective configuration print did not redact the DSN")
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("effective configuration is not valid JSON: %v", err)
	}
}

func TestLoadAndPrintConfigRejectsInvalidConfiguration(t *testing.T) {
	var stdout bytes.Buffer
	_, err := loadAndPrintConfig(hermeticLoadOptions("I18N_UNKNOWN_SETTING=1"), &stdout)
	if err == nil {
		t.Fatal("loadAndPrintConfig accepted an unknown environment variable")
	}
	var configErr *config.Error
	if !errors.As(err, &configErr) || configErr.Code != config.CodeUnknownEnvironmentVariable {
		t.Fatalf("error = %v, want code %s", err, config.CodeUnknownEnvironmentVariable)
	}
	if stdout.Len() != 0 {
		t.Fatal("invalid configuration must not print an effective configuration")
	}
}

// TestRunServesWithLoadedConfiguration exercises the composition root
// end to end with an already-canceled context: the database opens, production
// migrations run, the listener starts on an ephemeral port, and the server
// shuts down immediately.
func TestRunServesWithLoadedConfiguration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout bytes.Buffer
	dbPath := filepath.Join(t.TempDir(), "data", "i18n.db")
	if err := run(ctx, hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:0", "I18N_DATABASE__PATH="+dbPath), &stdout); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(stdout.String(), `"addr": "127.0.0.1:0"`) {
		t.Fatal("run did not print the effective configuration")
	}
	// The startup path opened the configured database, created its parent
	// directory, and applied the production migrations before serving.
	assertMigratedDatabase(t, dbPath)
}

// TestRunAppliesProductionMigrationsOnStartup proves the P1-002 server wiring:
// a fresh database file receives the complete production schema during run.
func TestRunAppliesProductionMigrationsOnStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout bytes.Buffer
	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "i18n.db")
	if err := run(ctx, hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:0", "I18N_DATABASE__PATH="+dbPath), &stdout); err != nil {
		t.Fatalf("run: %v", err)
	}
	assertMigratedDatabase(t, dbPath)

	// A second startup against the same database is idempotent.
	if err := run(ctx, hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:0", "I18N_DATABASE__PATH="+dbPath), &stdout); err != nil {
		t.Fatalf("second run against the migrated database: %v", err)
	}
	assertMigratedDatabase(t, dbPath)
}

// assertMigratedDatabase opens the database file at path through the real
// adapter and verifies the full production catalog and migration status.
func assertMigratedDatabase(t *testing.T, path string) {
	t.Helper()
	handle, err := sqlite.Open(context.Background(), contract.Config{
		Backend: contract.BackendSQLite,
		DSN:     path,
	})
	if err != nil {
		t.Fatalf("open migrated database %s: %v", path, err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close migrated database: %v", err)
		}
	}()
	names, err := migrations.TableNames(context.Background(), handle.DB, contract.BackendSQLite)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	want := migrations.ExpectedTables()
	if len(names) != len(want) {
		t.Fatalf("tables = %v, want %v", names, want)
	}
	for index := range want {
		if names[index] != want[index] {
			t.Fatalf("tables = %v, want %v", names, want)
		}
	}
	status, err := migrations.CheckStatus(context.Background(), handle.DB, contract.BackendSQLite)
	if err != nil {
		t.Fatalf("CheckStatus: %v", err)
	}
	if !status.Current() {
		t.Fatalf("migration status = %+v, want current", status)
	}
}

// TestRunFailsWhenDatabaseUnavailable proves startup fails closed when the
// configured database cannot be reached, without leaking the DSN or any of
// its components (password, user, host, database) into the error.
func TestRunFailsWhenDatabaseUnavailable(t *testing.T) {
	const dsn = "postgres://i18n:super-secret-password@127.0.0.1:1/i18n?sslmode=disable"
	var stdout bytes.Buffer
	err := run(context.Background(), hermeticLoadOptions(
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN="+dsn,
	), &stdout)
	if err == nil {
		t.Fatal("run accepted an unreachable PostgreSQL target")
	}
	for _, leaked := range []string{"super-secret-password", dsn, "user=i18n", "127.0.0.1", "database=i18n"} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("startup error leaked %q: %v", leaked, err)
		}
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Errorf("startup error did not redact components: %v", err)
	}
}

// TestNewSecretRedactor proves the DSN redactor handles every error shape
// pgx produces: the verbatim DSN on parse failures and host=... user=...
// database=... component formats on connect failures, for both URL-form and
// keyword-form DSNs.
func TestNewSecretRedactor(t *testing.T) {
	t.Run("URL form redacts full DSN and components", func(t *testing.T) {
		redact := newSecretRedactor("postgres://svc:hunter2@db.internal:5432/appdb?sslmode=disable")
		for _, message := range []string{
			"cannot parse `postgres://svc:hunter2@db.internal:5432/appdb?sslmode=disable`: failed to parse as URL",
			"failed to connect to host=db.internal user=svc database=appdb: server error (FATAL: password authentication failed for user \"svc\" (SQLSTATE 28P01))",
			"dial tcp db.internal:5432: connect: connection refused",
		} {
			out := redact(message)
			for _, leaked := range []string{"hunter2", "svc", "db.internal", "appdb", "5432", "postgres://"} {
				if strings.Contains(out, leaked) {
					t.Errorf("redacted message leaked %q: %s", leaked, out)
				}
			}
		}
	})

	t.Run("keyword form redacts components", func(t *testing.T) {
		redact := newSecretRedactor("host=db.internal user=svc password=hunter2 dbname=appdb port=5432")
		out := redact("failed to connect to host=db.internal user=svc database=appdb: password authentication failed for user \"svc\"")
		for _, leaked := range []string{"hunter2", "svc", "db.internal", "appdb"} {
			if strings.Contains(out, leaked) {
				t.Errorf("redacted message leaked %q: %s", leaked, out)
			}
		}
	})

	t.Run("empty DSN leaves text untouched", func(t *testing.T) {
		const message = "some ordinary error"
		if out := newSecretRedactor("")(message); out != message {
			t.Errorf("empty DSN redactor changed text: %q", out)
		}
	})

	t.Run("short components are not redacted", func(t *testing.T) {
		// A one-character component must not corrupt unrelated words.
		redact := newSecretRedactor("postgres://u:p@h:1/d")
		out := redact("user=u database=d host=h port=1")
		if !strings.Contains(out, "user=u") {
			t.Errorf("short component was redacted, corrupting the message: %s", out)
		}
	})
}

// TestRunLogsMigrationCounts proves the startup log distinguishes a fresh
// migrate from a no-op restart and reports applied/pending counts (UX m1).
func TestRunLogsMigrationCounts(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dbPath := filepath.Join(t.TempDir(), "i18n.db")
	opts := hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:0", "I18N_DATABASE__PATH="+dbPath)

	var stdout bytes.Buffer
	if err := run(ctx, opts, &stdout); err != nil {
		t.Fatalf("first run: %v", err)
	}
	first := logs.String()
	// The pending count is derived from the embedded production chain so a
	// new migration never silently falsifies this evidence.
	pendingCount := len(migrations.MustMigrations(contract.BackendSQLite))
	if !strings.Contains(first, "production migrations applied") || !strings.Contains(first, fmt.Sprintf("pending_before=%d", pendingCount)) {
		t.Errorf("fresh startup log missing applied counts:\n%s", first)
	}
	if strings.Contains(first, "already current") {
		t.Errorf("fresh startup claimed already current:\n%s", first)
	}

	logs.Reset()
	if err := run(ctx, opts, &stdout); err != nil {
		t.Fatalf("second run: %v", err)
	}
	second := logs.String()
	if !strings.Contains(second, "production migrations already current") || !strings.Contains(second, "pending_before=0") {
		t.Errorf("restart log missing no-op counts:\n%s", second)
	}
}

// TestRunLogsDowngradeWarning proves the startup log never claims "already
// current" when the database records migrations this binary does not know:
// that is a downgrade, and readiness reports schema_newer_than_binary.
func TestRunLogsDowngradeWarning(t *testing.T) {
	// Prepare a database whose history contains a version this binary does
	// not know, with every known migration applied (PendingCount == 0).
	dbPath := filepath.Join(t.TempDir(), "i18n.db")
	handle, err := sqlite.Open(context.Background(), contract.Config{
		Backend: contract.BackendSQLite,
		DSN:     dbPath,
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := migrations.Migrate(context.Background(), handle.DB, contract.BackendSQLite); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	insert := contract.BackendSQLite.Rebind(
		"INSERT INTO " + migrations.HistoryTable + " (version, name, applied_at) VALUES (?, ?, ?)")
	if _, err := handle.DB.ExecContext(context.Background(), insert, 88888, "future", "2026-01-02T03:04:05Z"); err != nil {
		t.Fatalf("insert future history row: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close handle: %v", err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout bytes.Buffer
	if err := run(ctx, hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:0", "I18N_DATABASE__PATH="+dbPath), &stdout); err != nil {
		t.Fatalf("run against a newer schema: %v", err)
	}
	logged := logs.String()
	if !strings.Contains(logged, "newer than this binary") {
		t.Errorf("downgrade startup log missing the warning:\n%s", logged)
	}
	if strings.Contains(logged, "already current") {
		t.Errorf("downgrade startup log misleadingly claims already current:\n%s", logged)
	}
	if !strings.Contains(logged, "88888") {
		t.Errorf("downgrade startup log missing the unknown versions:\n%s", logged)
	}
}

// TestOpenDatabaseCreatesSQLiteParentDirectory proves the zero-configuration
// SQLite default works on a clean node (ARC-002): the parent directory of the
// configured path is created before the adapter opens the file.
func TestOpenDatabaseCreatesSQLiteParentDirectory(t *testing.T) {
	cfg, err := config.Load(hermeticLoadOptions(
		"I18N_DATABASE__PATH=" + filepath.Join(t.TempDir(), "a", "b", "i18n.db"),
	))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	handle, err := openDatabase(context.Background(), cfg)
	if err != nil {
		t.Fatalf("openDatabase: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close handle: %v", err)
	}
}

func TestRunRejectsInvalidConfiguration(t *testing.T) {
	var stdout bytes.Buffer
	err := run(context.Background(), hermeticLoadOptions("I18N_UNKNOWN_SETTING=1"), &stdout)
	if err == nil {
		t.Fatal("run accepted an unknown environment variable")
	}
	var configErr *config.Error
	if !errors.As(err, &configErr) || configErr.Code != config.CodeUnknownEnvironmentVariable {
		t.Fatalf("error = %v, want code %s", err, config.CodeUnknownEnvironmentVariable)
	}
}
