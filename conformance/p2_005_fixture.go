package conformance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
)

// p2_005Fixture bundles the full P2-005 stack over one leg database: the
// real P1-003 identity service (users + sessions + login), the P1-006 domain
// stores, the P2-004 APIKeyStore with its durable HMAC key provisioned
// through the real internal/secrets store, the P2-001 authorization engine
// wired through the P2-004 unified subject grant reader (users + API keys),
// and the P2-005 reqscope Authenticator and Enforcer under test. The demo
// HTTP API mounted per case exercises the middleware exactly the way the
// P2-009/P2-014 handlers will mount it (ADR-0035 sections 4-5 define the
// normative per-route-shape mounting): subject construction from the session
// cookie and the API-key bearer credential, fail-closed direct requests,
// compound diff/copy/auto-translate gates, instance-scoped gates, filtered
// collection listings, and single-resource lookups under the consistent
// anti-enumeration policy.
type p2_005Fixture struct {
	users        *identity.UserStore
	identity     *identity.Service
	hasher       *identity.Hasher
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	cached       bool
	newID        func() (string, error)
}

// newP2_005Fixture applies the production migrations and builds the P2-005
// stack over the leg database with the leg's manual clock and deterministic
// ULID generator. cached selects the engine's decision-input cache, mirroring
// the sibling fixtures (p2_001-p2_004 parameterize cached the same way):
// round-1 F4 requires the suite to run in BOTH variants — the uncached
// variant proves the batched gates cost O(1) input reads, the cached variant
// proves warm-cache invalidation behavior through the middleware. ADR-0035
// section 6 records that production composition roots MUST enable the cache
// and wire invalidation.
func newP2_005Fixture(t *testing.T, ctx *Context, cached bool) *p2_005Fixture {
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
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, storeOptions...)

	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(ctx.DB, ctx.Backend, hasher, p2SuiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// The API-key HMAC key is provisioned through the real internal/secrets
	// durable store, exactly as the production composition root wires it.
	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend,
		secrets.WithClock(ctx.Clock.Now))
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

	engineOptions := []authz.EngineOption{authz.WithClock(ctx.Clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)
	return &p2_005Fixture{
		users:        users,
		identity:     identityService,
		hasher:       hasher,
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		namespaces:   namespaces,
		environments: environments,
		apiKeys:      apiKeys,
		engine:       engine,
		cached:       cached,
		newID:        newID,
	}
}

// createUser registers a user with a real password hash through the P1-003
// directory.
func (f *p2_005Fixture) createUser(t *testing.T, email, password string) identity.User {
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
func (f *p2_005Fixture) login(t *testing.T, email, password string) string {
	t.Helper()
	result, err := f.identity.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

// createApplication creates an application through the real domain store.
func (f *p2_005Fixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// addNamespace seeds one namespace through the real domain store.
func (f *p2_005Fixture) addNamespace(t *testing.T, applicationID, slug string) {
	t.Helper()
	if _, err := f.namespaces.Add(context.Background(), applicationID, slug, slug); err != nil {
		t.Fatalf("add namespace %s: %v", slug, err)
	}
}

// addEnvironment seeds one environment through the real domain store.
func (f *p2_005Fixture) addEnvironment(t *testing.T, applicationID, slug string) {
	t.Helper()
	if _, err := f.environments.Create(context.Background(), applicationID, slug, slug); err != nil {
		t.Fatalf("create environment %s: %v", slug, err)
	}
}

// grant issues one direct user grant through the real domain store (fixture
// seeding, outside the surface under test).
func (f *p2_005Fixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
}

// revokeGrant removes one direct user grant through the real domain store
// (fixture seeding for the cache-invalidation cases).
func (f *p2_005Fixture) revokeGrant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if err := f.grants.Revoke(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("revoke grant %q from %s: %v", scope, userID, err)
	}
}

// createAPIKey seeds one API key through the real domain store and returns
// its ID and raw secret (fixture seeding; the P2-004 service surface is not
// under test here).
func (f *p2_005Fixture) createAPIKey(t *testing.T, applicationID, name string) (keyID, rawSecret string) {
	t.Helper()
	key, secret, err := f.apiKeys.Create(context.Background(), applicationID, name, "suite-seed", nil)
	if err != nil {
		t.Fatalf("create api key %s: %v", name, err)
	}
	return key.ID, secret
}

// grantAPIKey issues one direct API-key grant through the real domain store.
func (f *p2_005Fixture) grantAPIKey(t *testing.T, applicationID, keyID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.apiKeys.Grant(context.Background(), applicationID, keyID, scope); err != nil {
		t.Fatalf("grant %q to key %s: %v", scope, keyID, err)
	}
}

// setInstanceAdministrator sets the P1-005 marker directly (fixture seeding;
// the bootstrap surface that owns the marker is P1-005 scope).
func (f *p2_005Fixture) setInstanceAdministrator(t *testing.T, ctx *Context, userID string) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(), ctx.Rebind(
		"UPDATE users SET is_instance_administrator = ? WHERE id = ?"), true, userID); err != nil {
		t.Fatalf("set instance-administrator marker: %v", err)
	}
}

