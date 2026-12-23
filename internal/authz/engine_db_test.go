package authz_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations (ARC-003). Test-file imports of adapters are
// excluded from the production import graph by the architecture tests.
func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: dsn})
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

// dbFixture bundles the real P1-003/P1-006 stores and the engine wired
// through the production adapters.
type dbFixture struct {
	handle       *contract.Handle
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	engine       *authz.Engine
	clock        *testutil.ManualClock
}

// identityUserDirectory adapts the real user directory to the domain's
// identity-agnostic existing-user lookup port (the same adapter shape the
// domain tests use).
type identityUserDirectory struct{ store *identity.UserStore }

func (a identityUserDirectory) ExistingUserByID(ctx context.Context, id string) (domain.ExistingUser, error) {
	user, err := a.store.ByID(ctx, id)
	if err != nil {
		return domain.ExistingUser{}, domain.ErrUserNotFound
	}
	return domain.ExistingUser{ID: user.ID}, nil
}

func newDBFixture(t *testing.T, handle *contract.Handle, cached bool) *dbFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	options := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, options...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, options...)
	engineOptions := []authz.EngineOption{authz.WithClock(clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)
	return &dbFixture{
		handle: handle, users: users, applications: applications, grants: grants,
		engine: engine, clock: clock,
	}
}

// createUser registers a user directly through the real directory. The
// password hash is a fixed dummy PHC string: these tests never authenticate.
func (f *dbFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// setMarker persists the P1-005 instance-administrator marker directly,
// exactly the column bootstrap writes; enforcement belongs to this engine.
func (f *dbFixture) setMarker(t *testing.T, userID string, marker bool) {
	t.Helper()
	if _, err := f.handle.DB.ExecContext(context.Background(),
		f.handle.Backend.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set marker: %v", err)
	}
}

func (f *dbFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// TestEngineDBMarkerEnforcement_AUTH010 proves end-to-end on both backends
// that the engine enforces the P1-005 instance-administrator marker read
// through the real user directory: marker false denies instance actions,
// marker true allows them, and the change takes effect after invalidation.
func TestEngineDBMarkerEnforcement_AUTH010(t *testing.T) {
	t.Parallel()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newDBFixture(t, handle, true)
			ctx := context.Background()
			admin := fixture.createUser(t, "admin@example.test")
			application := fixture.createApplication(t, "acme")

			subject := authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}
			createRequest := authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true}

			// Marker absent (P1-005 persists false by default): denied.
			decision, err := fixture.engine.Authorize(ctx, createRequest)
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if decision.Allowed {
				t.Fatal("user without the marker must not create applications")
			}
			// The marker persisted as identity data (the P1-005 column) is
			// enforced by P2-001: flip it and invalidate.
			fixture.setMarker(t, admin.ID, true)
			fixture.engine.InvalidateSubject(subject)
			decision, err = fixture.engine.Authorize(ctx, createRequest)
			if err != nil || !decision.Allowed || decision.Reason != "instance_administrator" {
				t.Errorf("marker enforcement: %+v, %v; want instance_administrator allow", decision, err)
			}
			// Full application access with zero grants (AUTH-010 support and
			// recovery access).
			decision, err = fixture.engine.Authorize(ctx, authz.Request{
				Subject: subject, Action: authz.ActionAccessManage, ApplicationID: application.ID,
			})
			if err != nil || !decision.Allowed {
				t.Errorf("instance administrator application access: %+v, %v", decision, err)
			}
			// Marker revocation takes effect after invalidation.
			fixture.setMarker(t, admin.ID, false)
			fixture.engine.InvalidateSubject(subject)
			decision, err = fixture.engine.Authorize(ctx, createRequest)
			if err != nil || decision.Allowed {
				t.Errorf("revoked marker must deny: %+v, %v", decision, err)
			}
		})
	}
}

