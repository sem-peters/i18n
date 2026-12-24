package translationapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
	"github.com/sempeters/i18n/internal/translations"
)

// P2-009 round-1 tests minor 1 / perf m5 / F5 verification: these tests mount
// Handler.Routes() behind the real reqscope Authenticator over a real migrated
// SQLite database — the package's previous unit tests exercised the rendering
// and decoding seams only, never the mounted routes. Test-file imports are
// excluded from the production import graph (tests/architecture), so the
// driver and adapter imports here create no prohibited edge.

// countingDB wraps *sql.DB and counts statement executions, separately
// tracking application-by-slug reads (the F5 duplicate-resolution probe).
// It satisfies domain.DB, identity.DB, idempotency.DB, and secrets.DB
// structurally (DBTX + Beginner).
type countingDB struct {
	inner       *sql.DB
	bySlugReads atomic.Int64
	totalCalls  atomic.Int64
}

const bySlugQueryFragment = "FROM applications WHERE slug"

func (c *countingDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.totalCalls.Add(1)
	return c.inner.ExecContext(ctx, query, args...)
}

func (c *countingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.count(query)
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *countingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.count(query)
	return c.inner.QueryRowContext(ctx, query, args...)
}

func (c *countingDB) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return c.inner.BeginTx(ctx, options)
}

func (c *countingDB) count(query string) {
	c.totalCalls.Add(1)
	if strings.Contains(query, bySlugQueryFragment) {
		c.bySlugReads.Add(1)
	}
}

// routesFixture is the minimal full stack: real migrated SQLite, real
// credentials (API-key bearer), real grants, the real engine and idempotency
// primitive, and the mounted Routes() behind the reqscope Authenticator.
type routesFixture struct {
	handler     http.Handler
	bareRoutes  http.Handler
	service     *translations.Service
	db          *countingDB
	backend     contract.Backend
	clock       *testutil.ManualClock
	ulids       *testutil.DeterministicULIDGenerator
	application domain.Application
	secret      string
	keyID       string
	// apiKeys is the fixture's API-key store (P4-006 final cleanup: the
	// HTTP-wire in-tx denial test revokes and re-grants the caller's
	// environment:copy scope through it inside the before-tx hook window).
	apiKeys *domain.APIKeyStore
	actor   translations.Actor
	// engine is the fixture's cached authorization engine (P4-007 fix round:
	// exposed so a test that grants a scope AFTER setup can invalidate the
	// decision cache — ADR-0035 §6 invalidation wiring — before exercising
	// the new grant).
	engine *authz.Engine
	// api is the constructed *Handler itself (P4-007 round-2 D-44: exposed so
	// a test can pin NewHandler's DEFAULT dedicated body semaphore — the
	// mounted http.Handler wrappers hide it).
	api *Handler
}

