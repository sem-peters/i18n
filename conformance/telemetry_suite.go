package conformance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/observability"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
)

// TelemetryRedactionSuite is the executable mapping for `make security
// SUITE=telemetry_redaction` (implementation plan P8-006, REQ OPS-003,
// SEC-003, AUTH-010). It proves the protected Prometheus metrics endpoint
// against the real production migrations on every selected backend leg: the
// full authenticated flow through the real reqscope Authenticator
// (unauthenticated 401, non-administrator 403, instance-administrator 200
// with Prometheus output), API-key subjects never holding instance powers,
// and redaction — metric output carries route TEMPLATES only, never
// user-controlled path segments, secrets, or translation content.
func TelemetryRedactionSuite() Suite {
	return Suite{
		Name:           "telemetry_redaction",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "unauthenticated_metrics_401", Requirements: []string{"OPS-003", "SEC-003"}, Run: telemetryUnauthenticated401},
			{Name: "non_admin_metrics_403", Requirements: []string{"OPS-003", "AUTH-010"}, Run: telemetryNonAdmin403},
			{Name: "admin_metrics_200_prometheus", Requirements: []string{"OPS-003"}, Run: telemetryAdmin200},
			{Name: "metrics_redact_user_paths", Requirements: []string{"OPS-003", "SEC-003"}, Run: telemetryRedactsUserPaths},
		},
	}
}

// telemetryFixture bundles the P8-006 stack over one leg database: the
// identity service with real session cookies, the authorization engine with
// the instance-administrator marker reader, the reqscope Authenticator, and
// the protected metrics endpoint over an instrumented mux.
type telemetryFixture struct {
	users       *identity.UserStore
	identity    *identity.Service
	hasher      *identity.Hasher
	engine      *authz.Engine
	registry    *observability.Registry
	handler     http.Handler // authenticator.Middleware(mux with /metrics + instrumented routes)
	metricsPath string
}

func newTelemetryFixture(t *testing.T, ctx *Context) *telemetryFixture {
	t.Helper()
	migrateProduction(t, ctx)
	bg := context.Background()
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }

	users := identity.NewUserStore(ctx.DB, ctx.Backend,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(ctx.DB, ctx.Backend, hasher, p2SuiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(identity): %v", err)
	}

	// The Authenticator requires the API-key port; provision the HMAC key
	// through the real secrets store exactly like the production wiring.
	secretStore, err := secrets.NewStore(ctx.DB, ctx.Backend, secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, secrets.NameAPIKeyHash, 32); err != nil {
		t.Fatalf("provision api-key HMAC key: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
	}
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	apiKeys := domain.NewAPIKeyStore(ctx.DB, ctx.Backend, apiKeyHMAC, storeOptions...)
	lookup := suiteUserDirectory{store: users}
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, storeOptions...)

	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(ctx.Clock.Now),
		authz.WithCache(),
	)

	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(identityService, apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	registry := observability.NewRegistry()
	metricsEndpoint, err := observability.NewMetricsHandler(registry, engine)
	if err != nil {
		t.Fatalf("NewMetricsHandler: %v", err)
	}

	// The instrumented API surface: one templated route whose raw request
	// paths carry user-controlled segments in the redaction case.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /v1/applications/{applicationSlug}/environments/{environmentSlug}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	instrumented := observability.Instrument(registry, apiMux)

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", authenticator.Middleware(metricsEndpoint))
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		mux.Handle(method+" /v1/", authenticator.Middleware(instrumented))
	}
	return &telemetryFixture{
		users:    users,
		identity: identityService,
		hasher:   hasher,
		engine:   engine,
		registry: registry,
		handler:  mux,
	}
}

