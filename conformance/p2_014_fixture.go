package conformance

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/api/applicationapi"
	"github.com/sempeters/i18n/internal/api/structureapi"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/structure"
	"github.com/sempeters/i18n/internal/translations"
)

// p2_014Fixture bundles the full P2-014 stack over one leg database: the real
// P1-003 identity service (users + sessions + login), the
// P1-006/P1-007/P1-008/P1-009 domain stores, the P2-001 authorization engine
// wired through the production adapters with the ADR-0035 section 6 cache, the
// P2-001 shared idempotency primitive, the translations, applications, and
// structure services under mount, their durable audit bridges over the P1-005
// Appender, the P2-005 reqscope Authenticator and Enforcer, and the three API
// handlers registered on ONE shared /v1 ServeMux — exactly the production
// composition-root mounting (cmd/server/api.go newAPIStack).
//
// Mounting all three packages on one mux is itself under test: the
// application, structure, and translation route templates interleave under
// /v1/applications/ and must coexist without ServeMux conflicts, ranked by
// specificity (P2-014).
type p2_014Fixture struct {
	users        *identity.UserStore
	identity     *identity.Service
	hasher       *identity.Hasher
	appStore     *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	memberships  *domain.MembershipStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	idem         *idempotency.Service

	translationsService *translations.Service
	applicationsService *applications.Service
	structureService    *structure.Service

	// Recording audit fakes prove the contract points fire; the durable
	// bridges prove durable emission. Both receive every event.
	structureAudit    *recordingStructureAudit
	applicationsAudit *recordingApplicationAudit
	appender          *audit.Appender
	structureBridge   *audit.StructureBridge
	applicationBridge *audit.ApplicationBridge
	translationBridge *audit.TranslationBridge

	newID func() (string, error)
}

// recordingStructureAudit is a recording structure.AuditRecorder used to prove
// the audit contract points fire. It is safe for concurrent use.
type recordingStructureAudit struct {
	mu     sync.Mutex
	events []structure.AuditEvent
}

func (r *recordingStructureAudit) RecordAudit(_ context.Context, event structure.AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingStructureAudit) snapshot() []structure.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]structure.AuditEvent(nil), r.events...)
}

func (r *recordingStructureAudit) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// newP2_014Fixture applies the production migrations and builds the full
// P2-014 stack over the leg database with the leg's manual clock and
// deterministic ULID generator.
func newP2_014Fixture(t *testing.T, ctx *Context) *p2_014Fixture {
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
	appStore := domain.NewApplicationStore(ctx.DB, ctx.Backend, storeOptions...)
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, storeOptions...)
	memberships := domain.NewMembershipStore(ctx.DB, ctx.Backend, grants, lookup, storeOptions...)

	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(ctx.DB, ctx.Backend, hasher, p2SuiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(identity): %v", err)
	}

	// The API-key HMAC key is provisioned through the real internal/secrets
	// durable store so the Authenticator accepts a real APIKeyStore.
	secretStore, err := secrets.NewStore(ctx.DB, ctx.Backend, secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewSecretsStore: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, secrets.NameAPIKeyHash, 32); err != nil {
		t.Fatalf("provision api-key HMAC key material: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
	}
	apiKeys := domain.NewAPIKeyStore(ctx.DB, ctx.Backend, apiKeyHMAC, storeOptions...)

	// The engine runs WITH the decision cache (ADR-0035 §6); the helpers below
	// invalidate after every grant/marker change.
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(ctx.Clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}

	// The durable audit stack over the secrets-backed key source, exactly as
	// the production composition root wires it.
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(ctx.Storage, ctx.Backend, keySource,
		audit.WithClock(ctx.Clock.Now))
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
	if err := appender.WarmKeyCache(bg); err != nil {
		t.Fatalf("WarmKeyCache: %v", err)
	}
	structureBridge := audit.NewStructureBridge(appender, func(error) {})
	applicationBridge := audit.NewApplicationBridge(appender, func(error) {})
	translationBridge := audit.NewTranslationBridge(appender, func(audit.AuditFailure) {})
	t.Cleanup(func() { translationBridge.Close() })

	recStructure := &recordingStructureAudit{}
	recApplications := &recordingApplicationAudit{}
	// Composite recorders: the recording fake proves the contract points fire;
	// the durable bridge proves durable emission. The applications composite
	// also invalidates the engine cache (application creation mutates grants).
	structureAudit := structure.AuditRecorderFunc(func(ctx context.Context, event structure.AuditEvent) {
		recStructure.RecordAudit(ctx, event)
		structureBridge.RecordAudit(ctx, event)
	})
	applicationAudit := applications.AuditRecorderFunc(func(ctx context.Context, event applications.AuditEvent) {
		recApplications.RecordAudit(ctx, event)
		applicationBridge.RecordAudit(ctx, event)
		engine.InvalidateAll()
	})

	userByIDTx := func(ctx context.Context, db domain.DBTX, id string) (domain.ExistingUser, error) {
		user, err := users.ByIDTx(ctx, db, id)
		if err != nil {
			if errors.Is(err, identity.ErrUserNotFound) {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{}, err
		}
		return domain.ExistingUser{ID: user.ID}, nil
	}

	translationsService, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: appStore,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        translationBridge,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	applicationsService, err := applications.NewService(applications.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadSuiteCatalog(t),
		UserByIDTx:   userByIDTx,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        applicationAudit,
	})
	if err != nil {
		t.Fatalf("NewService(applications): %v", err)
	}
	structureService, err := structure.NewService(structure.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadSuiteCatalog(t),
		Engine:       engine,
		Idempotency:  idem,
		Audit:        structureAudit,
	})
	if err != nil {
		t.Fatalf("NewService(structure): %v", err)
	}

	return &p2_014Fixture{
		users:               users,
		identity:            identityService,
		hasher:              hasher,
		appStore:            appStore,
		grants:              grants,
		languages:           languages,
		namespaces:          namespaces,
		environments:        environments,
		memberships:         memberships,
		apiKeys:             apiKeys,
		engine:              engine,
		idem:                idem,
		translationsService: translationsService,
		applicationsService: applicationsService,
		structureService:    structureService,
		structureAudit:      recStructure,
		applicationsAudit:   recApplications,
		appender:            appender,
		structureBridge:     structureBridge,
		applicationBridge:   applicationBridge,
		translationBridge:   translationBridge,
		newID:               newID,
	}
}

