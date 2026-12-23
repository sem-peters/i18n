package conformance

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/secrets"
)

// p2_004Fixture bundles the full P2-004 stack over one leg database: the real
// P1-003 identity directory, the P1-006/P2-002 domain stores, the P2-004
// APIKeyStore, the P2-001 authorization engine wired through the P2-004
// unified subject grant reader (users + API keys), the shared API-008
// idempotency primitive, the durable P1-005 audit appender with its access
// bridge, and the P2-004 APIKeyService under test. The API-key HMAC key is
// provisioned through the real internal/secrets durable store under
// secrets.NameAPIKeyHash, exactly as the production composition root wires
// it. Constructing the stack here (rather than through cmd/server) keeps the
// conformance package free of composition-root imports while exercising the
// same wiring.
type p2_004Fixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	roles        *domain.RoleStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	idem         *idempotency.Service
	secrets      *secrets.Store
	appender     *audit.Appender
	auditKeyID   string
	keySource    audit.KeyMaterialSource
	apiKeyHMAC   []byte
	service      *access.APIKeyService
}

// newP2_004Fixture applies the production migrations and builds the P2-004
// stack over the leg database with the leg's manual clock and deterministic
// ULID generator. cached selects the engine's decision-input cache (the
// immediate-revocation and authorization-ordering cases enable it to prove
// invalidation and fail-closed replay behavior).
func newP2_004Fixture(t *testing.T, ctx *Context, cached bool) *p2_004Fixture {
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

	// Durable secret material, exactly as the production composition root
	// wires it: the audit chain key and the API-key HMAC key both live in the
	// internal/secrets store.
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
	if _, err := secretStore.LoadOrCreate(bg, secrets.NameAPIKeyHash, 32); err != nil {
		t.Fatalf("provision api-key HMAC key material: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
	}
	apiKeys := domain.NewAPIKeyStore(ctx.DB, ctx.Backend, apiKeyHMAC, storeOptions...)

	engineOptions := []authz.EngineOption{authz.WithClock(ctx.Clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)

	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewIdempotencyService: %v", err)
	}
	bridge := audit.NewAccessBridge(appender)

	service, err := access.NewAPIKeyService(access.APIKeyConfig{
		DB:              ctx.DB,
		Backend:         ctx.Backend,
		Engine:          engine,
		Idempotency:     idem,
		Audit:           bridge,
		APIKeyHMACKey:   apiKeyHMAC,
		RotationOverlap: 5 * time.Minute,
		Now:             ctx.Clock.Now,
		NewID:           newID,
		StoreOptions:    storeOptions,
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}
	return &p2_004Fixture{
		users:        users,
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		roles:        roles,
		apiKeys:      apiKeys,
		engine:       engine,
		idem:         idem,
		secrets:      secretStore,
		appender:     appender,
		auditKeyID:   auditKeyID,
		keySource:    keySource,
		apiKeyHMAC:   apiKeyHMAC,
		service:      service,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *p2_004Fixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createApplication creates an application through the real domain store.
func (f *p2_004Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// designateOwner makes one existing user an application owner through the
// real DOM-003 primitive.
func (f *p2_004Fixture) designateOwner(t *testing.T, applicationID, userID string) {
	t.Helper()
	if _, err := f.memberships.DesignateInitialOwner(context.Background(), applicationID, userID); err != nil {
		t.Fatalf("DesignateInitialOwner(%s): %v", userID, err)
	}
}

// grant issues one direct user grant through the real domain store (fixture
// seeding, outside the surface under test).
func (f *p2_004Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
}

// createRole creates one role through the real domain store (fixture seeding).
func (f *p2_004Fixture) createRole(t *testing.T, applicationID, slug, template string) {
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

// newAdmin creates a user holding access.manage on the application (fixture
// seeding) and returns its caller subject.
func (f *p2_004Fixture) newAdmin(t *testing.T, applicationID, email string) authz.Subject {
	t.Helper()
	user := f.createUser(t, email)
	f.grant(t, applicationID, user.ID, domain.ScopeAccessManage)
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

// caller returns the engine subject for a user.
func (f *p2_004Fixture) caller(user identity.User) authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

// apiKeySubject returns the engine subject for an API key.
func (f *p2_004Fixture) apiKeySubject(keyID string) authz.Subject {
	return authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID}
}

// authorize runs one engine decision and fails the test on infrastructure
// errors.
func (f *p2_004Fixture) authorize(t *testing.T, request authz.Request) authz.Decision {
	t.Helper()
	decision, err := f.engine.Authorize(context.Background(), request)
	if err != nil {
		t.Fatalf("Authorize(%s): %v", request.Action, err)
	}
	return decision
}

// createKey creates one API key through the service under test and returns
// the result plus the decoded one-time first response.
func (f *p2_004Fixture) createKey(t *testing.T, ctx *Context, caller authz.Subject, applicationSlug, name string) (idempotency.Result, map[string]any) {
	t.Helper()
	result, err := f.service.CreateAPIKey(context.Background(), caller, applicationSlug, ctx.NextULID().String(), name, "")
	if err != nil {
		t.Fatalf("CreateAPIKey(%s): %v", name, err)
	}
	return result, decodeAPIKeyFirstResponse(t, result.FirstResponse)
}

// decodeAPIKeyFirstResponse decodes the one-time first-response payload.
func decodeAPIKeyFirstResponse(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode first response %q: %v", raw, err)
	}
	return object
}

// decodeAPIKeySummary decodes a stored result summary.
func decodeAPIKeySummary(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode summary %q: %v", raw, err)
	}
	return object
}

// authenticate verifies a raw secret through the real APIKeyStore.
func (f *p2_004Fixture) authenticate(t *testing.T, rawSecret string) (domain.APIKey, error) {
	t.Helper()
	return f.apiKeys.Authenticate(context.Background(), rawSecret)
}

// auditEvents reads every audit event in chain order (reusing the P2-003
// reader shape).
func (f *p2_004Fixture) auditEvents(t *testing.T, ctx *Context) []auditEventRow {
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

// verifyAuditChain recomputes the ADR-0014 hash chain over every stored event.
func (f *p2_004Fixture) verifyAuditChain(t *testing.T, ctx *Context) {
	t.Helper()
	if _, err := audit.Verify(context.Background(), ctx.DB, ctx.Backend, f.keySource); err != nil {
		t.Fatalf("audit chain verification: %v", err)
	}
}
