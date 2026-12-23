package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/api/applicationapi"
	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
)

// p2_013Fixture bundles the full P2-013 stack over one leg database: the
// real P1-003 identity service (users + sessions + login), the
// P1-006/P1-007/P1-008/P1-009 domain stores, the P2-001 authorization engine
// wired through the production adapters, the P2-001 shared idempotency
// primitive, the internal/applications service under mount, the P2-005
// reqscope Authenticator and Enforcer, and the internal/api/applicationapi
// Handler under test.
//
// The HTTP surface is mounted exactly the way ADR-0035 sections 4-5 and 7
// prescribe: the applicationapi Handler's Routes() behind the reqscope
// Authenticator, with the Enforcer's AuthorizeInstance gate called after
// grant-independent request validation. Cookie-authenticated mutations would
// additionally require identity.Handler.RequireCSRF at the production
// composition root (P2-014); the suite exercises the creation surface
// through session cookies (the instance administrator is a user subject —
// API-key subjects never hold instance powers, AUTH-010).
type p2_013Fixture struct {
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
	service      *applications.Service
	audit        *recordingApplicationAudit
	// Durable audit stack (P2-013 round-1 SPEC M1 fix): the P1-005 durable
	// Appender over the secrets-backed key source with the audit package's
	// ApplicationBridge wired into the service's AuditRecorder port, exactly
	// as the production composition root wires the identity bridge.
	appender     *audit.Appender
	bridge       *audit.ApplicationBridge
	keySource    audit.KeyMaterialSource
	appendErrors *p2013AppendErrors
	newID        func() (string, error)
}

// p2013AppendErrors captures the ApplicationBridge's onError failures. The
// AuditRecorder contract has no error return, so the bridge reports mapping
// and append failures here; cases assert both their presence (failures are
// never swallowed) and their absence (clean paths never error).
type p2013AppendErrors struct {
	mu     sync.Mutex
	errors []error
}

func (e *p2013AppendErrors) record(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errors = append(e.errors, err)
}

func (e *p2013AppendErrors) snapshot() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]error(nil), e.errors...)
}

func (e *p2013AppendErrors) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.errors)
}

// recordingApplicationAudit is a recording applications.AuditRecorder used
// to prove the audit contract points fire (the durable AuditAppender bridge
// is wired by the audit package, not here). It is safe for concurrent use.
type recordingApplicationAudit struct {
	mu     sync.Mutex
	events []applications.AuditEvent
}

func (r *recordingApplicationAudit) RecordAudit(_ context.Context, event applications.AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingApplicationAudit) snapshot() []applications.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]applications.AuditEvent(nil), r.events...)
}

func (r *recordingApplicationAudit) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// newP2_013Fixture applies the production migrations and builds the full
// P2-013 stack over the leg database with the leg's manual clock and
// deterministic ULID generator.
func newP2_013Fixture(t *testing.T, ctx *Context) *p2_013Fixture {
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
	// durable store so the Authenticator accepts a real APIKeyStore (the
	// creation endpoint itself is session-cookie-only — API-key subjects
	// never hold instance powers — but the Authenticator requires the port).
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

	// The engine runs WITH the decision cache (ADR-0035 §6 mandates
	// WithCache() plus invalidation wiring for composition roots); the
	// helpers below invalidate after every grant/marker change.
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
	recAudit := &recordingApplicationAudit{}
	// P2-013 round-1 SPEC M1: the durable audit stack. The per-key material
	// source derives the instance_secrets row name from the key_id (the
	// production wiring), the appender runs over the leg storage handle, and
	// the ApplicationBridge adapts it to the service's AuditRecorder port.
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
	// P2-013 R3: warm the key-material cache so direct AppendTx paths
	// (and the pool_exhaustion_no_deadlock case at MaxOpenConns(1)) exercise
	// the warm path, matching the production composition root.
	if err := appender.WarmKeyCache(bg); err != nil {
		t.Fatalf("WarmKeyCache: %v", err)
	}
	appendErrors := &p2013AppendErrors{}
	bridge := audit.NewApplicationBridge(appender, appendErrors.record)
	// Composite recorder: the recording fake proves the contract points fire
	// (existing audit_evidence case); the durable bridge proves durable
	// emission (durable-append cases). Both receive every event.
	compositeAudit := applications.AuditRecorderFunc(func(ctx context.Context, event applications.AuditEvent) {
		recAudit.RecordAudit(ctx, event)
		bridge.RecordAudit(ctx, event)
	})
	// The tx-aware user lookup reads through the given handle (which may be
	// the ambient DoTx transaction) via identity.UserStore.ByIDTx — the
	// P2-013 round-1 PERF MAJOR-1 fix: a pool-backed read inside the DoTx
	// handler deadlocks when the pool is exhausted.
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
	service, err := applications.NewService(applications.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadSuiteCatalog(t),
		UserByIDTx:   userByIDTx,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        compositeAudit,
	})
	if err != nil {
		t.Fatalf("NewService(applications): %v", err)
	}
	return &p2_013Fixture{
		users:        users,
		identity:     identityService,
		hasher:       hasher,
		appStore:     appStore,
		grants:       grants,
		languages:    languages,
		namespaces:   namespaces,
		environments: environments,
		memberships:  memberships,
		apiKeys:      apiKeys,
		engine:       engine,
		idem:         idem,
		service:      service,
		audit:        recAudit,
		appender:     appender,
		bridge:       bridge,
		keySource:    keySource,
		appendErrors: appendErrors,
		newID:        newID,
	}
}

