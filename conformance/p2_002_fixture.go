package conformance

import (
	"context"
	"testing"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// p2_002Fixture bundles the full P2-002 stack over one leg database: the
// real P1-003 identity directory, the P1-006 domain stores, the P2-002 role
// store, the P2-001 authorization engine wired through the P2-002
// role-expanded grant reader, the shared API-008 idempotency primitive, and
// the P2-002 access service under test. Constructing the stack here (rather
// than through cmd/server) keeps the conformance package free of
// composition-root imports while exercising the same wiring.
type p2_002Fixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	roles        *domain.RoleStore
	engine       *authz.Engine
	idem         *idempotency.Service
	access       *access.Service
}

// newP2_002Fixture applies the production migrations and builds the P2-002
// stack over the leg database with the leg's manual clock and deterministic
// ULID generator. cached selects the engine's decision-input cache (the
// immediate-revocation cases enable it to prove the service's invalidation).
func newP2_002Fixture(t *testing.T, ctx *Context, cached bool) *p2_002Fixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	users := identity.NewUserStore(ctx.DB, ctx.Backend,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	lookup := suiteUserDirectory{store: users}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend, storeOptions...)
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, storeOptions...)
	memberships := domain.NewMembershipStore(ctx.DB, ctx.Backend, grants, lookup, storeOptions...)
	roles := domain.NewRoleStore(ctx.DB, ctx.Backend, lookup, storeOptions...)

	engineOptions := []authz.EngineOption{authz.WithClock(ctx.Clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewRoleExpandedGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)

	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewIdempotencyService: %v", err)
	}
	accessService := access.NewService(idem, engine, ctx.Backend, lookup, access.WithClock(ctx.Clock.Now))
	return &p2_002Fixture{
		users:        users,
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		roles:        roles,
		engine:       engine,
		idem:         idem,
		access:       accessService,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *p2_002Fixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createApplication creates an application through the real domain store.
func (f *p2_002Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// applicationID resolves the application's ID through the real store.
func (f *p2_002Fixture) applicationID(t *testing.T, slug string) string {
	t.Helper()
	application, err := f.applications.BySlug(context.Background(), slug)
	if err != nil {
		t.Fatalf("BySlug(%s): %v", slug, err)
	}
	return application.ID
}

// caller returns the access-administration caller subject. Caller
// authorization (access.manage enforcement) belongs to the HTTP layer
// (P2-014) and the delegation safeguards (P2-003); the conformance cases
// exercise the mutation, authorization-effect, and idempotency contracts.
func (f *p2_002Fixture) caller() authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: "suite-admin"}
}

// authorize runs one engine decision and fails the test on infrastructure
// errors.
func (f *p2_002Fixture) authorize(t *testing.T, request authz.Request) authz.Decision {
	t.Helper()
	decision, err := f.engine.Authorize(context.Background(), request)
	if err != nil {
		t.Fatalf("Authorize(%s): %v", request.Action, err)
	}
	return decision
}
