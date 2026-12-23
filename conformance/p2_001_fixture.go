package conformance

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// p2Fixture bundles the full P2-001 stack over one leg database: the real
// P1-003 identity service, the P1-006 domain stores, the P2-001
// authorization engine (through the production adapters), the shared API-008
// idempotency primitive, and the public logout handler. Constructing the
// stack here (rather than through cmd/server) keeps the conformance package
// free of composition-root imports while exercising the same wiring.
type p2Fixture struct {
	users        *identity.UserStore
	service      *identity.Service
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	engine       *authz.Engine
	idem         *idempotency.Service
	logout       *identity.LogoutHandler
	logoutRoutes http.Handler
	newID        func() (string, error)
}

// p2SuiteSessionConfig mirrors the other suites' short-lifetime session
// config; the manual clock makes the lifetimes cost no wall time.
var p2SuiteSessionConfig = identity.SessionConfig{
	IdleTimeout:         2 * time.Hour,
	AbsoluteTimeout:     24 * time.Hour,
	RotationInterval:    30 * time.Minute,
	CSRFTokenTTL:        time.Hour,
	IdleRefreshInterval: time.Second,
}

// newP2Fixture applies the production migrations and builds the P2-001 stack
// over the leg database with the leg's manual clock and deterministic ULID
// generator. cached selects the engine's decision-input cache (the cache
// invalidation cases enable it).
func newP2Fixture(t *testing.T, ctx *Context, cached bool) *p2Fixture {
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

	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	service, err := identity.NewService(ctx.DB, ctx.Backend, hasher, p2SuiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	engineOptions := []authz.EngineOption{authz.WithClock(ctx.Clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)

	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewIdempotencyService: %v", err)
	}

	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	logout, err := identity.NewLogoutHandler(ctx.DB, ctx.Backend, service, policy, idem,
		identity.WithLogoutHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewLogoutHandler: %v", err)
	}
	return &p2Fixture{
		users:        users,
		service:      service,
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		engine:       engine,
		idem:         idem,
		logout:       logout,
		logoutRoutes: logout.Routes(),
		newID:        newID,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *p2Fixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// setInstanceAdministrator persists the P1-005 marker column directly —
// exactly the column the offline bootstrap writes; enforcement belongs to the
// P2-001 engine under test.
func (f *p2Fixture) setInstanceAdministrator(t *testing.T, ctx *Context, userID string, marker bool) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(),
		ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance-administrator marker: %v", err)
	}
}

// createApplication creates an application through the real domain store.
func (f *p2Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// grant issues one direct grant through the real domain store.
func (f *p2Fixture) grant(t *testing.T, applicationID, userID, scope string) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, domain.Scope(scope)); err != nil {
		t.Fatalf("grant %q: %v", scope, err)
	}
}

// subject returns the engine subject for a user.
func userSubject(user identity.User) authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

// authorize runs one engine decision and fails the test on infrastructure
// errors.
func (f *p2Fixture) authorize(t *testing.T, request authz.Request) authz.Decision {
	t.Helper()
	decision, err := f.engine.Authorize(context.Background(), request)
	if err != nil {
		t.Fatalf("Authorize(%s): %v", request.Action, err)
	}
	return decision
}

// requireAllowed asserts an allow decision.
func requireAllowed(t *testing.T, decision authz.Decision, context string) {
	t.Helper()
	if !decision.Allowed {
		t.Errorf("%s: decision = %+v, want allow", context, decision)
	}
}

// requireDenied asserts a default-deny decision.
func requireDenied(t *testing.T, decision authz.Decision, context string) {
	t.Helper()
	if decision.Allowed {
		t.Errorf("%s: decision = %+v, want default deny", context, decision)
	}
}

// createSessionUser registers a user and opens a session with a CSRF token
// through the real identity service.
func (f *p2Fixture) createSessionUser(t *testing.T, email, password string) (identity.User, string, string) {
	t.Helper()
	ctx := context.Background()
	hash, err := f.service.Hasher().Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := f.service.Users().Create(ctx, email, "Suite User", hash)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	_, rawSessionID, err := f.service.Sessions().Create(ctx, user.ID)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	issue, err := f.service.IssueCSRFToken(ctx, rawSessionID)
	if err != nil {
		t.Fatalf("IssueCSRFToken: %v", err)
	}
	return user, rawSessionID, issue.Token
}