// demoAPI builds the demo HTTP surface for one case: the reqscope
// Authenticator (session cookie + API-key bearer under the given SEC-003
// transport mode) wrapping a small API that uses the Enforcer gates the way
// P2-009/P2-014 handlers will mount them (ADR-0035 sections 4-5).
func (f *p2_005Fixture) demoAPI(t *testing.T, ctx *Context, mode identity.TransportMode, antiEnumeration bool, authenticatorOptions ...reqscope.AuthenticatorOption) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(f.identity, f.apiKeys, policy,
		append(authenticatorOptions,
			reqscope.WithAuthenticatorClock(ctx.Clock.Now),
			reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
		)...)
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
	api := &requestScopesDemoAPI{
		enforcer:     enforcer,
		applications: f.applications,
		namespaces:   f.namespaces,
		environments: f.environments,
		db:           ctx.DB,
		rebind:       ctx.Rebind,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/applications", api.handleListApplications)
	mux.HandleFunc("GET /v1/applications/{app}/environments", api.handleListEnvironments)
	mux.HandleFunc("GET /v1/applications/{app}/environments/{env}/namespaces", api.handleListNamespaces)
	mux.HandleFunc("GET /v1/applications/{app}/environments/{env}/namespaces/{ns}", api.handleGetNamespace)
	mux.HandleFunc("POST /v1/applications/{app}/direct-read", api.handleDirectRead)
	mux.HandleFunc("POST /v1/applications/{app}/direct-write", api.handleDirectWrite)
	mux.HandleFunc("POST /v1/applications/{app}/diff", api.handleDiff)
	mux.HandleFunc("POST /v1/applications/{app}/copy", api.handleCopy)
	mux.HandleFunc("POST /v1/applications/{app}/auto-translate", api.handleAutoTranslate)
	mux.HandleFunc("GET /v1/applications/{app}/settings", api.handleApplicationSettings)
	mux.HandleFunc("GET /v1/instance/audit", api.handleInstanceAudit)
	return authenticator.Middleware(mux)
}

// requestScopesDemoAPI is the minimal HTTP surface the suite mounts to
// exercise the P2-005 middleware. It is deliberately NOT a product handler:
// it models every AUTH-009 gate shape (direct, compound, instance, list,
// single, application-level) so the suite can prove the middleware behavior
// over real credentials, real grants, and real stores on both backends. The
// mounting order per route follows ADR-0035 section 5.
type requestScopesDemoAPI struct {
	enforcer     *reqscope.Enforcer
	applications *domain.ApplicationStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	db           *sql.DB
	rebind       func(string) string
}

// directRequestBody is the demo direct-request payload: one environment and
// the namespace set the direct fetch or write covers.
type directRequestBody struct {
	Environment string   `json:"environment"`
	Namespaces  []string `json:"namespaces"`
}

// diffRequestBody is the demo diff/copy payload.
type diffRequestBody struct {
	SourceEnvironment string   `json:"sourceEnvironment"`
	TargetEnvironment string   `json:"targetEnvironment"`
	Namespaces        []string `json:"namespaces"`
}