func newRoutesFixture(t testing.TB) *routesFixture {
	t.Helper()
	return newRoutesFixtureWithConfig(t, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
}

// newRoutesFixtureWithConfig builds the full stack over the given storage
// config. The P3-001 statement-count test supplies a counting driver name
// through cfg.DriverName; every other caller uses the default sqlite driver.
func newRoutesFixtureWithConfig(t testing.TB, cfg contract.Config) *routesFixture {
	t.Helper()
	return newRoutesFixtureWithHookAndOptions(t, cfg, nil)
}

// newRoutesFixtureWithHookAndOptions builds the full stack over the given
// storage config with the PreviewAfterSnapshotReadHook wired into the
// translations service (nil disables it) and additional handler options
// appended after the standard ones (P4-003 round-D close-out: the
// export-timeout gate test injects WithExportTimeout +
// WithExportTimeoutContext and fires the hook inside the compute window).
func newRoutesFixtureWithHookAndOptions(t testing.TB, cfg contract.Config, hook func(context.Context), handlerOptions ...Option) *routesFixture {
	t.Helper()
	return newRoutesFixtureWithHooks(t, cfg, hook, nil, handlerOptions...)
}

// newRoutesFixtureWithHooks is newRoutesFixtureWithHookAndOptions plus the
// CopyApplyBeforeTxHook (P4-006 final cleanup: the HTTP-wire in-tx denial
// test revokes the caller's environment:copy grant inside the window between
// the pre-primitive authorization and the apply transaction, proving the
// in-tx revalidation fails the apply closed at the wire level). Both hooks
// nil disable the respective instrumentation.
func newRoutesFixtureWithHooks(t testing.TB, cfg contract.Config, previewHook func(context.Context), beforeTxHook func(context.Context), handlerOptions ...Option) *routesFixture {
	t.Helper()
	return newRoutesFixtureWithAllHooks(t, cfg, previewHook, beforeTxHook, nil, handlerOptions...)
}

// newRoutesFixtureWithAllHooks is newRoutesFixtureWithHooks plus the P4-007
// ExactReplaceApplyBeforeTxHook (fix-round ruling M-7b: the HTTP-wire in-tx
// denial test revokes the caller's environment:exact-replace grant inside the
// window between the pre-primitive authorization and the apply transaction,
// proving the in-tx revalidation fails the exact-replace apply closed at the
// wire level with no replay headers). All hooks nil disable the respective
// instrumentation.
func newRoutesFixtureWithAllHooks(t testing.TB, cfg contract.Config, previewHook func(context.Context), beforeTxHook func(context.Context), exactReplaceBeforeTxHook func(context.Context), handlerOptions ...Option) *routesFixture {
	t.Helper()
	bg := context.Background()
	handle, err := sqlite.OpenIsolated(bg, cfg)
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
	db := &countingDB{inner: handle.DB}

	secretStore, err := secrets.NewStore(db, handle.Backend, secrets.WithClock(clock.Now))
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

	users := identity.NewUserStore(db, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	applications := domain.NewApplicationStore(db, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(db, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(db, handle.Backend, loadRoutesTestCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(db, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(db, handle.Backend, storeOptions...)
	apiKeys := domain.NewAPIKeyStore(db, handle.Backend, apiKeyHMAC, storeOptions...)

	hasher, err := identity.NewHasher(identity.HashParams{
		MemoryKiB: 1024, Iterations: 1, Parallelism: 1, SaltBytes: 16, KeyBytes: 32,
	}, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(db, handle.Backend, hasher, identity.DefaultSessionConfig(),
		identity.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("identity.NewService: %v", err)
	}

	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(db, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("idempotency.NewService: %v", err)
	}
	// P4-003 fix round D2: the receipts primitive is wired exactly as
	// production wires it (cmd/server/api.go), so the preview/review routes
	// are exercisable end-to-end from this fixture and a wiring regression
	// cannot pass silently.
	receiptService, err := receipts.NewService(db, handle.Backend,
		receipts.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("receipts.NewService: %v", err)
	}
	// P4-006 fix round ruling O-1 (ADR-0055 §24): wire the outbox appender and
	// the tx-bound cache-less authorization factory exactly as production wires
	// them (cmd/server/api.go), so the copy-apply route is exercisable from
	// this fixture too. Additive: no pre-existing test exercises the apply
	// route here (verified by grep before the change).
	outboxAppender, err := outbox.NewAppender(db, handle.Backend, outbox.WithClock(clock.Now))
	if err != nil {
		t.Fatalf("NewAppender(outbox): %v", err)
	}
	engineOn := func(dbh domain.DBTX) *authz.Engine {
		txLookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := users.ByIDTx(ctx, dbh, id)
			if err != nil {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(dbh, handle.Backend, txLookup, storeOptions...),
				domain.NewAPIKeyStore(dbh, handle.Backend, apiKeyHMAC, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: users, DB: dbh},
			authz.WithClock(clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           db,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Receipts:     receiptService,
		Outbox:       outboxAppender,
		EngineOn:     engineOn,
		// Round-D close-out: the after-snapshot-read barrier hook (R-K(2)),
		// wired by the export-timeout gate test; nil for every other caller.
		PreviewAfterSnapshotReadHook: previewHook,
		// P4-006 final cleanup: the copy-apply before-tx hook (nil for every
		// other caller) — see newRoutesFixtureWithHooks.
		CopyApplyBeforeTxHook: beforeTxHook,
		// P4-007 fix round: the exact-replace apply before-tx hook (nil for
		// every other caller) — see newRoutesFixtureWithAllHooks.
		ExactReplaceApplyBeforeTxHook: exactReplaceBeforeTxHook,
	})
	if err != nil {
		t.Fatalf("translations.NewService: %v", err)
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
	enforcer, err := reqscope.NewEnforcer(engine, applications,
		reqscope.WithEnforcerClock(clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(newID),
	)
	if err != nil {
		t.Fatalf("reqscope.NewEnforcer: %v", err)
	}
	handler, err := NewHandler(service, enforcer,
		append([]Option{
			WithClock(clock.Now),
			WithRequestIDGenerator(newID),
		}, handlerOptions...)...,
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	// Seed one application with the standard structure and one full-access
	// API key.
	application, err := applications.Create(bg, "acme", "Routes Test Application")
	if err != nil {
		t.Fatalf("create application: %v", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := languages.Add(bg, application.ID, locale, false); err != nil {
			t.Fatalf("add language %s: %v", locale, err)
		}
	}
	if _, err := namespaces.Add(bg, application.ID, "app", "Name app"); err != nil {
		t.Fatalf("add namespace: %v", err)
	}
	if _, err := environments.Create(bg, application.ID, "dev", "Name dev"); err != nil {
		t.Fatalf("create environment: %v", err)
	}
	key, secret, err := apiKeys.Create(bg, application.ID, "routes-test", "suite", nil)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	// ScopeEnvironmentCopy added for the P4-006 fix round ruling O-1 apply-route
	// overload-controls test (copy_controls_test.go): the apply route requires
	// environment:copy on the caller's grant.
	for _, scope := range []domain.Scope{domain.ScopeContentRead, domain.ScopeContentWrite, domain.ScopeEnvironmentCopy} {
		if _, err := apiKeys.Grant(bg, application.ID, key.ID, scope); err != nil {
			t.Fatalf("grant %s: %v", scope, err)
		}
	}
	engine.InvalidateAll()

	return &routesFixture{
		handler:     authenticator.Middleware(handler.Routes()),
		bareRoutes:  handler.Routes(),
		service:     service,
		db:          db,
		backend:     handle.Backend,
		clock:       clock,
		ulids:       ulids,
		application: application,
		secret:      secret,
		keyID:       key.ID,
		apiKeys:     apiKeys,
		actor:       translations.Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}},
		engine:      engine,
		api:         handler,
	}
}

// loadRoutesTestCatalog loads the shared language catalog for the language
// store (mirrors the translations package's test helper).
func loadRoutesTestCatalog(t testing.TB) *domain.LanguageCatalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file)))) // internal/api/translationapi/ -> repository root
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

// routesRequest performs one authenticated request against the mounted routes.
func (f *routesFixture) routesRequest(t testing.TB, method, path, body, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	request.Header.Set("Authorization", "Bearer "+f.secret)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		request.Header.Set("Idempotency-Key", idemKey)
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

// TestRoutesMountsAllP2009Operations proves every P2-009 published route is
// mounted on Routes() and reaches the service (P2-009 round-1 tests minor 1):
// each operation answers its contract status rather than a mux 404/405. The
// P3-005 bulkUpsert route is covered by the bulk_upsert conformance suite
// (its canonical body contract is too involved for this smoke test).
// Renamed from TestRoutesMountsAllSevenOperations (P3-005 round-1 minor: the
// registry now has eight operations).
func TestRoutesMountsAllP2009Operations(t *testing.T) {
	fixture := newRoutesFixture(t)
	app := fixture.application.Slug
	base := "/v1/applications/" + app + "/environments/dev/namespaces/app"

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{"putTranslationKey", http.MethodPut, base + "/keys/route.key", "", http.StatusOK},
		{"getTranslationKey", http.MethodGet, base + "/keys/route.key", "", http.StatusOK},
		{"putTranslationValue", http.MethodPut, base + "/keys/route.key/values/en", `{"value":"hello"}`, http.StatusOK},
		{"getTranslationValue", http.MethodGet, base + "/keys/route.key/values/en", "", http.StatusOK},
		{"listTranslationCells", http.MethodGet, base + "/keys", "", http.StatusOK},
		{"deleteTranslationValue", http.MethodDelete, base + "/keys/route.key/values/en", "", http.StatusOK},
		{"deleteTranslationKey", http.MethodDelete, base + "/keys/route.key", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idemKey := ""
			if tc.method != http.MethodGet {
				idemKey = fixture.nextKey()
			}
			recorder := fixture.routesRequest(t, tc.method, tc.path, tc.body, idemKey)
			if recorder.Code != tc.wantStatus {
				t.Errorf("%s %s status = %d, want %d (body %s)", tc.method, tc.path, recorder.Code, tc.wantStatus, recorder.Body.String())
			}
		})
	}
}

// TestRoutesFailClosedWithoutAuthenticator proves the mounted routes refuse
// requests that never passed the Authenticator (ADR-0035 mounting contract):
// every gate answers 401 authentication_required when no identity is bound.
func TestRoutesFailClosedWithoutAuthenticator(t *testing.T) {
	fixture := newRoutesFixture(t)
	request := httptest.NewRequest(http.MethodGet,
		"https://example.test/v1/applications/acme/environments/dev/namespaces/app/keys/k/values/en", nil)
	request.Header.Set("Authorization", "Bearer "+fixture.secret)
	recorder := httptest.NewRecorder()
	fixture.bareRoutes.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("bare routes status = %d, want 401 (body %s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "authentication_required") {
		t.Errorf("bare routes body = %s, want the authentication_required code", recorder.Body.String())
	}
}

// TestResolvedApplicationCarrierEliminatesDuplicateBySlug pins the P2-009
// round-1 F5 fix with measured query counts: an HTTP read resolves the
// application exactly ONCE (the gate's ResolveApplication); the service skips
// its duplicate BySlug read through the request-context carrier. A direct
// service call without the carrier still performs its own resolution,
// proving the carrier — not a cache — is what removes the duplicate.
func TestResolvedApplicationCarrierEliminatesDuplicateBySlug(t *testing.T) {
	fixture := newRoutesFixture(t)
	app := fixture.application.Slug
	path := "/v1/applications/" + app + "/environments/dev/namespaces/app/keys/k/values/en"

	// Warm any caches with one request, then measure a fresh one.
	fixture.routesRequest(t, http.MethodGet, path, "", "")
	fixture.db.bySlugReads.Store(0)
	fixture.db.totalCalls.Store(0)

	recorder := fixture.routesRequest(t, http.MethodGet, path, "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET value status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := fixture.db.bySlugReads.Load(); got != 1 {
		t.Errorf("HTTP GET value performed %d application-by-slug reads, want exactly 1 (the gate's resolution; the service must skip its duplicate via the carrier)", got)
	}
	t.Logf("HTTP GET value total statement calls: %d (by-slug reads: %d)",
		fixture.db.totalCalls.Load(), fixture.db.bySlugReads.Load())

	// A direct service call without the carrier still resolves authoritatively
	// (the subject has no grants, so authorization denies after resolution —
	// only the resolution count is asserted here).
	fixture.db.bySlugReads.Store(0)
	_, _, _ = fixture.service.GetValue(context.Background(),
		translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "nobody"}},
		app, "dev", "app", "k", "en")
	if got := fixture.db.bySlugReads.Load(); got != 1 {
		t.Errorf("direct service call performed %d application-by-slug reads, want exactly 1 (its own authoritative resolution without the carrier)", got)
	}

	// Round-2 finding F: the carrier seam's two remaining branches are pinned
	// too. A MATCHING carrier (same slug) is trusted — zero store reads. A
	// MISMATCHED carrier (forged slug) must NOT be trusted: the service falls
	// back to the authoritative BySlug read, so a forged context can never
	// redirect a call to a different application than the command's slug.
	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "nobody"}}

	fixture.db.bySlugReads.Store(0)
	_, _, _ = fixture.service.GetValue(
		translations.WithResolvedApplication(context.Background(), fixture.application),
		actor, app, "dev", "app", "k", "en")
	if got := fixture.db.bySlugReads.Load(); got != 0 {
		t.Errorf("matching-carrier call performed %d application-by-slug reads, want 0 (the carrier is trusted on slug match)", got)
	}

	fixture.db.bySlugReads.Store(0)
	forged := domain.Application{ID: "forged-id", Slug: "forged-slug"}
	_, _, _ = fixture.service.GetValue(
		translations.WithResolvedApplication(context.Background(), forged),
		actor, app, "dev", "app", "k", "en")
	if got := fixture.db.bySlugReads.Load(); got != 1 {
		t.Errorf("mismatched-carrier call performed %d application-by-slug reads, want exactly 1 (a forged carrier must fall back to the authoritative read)", got)
	}
}

// BenchmarkHandlerGetValue measures the mounted read path with query counts
// (P2-009 round-1 perf m5): statements per operation and application-by-slug
// reads per operation are reported as custom metrics so the F5 duplicate
// elimination stays visible in benchmark output.
func BenchmarkHandlerGetValue(b *testing.B) {
	fixture := newRoutesFixture(b)
	app := fixture.application.Slug
	path := "/v1/applications/" + app + "/environments/dev/namespaces/app/keys/k/values/en"

	// Warm caches once outside the measured loop.
	fixture.routesRequest(b, http.MethodGet, path, "", "")
	fixture.db.bySlugReads.Store(0)
	fixture.db.totalCalls.Store(0)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recorder := fixture.routesRequest(b, http.MethodGet, path, "", "")
		if recorder.Code != http.StatusOK {
			b.Fatalf("GET value status = %d (body %s)", recorder.Code, recorder.Body.String())
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(fixture.db.totalCalls.Load())/float64(b.N), "stmts/op")
	b.ReportMetric(float64(fixture.db.bySlugReads.Load())/float64(b.N), "bySlug/op")
}

// BenchmarkListCellsGrid measures the list-cells read path as the grid grows
// (P2-009 round-1 ux minor 10 / perf m2): readCells composes the per-namespace
// ListKeys/ListValues primitives and synthesizes the full grid in memory
// before paginating, so one page costs O(grid) regardless of the page limit.
// The structural fix (keyset pushdown into the store) remains unscheduled;
// these numbers make the scaling explicit. Seeding runs through the real
// service with the fixture's authorized API-key actor.
func BenchmarkListCellsGrid(b *testing.B) {
	for _, keyCount := range []int{50, 200} {
		b.Run(fmt.Sprintf("keys=%d", keyCount), func(b *testing.B) {
			fixture := newRoutesFixture(b)
			bg := context.Background()
			app := fixture.application.Slug
			for i := 0; i < keyCount; i++ {
				key := fmt.Sprintf("bench.key.%04d", i)
				idemKey, err := fixture.ulids.NewULIDString()
				if err != nil {
					b.Fatalf("ulid: %v", err)
				}
				_, err = fixture.service.PutValue(bg, fixture.actor, translations.PutValueCommand{
					ApplicationSlug: app,
					EnvironmentSlug: "dev",
					NamespaceSlug:   "app",
					Key:             key,
					Locale:          "en",
					Value:           "v",
					IdempotencyKey:  idemKey,
				})
				if err != nil {
					b.Fatalf("seed %s: %v", key, err)
				}
			}
			path := "/v1/applications/" + app + "/environments/dev/namespaces/app/keys?limit=100"
			// Warm once, then measure.
			fixture.routesRequest(b, http.MethodGet, path, "", "")
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				recorder := fixture.routesRequest(b, http.MethodGet, path, "", "")
				if recorder.Code != http.StatusOK {
					b.Fatalf("list status = %d (body %s)", recorder.Code, recorder.Body.String())
				}
			}
		})
	}
}
