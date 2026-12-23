package health_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/health"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// openSQLite opens a private file-backed SQLite database through the real
// adapter.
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
// PostgreSQL when a DSN is configured, so readiness behavior is verified
// identically on both backends whenever a server is available.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		body(t, openSQLite(t))
	})
	t.Run("postgres", func(t *testing.T) {
		body(t, openPostgres(t))
	})
}

func migrate(t *testing.T, handle *contract.Handle) {
	t.Helper()
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
}

func checkByName(t *testing.T, report health.Report, name string) health.CheckResult {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("report has no %q check: %+v", name, report.Checks)
	return health.CheckResult{}
}

func requireCheck(t *testing.T, report health.Report, name, wantStatus, wantReason string) {
	t.Helper()
	got := checkByName(t, report, name)
	if got.Status != wantStatus || got.Reason != wantReason {
		t.Errorf("check %q = %+v, want status %q reason %q", name, got, wantStatus, wantReason)
	}
}

// TestReadinessReadyWhenConnectedAndMigrated proves the P1-002 health
// requirement on both backends: readiness is ready exactly when the database
// is reachable and the production migrations are fully applied.
func TestReadinessReadyWhenConnectedAndMigrated(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		checker := health.NewDatabaseChecker(handle, handle.Backend)

		// Before migrations: not ready; connectivity is independent of
		// migrations, so the database check passes while migrations report
		// pending.
		before := checker.Check(context.Background())
		if before.Ready() || before.Status != health.StatusNotReady {
			t.Fatalf("readiness before migrate = %+v, want not_ready", before)
		}
		requireCheck(t, before, health.CheckDatabase, health.CheckOK, "")
		requireCheck(t, before, health.CheckMigrations, health.CheckFail, health.ReasonPendingMigrations)

		migrate(t, handle)
		after := checker.Check(context.Background())
		if !after.Ready() || after.Status != health.StatusReady {
			t.Fatalf("readiness after migrate = %+v, want ready", after)
		}
		if len(after.Checks) != 2 {
			t.Fatalf("readiness checks = %+v, want database and migrations", after.Checks)
		}
		for _, check := range after.Checks {
			if check.Status != health.CheckOK {
				t.Errorf("check %+v is not ok in a ready report", check)
			}
		}

		// The report is stable JSON with no internal detail.
		data, err := json.Marshal(after)
		if err != nil {
			t.Fatalf("marshal report: %v", err)
		}
		if !json.Valid(data) {
			t.Fatalf("report is not valid JSON: %s", data)
		}
		if strings.Contains(string(data), "sql:") || strings.Contains(string(data), "SELECT") {
			t.Errorf("report leaks internal detail: %s", data)
		}
	})
}

// TestReadinessNotReadyWhenDatabaseUnavailable proves readiness fails closed
// when the database is gone, and that the migration status check is
// short-circuited: without connectivity it cannot answer, so the report
// carries only the connectivity failure.
func TestReadinessNotReadyWhenDatabaseUnavailable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		migrate(t, handle)
		if err := handle.Close(); err != nil {
			t.Fatalf("close handle: %v", err)
		}
		report := health.NewDatabaseChecker(handle, handle.Backend).Check(context.Background())
		if report.Ready() {
			t.Fatalf("readiness with a closed database = %+v, want not_ready", report)
		}
		requireCheck(t, report, health.CheckDatabase, health.CheckFail, health.ReasonUnreachable)
		if len(report.Checks) != 1 {
			t.Errorf("short-circuited report = %+v, want exactly the connectivity failure", report.Checks)
		}
		for _, check := range report.Checks {
			if check.Name == health.CheckMigrations {
				t.Errorf("migration status check ran without connectivity: %+v", check)
			}
		}
	})
}

// TestReadinessStatusUnknownWhenHistoryUnreadable proves the status_unknown
// reason: connectivity is fine but the migration history cannot be read, so
// readiness fails closed instead of guessing.
func TestReadinessStatusUnknownWhenHistoryUnreadable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		migrate(t, handle)
		// Corrupt one history row so the status query fails while ping
		// still succeeds.
		if _, err := handle.DB.ExecContext(context.Background(),
			"UPDATE "+migrations.HistoryTable+" SET applied_at = 'not-a-timestamp' WHERE version = 1"); err != nil {
			t.Fatalf("corrupt history row: %v", err)
		}
		report := health.NewDatabaseChecker(handle, handle.Backend).Check(context.Background())
		if report.Ready() {
			t.Fatalf("readiness with unreadable history = %+v, want not_ready", report)
		}
		requireCheck(t, report, health.CheckDatabase, health.CheckOK, "")
		requireCheck(t, report, health.CheckMigrations, health.CheckFail, health.ReasonStatusUnknown)
	})
}

