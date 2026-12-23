package conformance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/translations"
)

// p2_009Fixture bundles the full P2-009 stack over one leg database: the real
// P1-003 identity service (users + sessions + login), the P1-006/P1-007/
// P1-008/P1-009 domain stores, the P2-004 APIKeyStore with its durable HMAC
// key provisioned through the real internal/secrets store, the P2-001
// authorization engine wired through the unified subject grant reader (users
// + API keys), the P2-001 shared idempotency primitive, the P2-007/P2-008
// internal/translations service under mount, the P2-005 reqscope Authenticator
// and Enforcer, and the P2-009 internal/api/translationapi Handler under test.
//
// The HTTP surface is mounted exactly the way ADR-0035 sections 4-5 and 7
// prescribe for P2-009: the translationapi Handler's Routes() behind the
// reqscope Authenticator, with the Enforcer gates called in the order
// validate -> resolve -> authorize. Cookie-authenticated mutations would
// additionally require identity.Handler.RequireCSRF at the production
// composition root (P2-014); the suite exercises the mutation surface through
// API-key bearer credentials (which do not use the browser CSRF flow) and
// through session cookies for both read and write paths (P2-009 round-1 tests
// minor 6: the scope-isolation case performs cookie-authenticated PUTs — the
// handler authenticates and authorizes but does not replace CSRF, which remains
// the composition root's obligation).
type p2_009Fixture struct {
	users        *identity.UserStore
	identity     *identity.Service
	hasher       *identity.Hasher
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	idem         *idempotency.Service
	service      *translations.Service
	audit        *recordingAudit
	newID        func() (string, error)
}