// handleListApplications models a cross-application collection listing
// (GET /v1/applications): one decision per candidate application through
// FilterAuthorizedApplications.
func (a *requestScopesDemoAPI) handleListApplications(w http.ResponseWriter, r *http.Request) {
	applications, err := a.applications.List(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	ids := make([]string, 0, len(applications))
	byID := make(map[string]string, len(applications))
	for _, application := range applications {
		ids = append(ids, application.ID)
		byID[application.ID] = application.Slug
	}
	authorized, ok := a.enforcer.FilterAuthorizedApplications(w, r, ids)
	if !ok {
		return
	}
	slugs := make([]string, 0, len(authorized))
	for _, id := range authorized {
		slugs = append(slugs, byID[id])
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"applications": slugs})
}

// handleListEnvironments models an environment collection listing through
// the generic refs gate (FilterAuthorizedRefs).
func (a *requestScopesDemoAPI) handleListEnvironments(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	environments, err := a.environments.ListForApplication(r.Context(), application.ID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	refs := make([]reqscope.ResourceRef, 0, len(environments))
	for _, environment := range environments {
		refs = append(refs, reqscope.ResourceRef{Environment: environment.Slug})
	}
	authorized, ok := a.enforcer.FilterAuthorizedRefs(w, r, authz.ActionContentRead, application.ID, refs)
	if !ok {
		return
	}
	slugs := make([]string, 0, len(authorized))
	for _, ref := range authorized {
		slugs = append(slugs, ref.Environment)
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"environments": slugs})
}

// handleListNamespaces models a collection listing: the candidate items come
// from the real namespace store and the enforcer filters them to the
// authorized subset (AUTH-009: collection listings contain only authorized
// items; under the anti-enumeration policy a caller with no relationship to
// the application receives the fixed 404 instead — round-1 F1).
func (a *requestScopesDemoAPI) handleListNamespaces(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	slugs, err := a.namespaces.NamespaceSlugs(r.Context(), application.ID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	authorized, ok := a.enforcer.FilterAuthorized(w, r, authz.ActionContentRead, application.ID, r.PathValue("env"), slugs.Slugs())
	if !ok {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"namespaces": authorized})
}

// handleGetNamespace models a single-resource lookup: the authorization gate
// runs BEFORE any existence check, and a post-gate existence miss uses the
// same fixed 404 envelope, so "absent" and "present but not granted" stay
// indistinguishable under the anti-enumeration policy.
func (a *requestScopesDemoAPI) handleGetNamespace(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	if !a.enforcer.AuthorizeSingle(w, r, authz.ActionContentRead, application.ID, r.PathValue("env"), r.PathValue("ns")) {
		return
	}
	if _, err := a.namespaces.Get(r.Context(), application.ID, r.PathValue("ns")); err != nil {
		if errors.Is(err, domain.ErrNamespaceNotFound) {
			a.enforcer.WriteResourceNotFound(w)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{
		"namespace":   r.PathValue("ns"),
		"environment": r.PathValue("env"),
	})
}

// handleDirectRead models a mixed-scope direct fetch: every requested
// resource must be covered or the whole request fails (AUTH-009).
func (a *requestScopesDemoAPI) handleDirectRead(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	var body directRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	refs := make([]reqscope.ResourceRef, 0, len(body.Namespaces))
	for _, namespace := range body.Namespaces {
		refs = append(refs, reqscope.ResourceRef{Environment: body.Environment, Namespace: namespace})
	}
	if !a.enforcer.AuthorizeDirect(w, r, authz.ActionContentRead, application.ID, refs) {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"resources": body.Namespaces})
}

// handleDirectWrite models a mixed-scope atomic write: the handler runs only
// when every requested resource is covered, and then writes one marker row
// per resource. A denied mixed-scope request must leave the marker table
// empty — proof that nothing was partially applied.
func (a *requestScopesDemoAPI) handleDirectWrite(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	var body directRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	refs := make([]reqscope.ResourceRef, 0, len(body.Namespaces))
	for _, namespace := range body.Namespaces {
		refs = append(refs, reqscope.ResourceRef{Environment: body.Environment, Namespace: namespace})
	}
	if !a.enforcer.AuthorizeDirect(w, r, authz.ActionContentWrite, application.ID, refs) {
		return
	}
	for _, ref := range refs {
		if _, err := a.db.ExecContext(r.Context(), a.rebind(
			"INSERT INTO request_scopes_write_markers (id, application_id, environment, namespace) VALUES (?, ?, ?, ?)"),
			ref.Environment+"/"+ref.Namespace, application.ID, ref.Environment, ref.Namespace); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"written": len(refs)})
}

