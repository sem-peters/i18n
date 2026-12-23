package applicationapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// P2-013 mounted-routes tests: these mount Handler.Routes() behind the real
// reqscope Authenticator over a real migrated SQLite database — the full
// P2-013 stack with real credentials (session cookie for the instance
// administrator, since API-key subjects never hold instance powers),
// the real engine, and the real API-008 idempotency primitive. Test-file
// imports are excluded from the production import graph (tests/architecture),
// so the driver and adapter imports here create no prohibited edge.

// routesFixture is the minimal full stack for the application-creation
// endpoint.
type routesFixture struct {
	handler         http.Handler
	bareRoutes      http.Handler
	service         *applications.Service
	clock           *testutil.ManualClock
	ulids           *testutil.DeterministicULIDGenerator
	admin           identity.User
	adminSession    string
	stranger        identity.User
	strangerSession string
	users           *identity.UserStore
	identity        *identity.Service
	hasher          *identity.Hasher
	engine          *authz.Engine
	appStore        *domain.ApplicationStore
}

func newRoutesFixture(t testing.TB) *routesFixture {
	t.Helper()
	bg := context.Background()
	handle, err := sqlite.OpenIsolated(bg, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	if err := migrations.Migrate(bg, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	appStore := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)

	// The API-key HMAC key is provisioned through the real internal/secrets
	// durable store so the Authenticator accepts a real APIKeyStore (the
	// application-creation endpoint itself is session-cookie-only — API-key
	// subjects never hold instance powers — but the Authenticator requires
	// the port).
	secretStore, err := secrets.NewStore(handle.DB, handle.Backend, secrets.WithClock(clock.Now))
	if err != nil {
		t.Fatalf("secrets.NewStore: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, secrets.NameAPIKeyHash, 32); err != nil {
		t.Fatalf("provision api-key HMAC key: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
	}
	apiKeys := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyHMAC, storeOptions...)

	hasher, err := identity.NewHasher(identity.HashParams{
		MemoryKiB: 1024, Iterations: 1, Parallelism: 1, SaltBytes: 16, KeyBytes: 32,
	}, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(handle.DB, handle.Backend, hasher, identity.DefaultSessionConfig(),
		identity.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("identity.NewService: %v", err)
	}

	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("idempotency.NewService: %v", err)
	}
	// The tx-aware user lookup (P2-013 round-1 PERF MAJOR-1 fix): reads
	// through the given handle, which may be the ambient DoTx transaction.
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
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadRoutesTestCatalog(t),
		UserByIDTx:   userByIDTx,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        applications.NoopAuditRecorder,
	})
	if err != nil {
		t.Fatalf("applications.NewService: %v", err)
	}

	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(identityService, apiKeys, policy,
		reqscope.WithAuthenticatorClock(clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(newID),
	)
	if err != nil {
		t.Fatalf("reqscope.NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(engine, appStore,
		reqscope.WithEnforcerClock(clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(newID),
	)
	if err != nil {
		t.Fatalf("reqscope.NewEnforcer: %v", err)
	}
	handler, err := NewHandler(service, enforcer,
		WithClock(clock.Now),
		WithRequestIDGenerator(newID),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	// Seed an instance administrator and a stranger (non-admin) user, each
	// with a real session.
	admin := createRoutesUser(t, users, hasher, "admin@example.com")
	setRoutesInstanceAdmin(t, handle, engine, admin.ID, true)
	adminSession := loginRoutesUser(t, identityService, "admin@example.com", "password1234")
	stranger := createRoutesUser(t, users, hasher, "stranger@example.com")
	strangerSession := loginRoutesUser(t, identityService, "stranger@example.com", "password1234")

	return &routesFixture{
		handler:         authenticator.Middleware(handler.Routes()),
		bareRoutes:      handler.Routes(),
		service:         service,
		clock:           clock,
		ulids:           ulids,
		admin:           admin,
		adminSession:    adminSession,
		stranger:        stranger,
		strangerSession: strangerSession,
		users:           users,
		identity:        identityService,
		hasher:          hasher,
		engine:          engine,
		appStore:        appStore,
	}
}

func createRoutesUser(t testing.TB, users *identity.UserStore, hasher *identity.Hasher, email string) identity.User {
	t.Helper()
	hash, err := hasher.Hash("password1234")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := users.Create(context.Background(), email, "Routes User", hash)
	if err != nil {
		t.Fatalf("Create user %s: %v", email, err)
	}
	return user
}

func setRoutesInstanceAdmin(t testing.TB, handle *contract.Handle, engine *authz.Engine, userID string, marker bool) {
	t.Helper()
	if _, err := handle.DB.ExecContext(context.Background(),
		handle.Backend.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance admin marker: %v", err)
	}
	engine.InvalidateAll()
}

func loginRoutesUser(t testing.TB, service *identity.Service, email, password string) string {
	t.Helper()
	result, err := service.Login(context.Background(), email, password)
	if err != nil {
		t.Fatalf("Login(%s): %v", email, err)
	}
	return result.RawSessionID
}

func loadRoutesTestCatalog(t testing.TB) *domain.LanguageCatalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file)))) // internal/api/applicationapi/ -> repository root
	data, err := os.ReadFile(filepath.Join(root, "docs", "contract", "language-catalog-v1.json"))
	if err != nil {
		t.Fatalf("read language catalog: %v", err)
	}
	catalog, err := domain.ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("parse language catalog: %v", err)
	}
	return catalog
}

