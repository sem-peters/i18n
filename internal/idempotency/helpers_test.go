package idempotency

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so the idempotency tests exercise the real
// schema on both backends (ARC-003). Test-file imports of adapters and
// harness packages are excluded from the production import graph by the
// architecture tests.
func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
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
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// forEachBackend runs the test body against SQLite always and PostgreSQL
// when a DSN is configured.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			body(t, handle)
		})
	}
}

// newManualClock returns a manual clock starting at a fixed instant.
func newManualClock() *testutil.ManualClock {
	return testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
}

// testFixture bundles the service, store, clock, and a deterministic ULID
// generator over one leg database.
type testFixture struct {
	handle  *contract.Handle
	service *Service
	store   *Store
	clock   *testutil.ManualClock
	ulids   *testutil.DeterministicULIDGenerator
}

// newTestFixture builds the service over the leg database with the manual
// clock driving both expiry decisions and the single-flight wait timer.
func newTestFixture(t *testing.T, handle *contract.Handle) *testFixture {
	t.Helper()
	clock := newManualClock()
	service, err := NewService(handle.DB, handle.Backend, DefaultPolicy(),
		WithServiceClock(clock.Now), WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &testFixture{
		handle:  handle,
		service: service,
		store:   service.Store(),
		clock:   clock,
		ulids:   testutil.NewDeterministicULIDGenerator(clock, 1),
	}
}

// nextKey returns the next deterministic canonical ULID key text.
func (f *testFixture) nextKey(t *testing.T) string {
	t.Helper()
	key, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

// testScope returns a valid user scope for the fixture operation.
func testScope(subject, operation, applicationScope string) Scope {
	return Scope{Subject: subject, Operation: operation, ApplicationScope: applicationScope}
}

// testPayloadHash returns a valid-shaped payload hash for tests that do not
// exercise envelope hashing itself.
func testPayloadHash(seed string) string {
	return canonical.SHA256([]byte(seed))
}

// okOutcome returns a minimal valid success outcome.
func okOutcome(resourceID string) Outcome {
	return Outcome{
		Status:  200,
		Summary: []byte(`{"resourceId":"` + resourceID + `","resourceType":"fixture","state":"done"}`),
	}
}

// countRecords returns the number of durable idempotency records.
func (f *testFixture) countRecords(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM idempotency_records").Scan(&count); err != nil {
		t.Fatalf("count records: %v", err)
	}
	return count
}