// api builds the mounted HTTP surface for one case: the applicationapi
// Handler's routes behind the reqscope Authenticator (session cookie under
// the given SEC-003 transport mode), with the Enforcer gates the handler
// calls.
func (f *p2_013Fixture) api(t *testing.T, ctx *Context, mode identity.TransportMode) http.Handler {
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
	handler, err := applicationapi.NewHandler(f.service, enforcer,
		applicationapi.WithClock(ctx.Clock.Now),
		applicationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return authenticator.Middleware(handler.Routes())
}

// createUser registers a user with a real password hash through the P1-003
// directory.
func (f *p2_013Fixture) createUser(t *testing.T, email, password string) identity.User {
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
func (f *p2_013Fixture) login(t *testing.T, email, password string) string {
	t.Helper()
	result, err := f.identity.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

// setInstanceAdmin sets or clears the instance-administrator marker directly
// (the same statement the other P2 fixtures use; the marker is identity data,
// and no public mutation path writes it — AUTH-010).
func (f *p2_013Fixture) setInstanceAdmin(t *testing.T, ctx *Context, userID string, marker bool) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(),
		ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance admin marker: %v", err)
	}
	f.engine.InvalidateAll()
}

// grant issues one direct user grant through the real domain store.
func (f *p2_013Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
	f.engine.InvalidateAll()
}

// nextKey returns a fresh deterministic idempotency key.
func (f *p2_013Fixture) nextKey(t *testing.T, ctx *Context) string {
	t.Helper()
	return ctx.NextULID().String()
}

// durableAuditCount returns the number of durable audit events.
func (f *p2_013Fixture) durableAuditCount(t *testing.T, ctx *Context) int {
	t.Helper()
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	return count
}

// readDurableEvent reads back one durable audit event by sequence.
func (f *p2_013Fixture) readDurableEvent(t *testing.T, ctx *Context, sequence int64) audit.StoredEvent {
	t.Helper()
	stored, err := audit.ReadEvent(context.Background(), ctx.Storage, ctx.Backend, sequence)
	if err != nil {
		t.Fatalf("ReadEvent(%d): %v", sequence, err)
	}
	return stored
}

// sessionCookieP2013 returns the loopback session cookie for one raw session
// ID (named distinctly from the request_scopes suite's sessionCookie helper).
func sessionCookieP2013(rawSessionID string) *http.Cookie {
	return &http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID}
}

// createApplicationBody renders the canonical application-creation request
// body for the suite cases.
func createApplicationBody(slug, displayName, sourceLocale string, languages []map[string]any, ownerUserID string, namespaces, environments []map[string]any) string {
	doc := map[string]any{
		"applicationSlug": slug,
		"displayName":     displayName,
		"sourceLocale":    sourceLocale,
		"languages":       languages,
	}
	if ownerUserID != "" {
		doc["initialOwnerUserId"] = ownerUserID
	}
	if namespaces != nil {
		doc["namespaces"] = namespaces
	}
	if environments != nil {
		doc["environments"] = environments
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// minimalCreateBody renders a valid minimal creation body (one language, no
// namespaces, no environments).
func minimalCreateBody(slug string) string {
	return createApplicationBody(slug, "Suite Application", "en",
		[]map[string]any{{"locale": "en", "custom": false}}, "", nil, nil)
}

// fullCreateBody renders a valid fully-specified creation body.
func fullCreateBody(slug, ownerUserID string) string {
	return createApplicationBody(slug, "Suite Application", "de",
		[]map[string]any{
			{"locale": "en", "custom": false},
			{"locale": "de", "custom": false},
		},
		ownerUserID,
		[]map[string]any{
			{"namespaceSlug": "app", "displayName": "Application"},
			{"namespaceSlug": "admin", "displayName": "Administration"},
		},
		[]map[string]any{
			{"environmentSlug": "dev", "displayName": "Development"},
			{"environmentSlug": "prod", "displayName": "Production"},
		})
}