// handleDiff models the compound diff gate (AuthorizeRequest with
// SourceEnvironment + Namespaces — round-1 F2).
func (a *requestScopesDemoAPI) handleDiff(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	var body diffRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !a.enforcer.AuthorizeRequest(w, r, authz.Request{
		Action:            authz.ActionDiff,
		ApplicationID:     application.ID,
		Environment:       body.TargetEnvironment,
		SourceEnvironment: body.SourceEnvironment,
		Namespaces:        body.Namespaces,
	}) {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"diff": "ok"})
}

// handleCopy models the compound environment-copy gate.
func (a *requestScopesDemoAPI) handleCopy(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	var body diffRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !a.enforcer.AuthorizeRequest(w, r, authz.Request{
		Action:            authz.ActionEnvironmentCopy,
		ApplicationID:     application.ID,
		Environment:       body.TargetEnvironment,
		SourceEnvironment: body.SourceEnvironment,
	}) {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"copy": "ok"})
}

// handleAutoTranslate models the compound auto-translate gate with a
// per-namespace set (P6-004 depends on this shape working through P2-005).
func (a *requestScopesDemoAPI) handleAutoTranslate(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.ResolveApplication(w, r, r.PathValue("app"))
	if !ok {
		return
	}
	var body directRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !a.enforcer.AuthorizeRequest(w, r, authz.Request{
		Action:        authz.ActionAutoTranslate,
		ApplicationID: application.ID,
		Environment:   body.Environment,
		Namespaces:    body.Namespaces,
	}) {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"autoTranslate": "ok"})
}

// handleApplicationSettings models an application-level route: resolution
// and the application-scoped action decision happen in one gate with uniform
// existence shaping (the ADR-0030 round-1 quality-m2 deferral).
func (a *requestScopesDemoAPI) handleApplicationSettings(w http.ResponseWriter, r *http.Request) {
	application, ok := a.enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, r.PathValue("app"))
	if !ok {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"application": application.Slug})
}

// handleInstanceAudit models an instance-scoped route (AuthorizeInstance):
// only the instance-administrator marker satisfies it.
func (a *requestScopesDemoAPI) handleInstanceAudit(w http.ResponseWriter, r *http.Request) {
	if !a.enforcer.AuthorizeInstance(w, r, authz.ActionAuditRead) {
		return
	}
	writeDemoJSON(w, http.StatusOK, map[string]any{"audit": "ok"})
}

// writeDemoJSON emits a small JSON success body for the demo API.
func writeDemoJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// doScopeRequest issues one request against the demo API and returns the
// recorder.
func doScopeRequest(t *testing.T, handler http.Handler, method, path, body string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, "https://example.test"+path, reader)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// scopeError decodes the contract error envelope from a demo API response.
func scopeError(t *testing.T, recorder *httptest.ResponseRecorder) (status int, code, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Status  int    `json:"status"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", recorder.Body.String(), err)
	}
	return envelope.Error.Status, envelope.Error.Code, envelope.Error.Message
}

// requireScopeError asserts the exact contract status and code.
func requireScopeError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) (message string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	gotStatus, gotCode, message := scopeError(t, recorder)
	if gotStatus != status || gotCode != code {
		t.Fatalf("envelope = status %d code %q, want status %d code %q", gotStatus, gotCode, status, code)
	}
	return message
}

// markerRows counts the direct-write marker rows (proof of what a direct
// write actually applied).
func (f *p2_005Fixture) markerRows(t *testing.T, ctx *Context) int {
	t.Helper()
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM request_scopes_write_markers").Scan(&count); err != nil {
		t.Fatalf("count write markers: %v", err)
	}
	return count
}