// TestEngineDBGrantRevocation_AUTH002 proves end-to-end on both backends
// that grant rows written through the real P1-006 store drive engine
// decisions and that revocation plus cache invalidation flips the decision
// immediately (AUTH-002 cache invalidation).
func TestEngineDBGrantRevocation_AUTH002(t *testing.T) {
	t.Parallel()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newDBFixture(t, handle, true)
			ctx := context.Background()
			user := fixture.createUser(t, "user@example.test")
			application := fixture.createApplication(t, "acme")
			subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}

			// A namespace-scoped grant written through the real store.
			if _, err := fixture.grants.Grant(ctx, application.ID, user.ID, domain.Scope("ns:prod:backend:content.read")); err != nil {
				t.Fatalf("Grant: %v", err)
			}
			readRequest := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
			decision, err := fixture.engine.Authorize(ctx, readRequest)
			if err != nil || !decision.Allowed {
				t.Fatalf("grant decision: %+v, %v", decision, err)
			}
			// The same grant does not cover another namespace (fail closed).
			otherRequest := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "frontend"}
			decision, err = fixture.engine.Authorize(ctx, otherRequest)
			if err != nil || decision.Allowed {
				t.Errorf("cross-namespace must deny: %+v, %v", decision, err)
			}
			// Revoke through the real store and invalidate: immediate effect.
			if err := fixture.grants.Revoke(ctx, application.ID, user.ID, domain.Scope("ns:prod:backend:content.read")); err != nil {
				t.Fatalf("Revoke: %v", err)
			}
			fixture.engine.InvalidateSubject(subject)
			decision, err = fixture.engine.Authorize(ctx, readRequest)
			if err != nil || decision.Allowed {
				t.Errorf("revoked grant must deny after invalidation: %+v, %v", decision, err)
			}
		})
	}
}

// TestEngineDBInitialOwnerFullGrants_AUTH010 proves the P1-006 initial-Owner
// full-grant set (DOM-003) satisfies every application-scope matrix row
// through the real engine, while conferring no instance powers (AUTH-010).
func TestEngineDBInitialOwnerFullGrants_AUTH010(t *testing.T) {
	t.Parallel()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newDBFixture(t, handle, false)
			ctx := context.Background()
			owner := fixture.createUser(t, "owner@example.test")
			application := fixture.createApplication(t, "acme")
			memberships := domain.NewMembershipStore(handle.DB, handle.Backend, fixture.grants, identityUserDirectory{store: fixture.users},
				domain.WithClock(fixture.clock.Now))
			if _, err := memberships.DesignateInitialOwner(ctx, application.ID, owner.ID); err != nil {
				t.Fatalf("DesignateInitialOwner: %v", err)
			}
			subject := authz.Subject{Kind: authz.SubjectUser, ID: owner.ID}
			for _, request := range []authz.Request{
				{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
				{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"},
				{Subject: subject, Action: authz.ActionAutoTranslate, ApplicationID: application.ID, Environment: "prod", Namespaces: []string{"backend"}},
				{Subject: subject, Action: authz.ActionDiff, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
				{Subject: subject, Action: authz.ActionEnvironmentCopy, ApplicationID: application.ID, Environment: "prod", SourceEnvironment: "staging"},
				{Subject: subject, Action: authz.ActionExactReplace, ApplicationID: application.ID, Environment: "prod"},
				{Subject: subject, Action: authz.ActionStructureManage, ApplicationID: application.ID},
				{Subject: subject, Action: authz.ActionApplicationManage, ApplicationID: application.ID},
				{Subject: subject, Action: authz.ActionAccessManage, ApplicationID: application.ID},
				{Subject: subject, Action: authz.ActionAuditRead, ApplicationID: application.ID},
			} {
				decision, err := fixture.engine.Authorize(ctx, request)
				if err != nil || !decision.Allowed {
					t.Errorf("initial Owner action %s: %+v, %v; want allow", request.Action, decision, err)
				}
			}
			// The initial Owner receives full APPLICATION grants but NO
			// instance grants (AUTH-010).
			decision, err := fixture.engine.Authorize(ctx, authz.Request{Subject: subject, Action: authz.ActionCreateApplication, Instance: true})
			if err != nil || decision.Allowed {
				t.Errorf("initial Owner must not create applications: %+v, %v", decision, err)
			}
		})
	}
}
