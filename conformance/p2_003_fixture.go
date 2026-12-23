package conformance

import (
	"context"
	"testing"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/secrets"
)

// p2_003Fixture bundles the full P2-003 stack over one leg database: the
// real P1-003 identity directory, the P1-006/P2-002 domain stores, the
// P2-001 authorization engine wired through the P2-002 role-expanded grant
// reader, the shared API-008 idempotency primitive, the durable P1-005 audit
// appender with its P2-003 access bridge, and the P2-003 DelegationService
// under test. Constructing the stack here (rather than through cmd/server)
// keeps the conformance package free of composition-root imports while
// exercising the same wiring.
type p2_003Fixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	roles        *domain.RoleStore
	engine       *authz.Engine
	idem         *idempotency.Service
	secrets      *secrets.Store
	appender     *audit.Appender
	auditKeyID   string
	keySource    audit.KeyMaterialSource
	delegation   *access.DelegationService
}

// newP2_003Fixture applies the production migrations and builds the P2-003
// stack over the leg database with the leg's manual clock and deterministic
// ULID generator. cached selects the engine's decision-input cache (the
// immediate-revocation and authorization-ordering cases enable it to prove
// invalidation and fail-closed replay behavior).
func newP2_003Fixture(t *testing.T, ctx *Context, cached bool) *p2_003Fixture {
	t.Helper()
	migrateProduction(t, ctx)
	bg := context.Background()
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

	// Durable audit wiring, exactly as the production composition root and
	// the P1-005 bootstrap fixture wire it: the HMAC key material lives in
	// the durable secrets store under the per-key name, and the appender
	// registers the genesis key metadata row.
	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend,
		secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewSecretsStore: %v", err)
	}
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(ctx.Storage, ctx.Backend, keySource,
		audit.WithClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	auditKeyID, err := appender.EnsureActiveKey(bg)
	if err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, audit.KeySecretName(auditKeyID), 32); err != nil {
		t.Fatalf("provision audit key material: %v", err)
	}
	// P2-013 R3: warm the key-material cache at fixture construction,
	// matching the production composition root startup sequence.
	if err := appender.WarmKeyCache(bg); err != nil {
		t.Fatalf("WarmKeyCache: %v", err)
	}
	bridge := audit.NewAccessBridge(appender)

	delegation, err := access.NewDelegationService(access.DelegationConfig{
		DB:           ctx.DB,
		Backend:      ctx.Backend,
		Users:        lookup,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        bridge,
		StoreOptions: storeOptions,
	})
	if err != nil {
		t.Fatalf("NewDelegationService: %v", err)
	}
	return &p2_003Fixture{
		users:        users,
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		roles:        roles,
		engine:       engine,
		idem:         idem,
		secrets:      secretStore,
		appender:     appender,
		auditKeyID:   auditKeyID,
		keySource:    keySource,
		delegation:   delegation,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *p2_003Fixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createApplication creates an application through the real domain store.
func (f *p2_003Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// designateOwner makes one existing user an application owner through the
// real DOM-003 primitive: the membership plus the complete
// FullApplicationGrantScopes set in one transaction.
func (f *p2_003Fixture) designateOwner(t *testing.T, applicationID, userID string) {
	t.Helper()
	if _, err := f.memberships.DesignateInitialOwner(context.Background(), applicationID, userID); err != nil {
		t.Fatalf("DesignateInitialOwner(%s): %v", userID, err)
	}
}

// grant issues one direct grant through the real domain store (fixture
// seeding, outside the delegation surface under test).
func (f *p2_003Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
}

// createRole creates one role through the real domain store (fixture
// seeding). An empty template creates an empty role.
func (f *p2_003Fixture) createRole(t *testing.T, applicationID, slug, template string) {
	t.Helper()
	var err error
	if template == "" {
		_, err = f.roles.Create(context.Background(), applicationID, slug, slug)
	} else {
		parsed, perr := domain.ParseRoleTemplate(template)
		if perr != nil {
			t.Fatalf("ParseRoleTemplate(%s): %v", template, perr)
		}
		_, err = f.roles.CreateFromTemplate(context.Background(), applicationID, slug, slug, parsed)
	}
	if err != nil {
		t.Fatalf("create role %s: %v", slug, err)
	}
}

// assignRole assigns one role through the real domain store (fixture
// seeding).
func (f *p2_003Fixture) assignRole(t *testing.T, applicationID, userID, roleSlug string) {
	t.Helper()
	if _, err := f.roles.Assign(context.Background(), applicationID, userID, roleSlug); err != nil {
		t.Fatalf("assign role %s to %s: %v", roleSlug, userID, err)
	}
}

// setInstanceAdministrator persists the P1-005 marker column directly —
// exactly the column the offline bootstrap writes; enforcement belongs to
// the P2-001 engine.
func (f *p2_003Fixture) setInstanceAdministrator(t *testing.T, ctx *Context, userID string, marker bool) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(),
		ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance-administrator marker: %v", err)
	}
}

// instanceAdministratorMarker reads the P1-005 marker column back.
func (f *p2_003Fixture) instanceAdministratorMarker(t *testing.T, ctx *Context, userID string) bool {
	t.Helper()
	var marker bool
	if err := ctx.DB.QueryRowContext(context.Background(),
		ctx.Rebind("SELECT is_instance_administrator FROM users WHERE id = ?"), userID).Scan(&marker); err != nil {
		t.Fatalf("read instance-administrator marker: %v", err)
	}
	return marker
}

// caller returns the engine subject for a user.
func (f *p2_003Fixture) caller(user identity.User) authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

// authorize runs one engine decision and fails the test on infrastructure
// errors.
func (f *p2_003Fixture) authorize(t *testing.T, request authz.Request) authz.Decision {
	t.Helper()
	decision, err := f.engine.Authorize(context.Background(), request)
	if err != nil {
		t.Fatalf("Authorize(%s): %v", request.Action, err)
	}
	return decision
}

// auditEventRow is one audit_events row as the delegation suite reads it
// back for evidence.
type auditEventRow struct {
	Sequence       int64
	ActorType      string
	ActorID        string
	ScopeType      string
	ScopeID        string
	Action         string
	IdempotencyKey string
	ChangeCounts   string
}

// auditEvents reads every audit event in chain order.
func (f *p2_003Fixture) auditEvents(t *testing.T, ctx *Context) []auditEventRow {
	t.Helper()
	rows, err := ctx.DB.QueryContext(context.Background(), ctx.Rebind(
		`SELECT sequence, actor_type, actor_id, scope_type, COALESCE(scope_id, ''), action,
		        COALESCE(idempotency_key, ''), change_counts
		 FROM audit_events ORDER BY sequence ASC`))
	if err != nil {
		t.Fatalf("read audit events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var events []auditEventRow
	for rows.Next() {
		var event auditEventRow
		if err := rows.Scan(&event.Sequence, &event.ActorType, &event.ActorID, &event.ScopeType, &event.ScopeID, &event.Action, &event.IdempotencyKey, &event.ChangeCounts); err != nil {
			t.Fatalf("scan audit event: %v", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read audit events: %v", err)
	}
	return events
}

// verifyAuditChain recomputes the ADR-0014 hash chain over every stored
// event and fails the test on any divergence.
func (f *p2_003Fixture) verifyAuditChain(t *testing.T, ctx *Context) {
	t.Helper()
	if _, err := audit.Verify(context.Background(), ctx.DB, ctx.Backend, f.keySource); err != nil {
		t.Fatalf("audit chain verification: %v", err)
	}
}