// api builds the mounted HTTP surface for one case: all three API handlers
// registered on ONE shared /v1 ServeMux behind the reqscope Authenticator —
// the production composition-root mounting (cmd/server/api.go). Cookie-
// authenticated mutations would additionally require
// identity.Handler.RequireCSRF at the production composition root; the suite
// exercises the surface through session cookies and API-key bearer tokens
// without the browser CSRF flow (the same posture the P2-013 suite documents).
func (f *p2_014Fixture) api(t *testing.T, ctx *Context, mode identity.TransportMode) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(f.identity, f.apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(f.engine, f.appStore,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	applicationHandler, err := applicationapi.NewHandler(f.applicationsService, enforcer,
		applicationapi.WithClock(ctx.Clock.Now),
		applicationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(applicationapi): %v", err)
	}
	structureHandler, err := structureapi.NewHandler(f.structureService, enforcer,
		structureapi.WithClock(ctx.Clock.Now),
		structureapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(structureapi): %v", err)
	}
	translationHandler, err := translationapi.NewHandler(f.translationsService, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(translationapi): %v", err)
	}
	// One shared mux — the P2-014 mounting seam. Registration must not panic
	// (the route templates are distinct) and specificity must route each
	// request to the owning package.
	mux := http.NewServeMux()
	applicationHandler.RegisterRoutes(mux)
	structureHandler.RegisterRoutes(mux)
	translationHandler.RegisterRoutes(mux)
	return authenticator.Middleware(mux)
}

// createUser registers a user with a real password hash through the P1-003
// directory.
func (f *p2_014Fixture) createUser(t *testing.T, email, password string) identity.User {
	t.Helper()
	hash, err := f.hasher.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := f.users.Create(context.Background(), email, "Suite User", hash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// login authenticates through the real P1-003 login path and returns the raw
// session ID for the session cookie.
func (f *p2_014Fixture) login(t *testing.T, email, password string) string {
	t.Helper()
	result, err := f.identity.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

// setInstanceAdmin sets or clears the instance-administrator marker directly
// and invalidates the engine cache.
func (f *p2_014Fixture) setInstanceAdmin(t *testing.T, ctx *Context, userID string, marker bool) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(),
		ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance admin marker: %v", err)
	}
	f.engine.InvalidateAll()
}

// grant issues one direct user grant through the real domain store and
// invalidates the engine cache.
func (f *p2_014Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
	f.engine.InvalidateAll()
}

// createApplication builds one application directly through the domain stores
// (setup state for the structure cases, not the endpoint under test): the
// application row, one default-source language, and the owner's full
// application grant set. It invalidates the engine cache afterward.
func (f *p2_014Fixture) createApplication(t *testing.T, ctx *Context, slug, ownerUserID string) domain.Application {
	t.Helper()
	bg := context.Background()
	application, err := f.appStore.Create(bg, slug, "Suite Application "+slug)
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	if _, err := f.languages.Add(bg, application.ID, "en", false); err != nil {
		t.Fatalf("add default language: %v", err)
	}
	for _, scope := range domain.FullApplicationGrantScopes() {
		if _, err := f.grants.Grant(bg, application.ID, ownerUserID, scope); err != nil {
			t.Fatalf("grant %q to owner: %v", scope, err)
		}
	}
	f.engine.InvalidateAll()
	return application
}

// nextKey returns a fresh deterministic idempotency key.
func (f *p2_014Fixture) nextKey(t *testing.T, ctx *Context) string {
	t.Helper()
	return ctx.NextULID().String()
}

// sessionCookieP2014 returns the loopback session cookie for one raw session
// ID (named distinctly from the other suites' session-cookie helpers).
func sessionCookieP2014(rawSessionID string) *http.Cookie {
	return &http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID}
}