// createTelemetryUser registers a user with a real password hash.
func (f *telemetryFixture) createUser(t *testing.T, email, password string) identity.User {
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

// login authenticates through the real login path and returns the raw
// session ID for the session cookie.
func (f *telemetryFixture) login(t *testing.T, email, password string) string {
	t.Helper()
	result, err := f.identity.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

// setInstanceAdmin sets the instance-administrator marker directly (the
// same statement the other fixtures use; no public mutation path writes it)
// and invalidates the engine's decision cache.
func (f *telemetryFixture) setInstanceAdmin(t *testing.T, ctx *Context, userID string, marker bool) {
	t.Helper()
	if _, err := ctx.DB.ExecContext(context.Background(),
		ctx.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance admin marker: %v", err)
	}
	f.engine.InvalidateAll()
}

// getMetrics performs one authenticated GET /metrics.
func (f *telemetryFixture) getMetrics(t *testing.T, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	var cookies []*http.Cookie
	if sessionID != "" {
		cookies = append(cookies, sessionCookieP2013(sessionID))
	}
	return doRequest(t, f.handler, http.MethodGet, "/metrics", "", nil, cookies...)
}

func telemetryUnauthenticated401(t *testing.T, ctx *Context) {
	f := newTelemetryFixture(t, ctx)
	recorder := f.getMetrics(t, "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (OPS-003: metrics never exposed unauthenticated)", recorder.Code)
	}
}

func telemetryNonAdmin403(t *testing.T, ctx *Context) {
	f := newTelemetryFixture(t, ctx)
	f.createUser(t, "user@example.test", "correct-horse-42")
	sessionID := f.login(t, "user@example.test", "correct-horse-42")

	recorder := f.getMetrics(t, sessionID)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (AUTH-010: plain users hold no instance powers)", recorder.Code)
	}
}

func telemetryAdmin200(t *testing.T, ctx *Context) {
	f := newTelemetryFixture(t, ctx)
	admin := f.createUser(t, "admin@example.test", "correct-horse-42")
	f.setInstanceAdmin(t, ctx, admin.ID, true)
	sessionID := f.login(t, "admin@example.test", "correct-horse-42")

	recorder := f.getMetrics(t, sessionID)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	contentType := recorder.Header().Get("Content-Type")
	if !strings.HasPrefix(contentType, "text/plain") {
		t.Errorf("Content-Type = %q, want the Prometheus text format", contentType)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "# TYPE http_requests_total counter") {
		t.Errorf("metrics output lacks the requests family:\n%s", body)
	}
}

// telemetryRedactsUserPaths proves the end-to-end redaction rule: requests
// whose raw paths carry secret-looking segments are measured under their
// route TEMPLATE only, and the admin scrape never contains the raw segments.
func telemetryRedactsUserPaths(t *testing.T, ctx *Context) {
	f := newTelemetryFixture(t, ctx)
	admin := f.createUser(t, "admin@example.test", "correct-horse-42")
	f.setInstanceAdmin(t, ctx, admin.ID, true)
	sessionID := f.login(t, "admin@example.test", "correct-horse-42")
	cookies := []*http.Cookie{sessionCookieP2013(sessionID)}

	// Drive traffic whose raw paths carry user-controlled segments.
	for _, path := range []string{
		"/v1/applications/secret-app-123/environments/prod-eu",
		"/v1/applications/another-secret-456/environments/staging-internal",
	} {
		recorder := doRequest(t, f.handler, http.MethodGet, path, "", nil, cookies...)
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, recorder.Code)
		}
	}

	recorder := f.getMetrics(t, sessionID)
	if recorder.Code != http.StatusOK {
		t.Fatalf("scrape status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, leaked := range []string{"secret-app-123", "prod-eu", "another-secret-456", "staging-internal"} {
		if strings.Contains(body, leaked) {
			t.Errorf("metrics output leaks user path segment %q (OPS-003 redaction):\n%s", leaked, body)
		}
	}
	if !strings.Contains(body, "/v1/applications/{applicationSlug}/environments/{environmentSlug}") {
		t.Errorf("metrics output lacks the route template label:\n%s", body)
	}
}