// cookieRequest performs one session-cookie-authenticated request against
// the mounted routes.
func (f *routesFixture) cookieRequest(t testing.TB, method, path, body, idemKey, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:12345"
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		request.Header.Set("Idempotency-Key", idemKey)
	}
	if sessionID != "" {
		request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: sessionID})
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	return recorder
}

func (f *routesFixture) nextKey() string {
	id, err := f.ulids.NewULIDString()
	if err != nil {
		panic(err)
	}
	return id
}

const minimalCreateBody = `{"applicationSlug":"acme","displayName":"Acme Application","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`

// TestRoutesCreateApplicationEndToEnd proves the mounted endpoint end to
// end: instance-admin creation succeeds with the mutation-result envelope,
// a non-admin is denied 403, an unauthenticated request is 401, and the
// API-008 replay / payload-mismatch / validation behaviors hold on the wire.
func TestRoutesCreateApplicationEndToEnd(t *testing.T) {
	fixture := newRoutesFixture(t)

	t.Run("unauthenticated request is 401", func(t *testing.T) {
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", minimalCreateBody, fixture.nextKey(), "")
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("bare routes fail closed without authenticator", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(minimalCreateBody))
		request.Header.Set("Idempotency-Key", fixture.nextKey())
		recorder := httptest.NewRecorder()
		fixture.bareRoutes.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("non-admin is denied 403", func(t *testing.T) {
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", minimalCreateBody, fixture.nextKey(), fixture.strangerSession)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", recorder.Code, recorder.Body.String())
		}
		assertErrorEnvelope(t, recorder, http.StatusForbidden, CodePermissionDenied)
	})

	t.Run("malformed body is 400 for every caller", func(t *testing.T) {
		// Grant-independent: the stranger receives the same 400 as the admin.
		for _, sessionID := range []string{fixture.strangerSession, fixture.adminSession} {
			recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", `{"bad": true}`, fixture.nextKey(), sessionID)
			assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
		}
	})

	t.Run("admin creates an application", func(t *testing.T) {
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", minimalCreateBody, fixture.nextKey(), fixture.adminSession)
		if recorder.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (body %s)", recorder.Code, recorder.Body.String())
		}
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "mutation-result" {
			t.Errorf("kind = %v, want mutation-result", envelope["kind"])
		}
		if envelope["operation"] != applications.OperationCreateApplication {
			t.Errorf("operation = %v", envelope["operation"])
		}
		// The application exists with the creator as initial Owner.
		stored, err := fixture.appStore.BySlug(context.Background(), "acme")
		if err != nil {
			t.Fatalf("BySlug: %v", err)
		}
		if stored.DisplayName != "Acme Application" {
			t.Errorf("display name = %q", stored.DisplayName)
		}
	})

	t.Run("replay returns the original result", func(t *testing.T) {
		key := fixture.nextKey()
		body := `{"applicationSlug":"replay-app","displayName":"Replay App","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`
		first := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", body, key, fixture.adminSession)
		if first.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201 (body %s)", first.Code, first.Body.String())
		}
		second := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", body, key, fixture.adminSession)
		if second.Code != http.StatusCreated {
			t.Fatalf("replay status = %d, want 201 (body %s)", second.Code, second.Body.String())
		}
		if got := second.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("Idempotency-Replayed = %q, want true", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(second.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "idempotent-replay" {
			t.Errorf("kind = %v, want idempotent-replay", envelope["kind"])
		}
	})

	t.Run("payload mismatch is 409", func(t *testing.T) {
		key := fixture.nextKey()
		body := `{"applicationSlug":"mismatch-app","displayName":"Mismatch App","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`
		first := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", body, key, fixture.adminSession)
		if first.Code != http.StatusCreated {
			t.Fatalf("first status = %d, want 201", first.Code)
		}
		changed := `{"applicationSlug":"mismatch-app","displayName":"Different Name","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`
		second := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", changed, key, fixture.adminSession)
		assertErrorEnvelope(t, second, http.StatusConflict, CodeIdempotencyPayloadMismatch)
	})

	t.Run("duplicate slug records 409 and replays", func(t *testing.T) {
		// "acme" was created above.
		key := fixture.nextKey()
		first := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", minimalCreateBody, key, fixture.adminSession)
		assertErrorEnvelope(t, first, http.StatusConflict, CodeResourceConflict)
		if got := first.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
		// A retry with the same key replays the recorded 409.
		second := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", minimalCreateBody, key, fixture.adminSession)
		if second.Code != http.StatusConflict {
			t.Fatalf("replay status = %d, want 409 (body %s)", second.Code, second.Body.String())
		}
		if got := second.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("Idempotency-Replayed = %q, want true", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(second.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "idempotent-replay" {
			t.Errorf("kind = %v, want idempotent-replay", envelope["kind"])
		}
		failure, ok := envelope["failure"].(map[string]any)
		if !ok {
			t.Fatal("recorded-failure replay lacks the failure object")
		}
		if failure["code"] != CodeResourceConflict {
			t.Errorf("failure.code = %v, want %q", failure["code"], CodeResourceConflict)
		}
	})

	t.Run("missing idempotency key is 400", func(t *testing.T) {
		body := `{"applicationSlug":"no-key-app","displayName":"No Key","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", body, "", fixture.adminSession)
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeInvalidIdempotencyKey)
	})

	t.Run("unknown initial owner is 404", func(t *testing.T) {
		body := `{"applicationSlug":"unknown-owner-app","displayName":"Unknown Owner","sourceLocale":"en","languages":[{"locale":"en","custom":false}],"initialOwnerUserId":"nonexistent-user"}`
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications", body, fixture.nextKey(), fixture.adminSession)
		assertErrorEnvelope(t, recorder, http.StatusNotFound, CodeResourceNotFound)
		// Atomic: the application must not exist.
		if _, err := fixture.appStore.BySlug(context.Background(), "unknown-owner-app"); err == nil {
			t.Error("application exists after the 404, want not found")
		}
	})

	t.Run("query params rejected", func(t *testing.T) {
		recorder := fixture.cookieRequest(t, http.MethodPost, "/v1/applications?foo=bar", minimalCreateBody, fixture.nextKey(), fixture.adminSession)
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})
}