// newP2_009Fixture applies the production migrations and builds the full
// P2-009 stack over the leg database with the leg's manual clock and
// deterministic ULID generator.
func newP2_009Fixture(t *testing.T, ctx *Context, snapshotFiles ...*snapshotfile.Manager) *p2_009Fixture {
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
	languages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, storeOptions...)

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
	// durable store, exactly as the production composition root wires it.
	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend, secrets.WithClock(ctx.Clock.Now))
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

	// The unified subject grant reader authorizes both user and API-key
	// subjects, so the same engine serves the session-cookie and bearer
	// credential flows. P2-009 round-1 F5/perf-m1: the engine runs WITH the
	// decision cache (ADR-0035 §6 mandates WithCache() plus invalidation
	// wiring for composition roots); the grant helpers below invalidate after
	// every grant change so mid-case grant updates stay correct.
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
	audit := &recordingAudit{}
	var snapshotManager *snapshotfile.Manager
	if len(snapshotFiles) > 0 {
		snapshotManager = snapshotFiles[0]
	}
	service, err := translations.NewService(translations.Config{
		DB:            ctx.DB,
		Rebind:        ctx.Backend,
		StoreOptions:  storeOptions,
		Applications:  applications,
		Languages:     languages,
		Namespaces:    namespaces,
		Environments:  environments,
		Engine:        engine,
		Idempotency:   idem,
		Audit:         audit,
		SnapshotFiles: snapshotManager,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	return &p2_009Fixture{
		users:        users,
		identity:     identityService,
		hasher:       hasher,
		applications: applications,
		grants:       grants,
		languages:    languages,
		namespaces:   namespaces,
		environments: environments,
		apiKeys:      apiKeys,
		engine:       engine,
		idem:         idem,
		service:      service,
		audit:        audit,
		newID:        newID,
	}
}

// api builds the mounted HTTP surface for one case: the translationapi
// Handler's routes behind the reqscope Authenticator (session cookie + API-key
// bearer under the given SEC-003 transport mode), with the Enforcer gates the
// handler calls. antiEnumeration selects the consistent 404 policy.
func (f *p2_009Fixture) api(t *testing.T, ctx *Context, mode identity.TransportMode, antiEnumeration bool) http.Handler {
	t.Helper()
	return f.apiWithOptions(t, ctx, mode, antiEnumeration)
}

// apiWithOptions is api with additional translationapi.Option values (P3-008:
// the bulk overload suite injects configurable overload controls through the
// same functional-options seam the production composition root uses).
func (f *p2_009Fixture) apiWithOptions(t *testing.T, ctx *Context, mode identity.TransportMode, antiEnumeration bool, extra ...translationapi.Option) http.Handler {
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
	enforcerOptions := []reqscope.EnforcerOption{
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	}
	if antiEnumeration {
		enforcerOptions = append(enforcerOptions, reqscope.WithAntiEnumeration())
	}
	enforcer, err := reqscope.NewEnforcer(f.engine, f.applications, enforcerOptions...)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	options := []translationapi.Option{
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	}
	options = append(options, extra...)
	handler, err := translationapi.NewHandler(f.service, enforcer, options...)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return authenticator.Middleware(handler.Routes())
}

// createUser registers a user with a real password hash through the P1-003
// directory.
func (f *p2_009Fixture) createUser(t *testing.T, email, password string) identity.User {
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
func (f *p2_009Fixture) login(t *testing.T, email, password string) string {
	t.Helper()
	result, err := f.identity.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

// createApplication creates an application through the real domain store.
func (f *p2_009Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// buildStructure adds the standard structure: locales en (default source) and
// de, namespaces app and admin, environments dev and prod.
func (f *p2_009Fixture) buildStructure(t *testing.T, applicationID string) {
	t.Helper()
	bg := context.Background()
	for _, locale := range []string{"en", "de"} {
		if _, err := f.languages.Add(bg, applicationID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := f.namespaces.Add(bg, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := f.environments.Create(bg, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
}

// grant issues one direct user grant through the real domain store.
func (f *p2_009Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
	// ADR-0035 §6 invalidation wiring: the engine runs with its decision cache
	// enabled, so every grant change invalidates (P2-009 round-1 F5).
	f.engine.InvalidateAll()
}

// createAPIKey seeds one API key through the real domain store and returns its
// ID and raw secret.
func (f *p2_009Fixture) createAPIKey(t *testing.T, applicationID, name string) (keyID, rawSecret string) {
	t.Helper()
	key, secret, err := f.apiKeys.Create(context.Background(), applicationID, name, "suite-seed", nil)
	if err != nil {
		t.Fatalf("create api key %s: %v", name, err)
	}
	return key.ID, secret
}

// grantAPIKey issues one direct API-key grant through the real domain store.
func (f *p2_009Fixture) grantAPIKey(t *testing.T, applicationID, keyID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.apiKeys.Grant(context.Background(), applicationID, keyID, scope); err != nil {
		t.Fatalf("grant %q to key %s: %v", scope, keyID, err)
	}
	// ADR-0035 §6 invalidation wiring (P2-009 round-1 F5): see grant.
	f.engine.InvalidateAll()
}

// grantAPIKeyAll issues several direct API-key grants through the real domain
// store.
func (f *p2_009Fixture) grantAPIKeyAll(t *testing.T, applicationID, keyID string, scopes ...domain.Scope) {
	t.Helper()
	for _, scope := range scopes {
		f.grantAPIKey(t, applicationID, keyID, scope)
	}
}

// nextKey returns a fresh deterministic idempotency key.
func (f *p2_009Fixture) nextKey(t *testing.T, ctx *Context) string {
	t.Helper()
	return ctx.NextULID().String()
}

// bearerAuth returns the Authorization header map for one raw API-key secret.
func bearerAuth(rawSecret string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + rawSecret}
}

// withIdempotencyKey returns a header map carrying the Idempotency-Key.
func withIdempotencyKey(key string) map[string]string {
	return map[string]string{"Idempotency-Key": key}
}

// mergeHeaders combines header maps (later maps win on conflicts).
func mergeHeaders(maps ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, m := range maps {
		for key, value := range m {
			merged[key] = value
		}
	}
	return merged
}

// apiErrorDetail mirrors the production errorDetail typing (error-v1 schema
// items: closed {field, reason, message} objects, not bare strings).
type apiErrorDetail struct {
	Field   string `json:"field"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// apiError decodes the contract error envelope from a response.
type apiErrorEnvelope struct {
	SchemaVersion int    `json:"schemaVersion"`
	Kind          string `json:"kind"`
	Error         struct {
		Status            int              `json:"status"`
		Code              string           `json:"code"`
		Message           string           `json:"message"`
		RequestID         string           `json:"requestId"`
		Retryable         bool             `json:"retryable"`
		RetryAfterSeconds int              `json:"retryAfterSeconds"`
		Details           []apiErrorDetail `json:"details"`
	} `json:"error"`
}

// decodeAPIError decodes the structured error envelope from a response.
func decodeAPIError(t *testing.T, recorder *httptest.ResponseRecorder) apiErrorEnvelope {
	t.Helper()
	var envelope apiErrorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", recorder.Body.String(), err)
	}
	return envelope
}

// requireAPIError asserts the exact contract status and code and returns the
// decoded envelope.
func requireAPIError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) apiErrorEnvelope {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	envelope := decodeAPIError(t, recorder)
	if envelope.Kind != "error" {
		t.Fatalf("envelope kind = %q, want \"error\" (body %s)", envelope.Kind, recorder.Body.String())
	}
	if envelope.Error.Status != status || envelope.Error.Code != code {
		t.Fatalf("envelope = status %d code %q, want status %d code %q",
			envelope.Error.Status, envelope.Error.Code, status, code)
	}
	return envelope
}

// decodeCanonical decodes a canonical JSON response body into a generic map.
func decodeCanonical(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode canonical response %q: %v", recorder.Body.String(), err)
	}
	return document
}