// TestReadinessNotReadyWhenSchemaNewerThanBinary proves a downgrade is never
// ready (OPS-002 restricted downgrade paths).
func TestReadinessNotReadyWhenSchemaNewerThanBinary(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		migrate(t, handle)
		insert := handle.Backend.Rebind(
			"INSERT INTO " + migrations.HistoryTable + " (version, name, applied_at) VALUES (?, ?, ?)")
		if _, err := handle.DB.ExecContext(context.Background(), insert, 88888, "future", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert future history row: %v", err)
		}
		report := health.NewDatabaseChecker(handle, handle.Backend).Check(context.Background())
		if report.Ready() {
			t.Fatalf("readiness with a newer schema = %+v, want not_ready", report)
		}
		requireCheck(t, report, health.CheckMigrations, health.CheckFail, health.ReasonSchemaNewerThanBinary)
	})
}

// TestReadinessPinnedStatusSkipsStatusQuery proves the startup-pinned mode:
// after PinStatus, checks collapse to a connectivity ping and no longer query
// migration status, which is invariant for the process lifetime in the
// single-node v1 topology.
func TestReadinessPinnedStatusSkipsStatusQuery(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		migrate(t, handle)
		status, err := migrations.CheckStatus(context.Background(), handle.DB, handle.Backend)
		if err != nil {
			t.Fatalf("CheckStatus: %v", err)
		}
		if !status.Current() {
			t.Fatalf("status = %+v, want current before pinning", status)
		}

		checker := health.NewDatabaseChecker(handle, handle.Backend)
		checker.PinStatus(status)

		// Remove the history table: an unpinned checker would now report
		// every migration pending, while the pinned checker keeps reporting
		// the status verified at startup.
		if _, err := handle.DB.ExecContext(context.Background(), "DROP TABLE "+migrations.HistoryTable); err != nil {
			t.Fatalf("drop history table: %v", err)
		}
		pinned := checker.Check(context.Background())
		if !pinned.Ready() {
			t.Fatalf("pinned readiness = %+v, want ready (status verified at startup)", pinned)
		}
		requireCheck(t, pinned, health.CheckDatabase, health.CheckOK, "")
		requireCheck(t, pinned, health.CheckMigrations, health.CheckOK, "")

		unpinned := health.NewDatabaseChecker(handle, handle.Backend).Check(context.Background())
		if unpinned.Ready() {
			t.Fatalf("unpinned readiness with dropped history = %+v, want not_ready", unpinned)
		}
		requireCheck(t, unpinned, health.CheckMigrations, health.CheckFail, health.ReasonPendingMigrations)
	})
}

// TestReadinessLogsTransitionsOnly proves failed probes do not produce a log
// line per evaluation: repeated identical failures log once, and a recovery
// logs once at INFO level.
func TestReadinessLogsTransitionsOnly(t *testing.T) {
	t.Parallel()
	handle := openSQLite(t)
	var logs bytes.Buffer
	checker := health.NewDatabaseChecker(handle, contract.BackendSQLite)
	checker.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	checker.Check(context.Background()) // pending migrations: first failure logs once
	checker.Check(context.Background()) // identical failure: no new line
	checker.Check(context.Background()) // identical failure: no new line
	if lines := strings.Count(logs.String(), "\n"); lines != 1 {
		t.Fatalf("repeated identical failures produced %d log lines, want 1:\n%s", lines, logs.String())
	}
	if !strings.Contains(logs.String(), "reason=pending_migrations") {
		t.Fatalf("failure log missing reason: %s", logs.String())
	}

	migrate(t, handle)
	checker.Check(context.Background()) // recovery: one INFO line
	checker.Check(context.Background()) // steady ready: no new line
	logs2 := logs.String()
	if lines := strings.Count(logs2, "\n"); lines != 2 {
		t.Fatalf("recovery produced %d total log lines, want 2:\n%s", lines, logs2)
	}
	if !strings.Contains(logs2, "level=INFO") || !strings.Contains(logs2, "recovered") {
		t.Fatalf("recovery log missing: %s", logs2)
	}
}

