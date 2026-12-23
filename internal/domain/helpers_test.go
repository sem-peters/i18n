package domain

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so domain tests exercise the real schema on both
// backends (ARC-003). Test-file imports of adapters and harness packages are
// excluded from the production import graph by the architecture tests.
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

// newTestStores builds the three stores over one handle with a shared manual
// clock and deterministic ID generator, plus the identity-agnostic user
// lookup port adapted over the real P1-003 user directory.
func newTestStores(t *testing.T, handle *contract.Handle) (*ApplicationStore, *GrantStore, *MembershipStore, *identity.UserStore, *testutil.ManualClock) {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}

	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	grants := NewGrantStore(handle.DB, handle.Backend, lookup, options...)
	memberships := NewMembershipStore(handle.DB, handle.Backend, grants, lookup, options...)
	return applications, grants, memberships, users, clock
}

// identityUserDirectory adapts the real P1-003 user directory to the
// identity-agnostic ExistingUserLookup port. The adapter lives outside the
// domain package (composition-root/test scope) so the domain package never
// imports the identity package; it maps the directory's sentinel to the
// domain sentinel and returns identity data only.
type identityUserDirectory struct {
	store *identity.UserStore
}

// ExistingUserByID implements ExistingUserLookup over identity.UserStore.ByID.
func (a identityUserDirectory) ExistingUserByID(ctx context.Context, id string) (ExistingUser, error) {
	user, err := a.store.ByID(ctx, id)
	if errors.Is(err, identity.ErrUserNotFound) {
		return ExistingUser{}, ErrUserNotFound
	}
	if err != nil {
		return ExistingUser{}, err
	}
	return ExistingUser{ID: user.ID}, nil
}

// createTestUser registers a user directly through the real P1-003 directory
// (bootstrap is P1-005 scope; the tests need existing users to designate).
// The password hash is a fixed dummy PHC string: these tests never
// authenticate, and UserStore.Create only requires a non-empty hash.
func createTestUser(t *testing.T, users *identity.UserStore, email string) identity.User {
	t.Helper()
	user, err := users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createTestApplication creates an application through the store.
func createTestApplication(t *testing.T, applications *ApplicationStore, slug string) Application {
	t.Helper()
	application, err := applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// countRows returns the row count of one table.
func countRows(t *testing.T, handle *contract.Handle, table string) int {
	t.Helper()
	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count rows in %s: %v", table, err)
	}
	return count
}