// TestReadinessNilHandle proves a misconfigured checker fails closed with a
// stable reason instead of panicking.
func TestReadinessNilHandle(t *testing.T) {
	t.Parallel()
	report := health.NewDatabaseChecker(nil, contract.BackendSQLite).Check(context.Background())
	if report.Ready() {
		t.Fatalf("readiness with nil handle = %+v, want not_ready", report)
	}
	for _, name := range []string{health.CheckDatabase, health.CheckMigrations} {
		requireCheck(t, report, name, health.CheckFail, health.ReasonNotConfigured)
	}
	var nilChecker *health.DatabaseChecker
	if report := nilChecker.Check(context.Background()); report.Ready() {
		t.Errorf("readiness with nil checker = %+v, want not_ready", report)
	}
}

// hungDriver is a database/sql driver whose connections block in Ping until
// the context is done, simulating a database that accepts connections but
// never answers. It exists to regression-test the readiness timeout bound:
// without context.WithTimeout in Check, this ping would block forever.
type hungDriver struct{}

func (d *hungDriver) Open(name string) (driver.Conn, error) { return &hungConn{}, nil }

type hungConn struct{}

func (c *hungConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}
func (c *hungConn) Close() error              { return nil }
func (c *hungConn) Begin() (driver.Tx, error) { return nil, errors.New("not supported") }

func (c *hungConn) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

const hungDriverName = "i18n-health-hung-driver"

var hungDriverOnce sync.Once

// TestReadinessTimeoutBoundsHungDatabase is the permanent regression test for
// the readiness timeout bound (round-1 finding F1): a refactor that deletes
// context.WithTimeout from Check must fail here instead of passing silently.
// The hung ping only returns when its context is done, so the elapsed time
// proves the bound — not some early error path — stopped the probe, and the
// 7-second ceiling turns a missing bound into a fast failure instead of a
// hung test binary.
func TestReadinessTimeoutBoundsHungDatabase(t *testing.T) {
	hungDriverOnce.Do(func() { sql.Register(hungDriverName, &hungDriver{}) })
	db, err := sql.Open(hungDriverName, "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	handle := contract.NewHandle(db, contract.BackendSQLite, "", nil)
	defer func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close handle: %v", err)
		}
	}()
	checker := health.NewDatabaseChecker(handle, contract.BackendSQLite)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // unblocks the hung ping if the bound is ever removed

	start := time.Now()
	done := make(chan health.Report, 1)
	go func() { done <- checker.Check(ctx) }()

	var report health.Report
	select {
	case report = <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("Check did not return within 7s: the readiness timeout bound is missing")
	}
	elapsed := time.Since(start)

	if elapsed < health.ReadinessTimeout {
		t.Errorf("Check returned after %s, before the %s bound fired; something other than the timeout stopped the hung ping", elapsed, health.ReadinessTimeout)
	}
	if elapsed >= 7*time.Second {
		t.Errorf("Check took %s, want well under the 7s ceiling", elapsed)
	}
	if report.Ready() {
		t.Fatalf("report = %+v, want not_ready", report)
	}
	// The connectivity failure short-circuits the migration status check:
	// exactly one check, and it is the database failure.
	if len(report.Checks) != 1 {
		t.Fatalf("report checks = %+v, want exactly the short-circuited connectivity failure", report.Checks)
	}
	requireCheck(t, report, health.CheckDatabase, health.CheckFail, health.ReasonUnreachable)
}

// TestPinStatusDeepCopiesCallerSlices proves PinStatus does not share slice
// backing arrays with the caller: mutating the caller's status after pinning
// must not change what the checker reports or logs.
func TestPinStatusDeepCopiesCallerSlices(t *testing.T) {
	handle := openSQLite(t)
	migrate(t, handle)
	status, err := migrations.CheckStatus(context.Background(), handle.DB, contract.BackendSQLite)
	if err != nil {
		t.Fatalf("CheckStatus: %v", err)
	}
	pending := status
	pending.PendingCount = 1
	pending.PendingVersions = []int64{99}

	var logs bytes.Buffer
	checker := health.NewDatabaseChecker(handle, contract.BackendSQLite)
	checker.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	checker.PinStatus(pending)

	// Mutate the caller's copies after pinning.
	pending.PendingVersions[0] = 12345
	pending.PendingCount = 0

	report := checker.Check(context.Background())
	requireCheck(t, report, health.CheckMigrations, health.CheckFail, health.ReasonPendingMigrations)
	if !strings.Contains(logs.String(), "[99]") {
		t.Errorf("log does not show the pinned versions: %s", logs.String())
	}
	if strings.Contains(logs.String(), "12345") {
		t.Errorf("log shows the caller-mutated version; PinStatus shares slice backing arrays: %s", logs.String())
	}
}
