package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/sempeters/i18n/internal/api/applicationapi"
	"github.com/sempeters/i18n/internal/api/structureapi"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/autotranslate"
	"github.com/sempeters/i18n/internal/catalog"
	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/observability"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/realtime"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/structure"
	"github.com/sempeters/i18n/internal/translations"
)

// apiStack bundles every application-service and HTTP component the P2-014
// composition root constructs over the migrated database handle and the
// identity stack: the domain stores, the P2-001 authorization engine (with the
// ADR-0035 section 6 decision-input cache), the translations, applications,
// and structure services, their durable audit bridges, the P2-005 reqscope
// Authenticator and Enforcer, and the combined /v1 HTTP handler with every
// published API package registered on ONE ServeMux.
//
// The serve path builds this exactly once at startup; the offline bootstrap
// command does not (it needs only the identity stack).
type apiStack struct {
	engine            *authz.Engine
	authenticator     *reqscope.Authenticator
	enforcer          *reqscope.Enforcer
	translationBridge *audit.TranslationBridge
	realtime          *realtimeStack
	handler           http.Handler
	metrics           *observability.Registry
	metricsHandler    http.Handler
}

// auditErrorCounter is a counting onError handler for the durable audit
// bridges (ADR-0037 round-2 D: wire a counting or rate-limited onError rather
// than rely on the slog fallback, so audit-emission failures are visible and
// alertable instead of silently logged). It logs each failure and tracks a
// monotonic count.
type auditErrorCounter struct {
	count atomic.Int64
}

func (c *auditErrorCounter) record(err error) {
	c.count.Add(1)
	slog.Error("durable audit append failed", "error", err, "count", c.count.Load())
}

func (c *auditErrorCounter) recordTranslation(failure audit.AuditFailure) {
	c.count.Add(1)
	slog.Error("durable audit append failed", "action", failure.Action, "error", failure.Err, "count", c.count.Load())
}

// newAPIStack constructs the full application-service and HTTP stack (P2-014)
// over the migrated database handle and the already-constructed identity
// stack. It reuses the identity stack's durable audit Appender, shared API-008
// idempotency service, identity service, and secret store so every component
// shares one durable key and audit chain (the cmd/server/identity.go pattern).
//
// The ctx parameter is the long-lived run context (NOT the startup context):
// the async TranslationBridge's background goroutine lives for the process
// lifetime and is closed on graceful shutdown via CloseCtx.
func newAPIStack(ctx context.Context, cfg config.Config, handle *contract.Handle, idStack *identityStack) (*apiStack, error) {
	// The normative ADR-0008 predefined language catalog, embedded into the
	// binary (ARC-002) via internal/catalog.
	languageCatalog, err := catalog.LanguageCatalog()
	if err != nil {
		return nil, fmt.Errorf("load language catalog: %w", err)
	}

	// The SEC-003 transport policy gates both the identity routes and the
	// reqscope Authenticator; construct it identically to the identity stack.
	policy, err := identity.NewTransportPolicy(identity.TransportMode(cfg.HTTP.Mode))
	if err != nil {
		return nil, fmt.Errorf("identity transport policy: %w", err)
	}

	// The API-key HMAC key is provisioned through the durable secrets store
	// (the same store the identity stack uses) so the reqscope Authenticator
	// accepts a real domain.APIKeyStore. Key loading is startup work, so it
	// runs on a bounded background context rather than the long-lived run ctx.
	keyCtx, cancelKeys := context.WithTimeout(context.Background(), cfg.Database.StartupTimeout)
	defer cancelKeys()
	if _, err := idStack.secrets.LoadOrCreate(keyCtx, secrets.NameAPIKeyHash, 32); err != nil {
		return nil, fmt.Errorf("provision api-key HMAC key: %w", err)
	}
	apiKeyHMAC, err := idStack.secrets.Load(keyCtx, secrets.NameAPIKeyHash)
	if err != nil {
		return nil, fmt.Errorf("load api-key HMAC key: %w", err)
	}

	// Domain stores over the pool handle. Production uses the stores' real
	// clock and ULID generator defaults (no StoreOptions), unlike the
	// deterministic conformance fixtures.
	users := idStack.service.Users()
	appStore := domain.NewApplicationStore(handle, handle.Backend)
	grantStore := domain.NewGrantStore(handle, handle.Backend, domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			if errors.Is(err, identity.ErrUserNotFound) {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{}, err
		}
		return domain.ExistingUser{ID: user.ID}, nil
	}))
	languageStore := domain.NewLanguageStore(handle, handle.Backend, languageCatalog)
	namespaceStore := domain.NewNamespaceStore(handle, handle.Backend)
	environmentStore := domain.NewEnvironmentStore(handle, handle.Backend)
	apiKeyStore := domain.NewAPIKeyStore(handle, handle.Backend, apiKeyHMAC)

	// The P2-001 authorization engine WITH the ADR-0035 section 6
	// decision-input cache. The cache stores grant-scope sets and the
	// instance-administrator marker (never final decisions); the grant-
	// mutating path mounted here — application creation, which writes the
	// initial Owner's full grant set — invalidates the cache through the
	// composite audit recorder below (the post-commit signal).
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grantStore, apiKeyStore),
		authz.NewIdentityMarkerReader(users),
		authz.WithCache(),
	)

	// Durable audit bridges over the identity stack's Appender. Structure and
	// application mutations are low-volume administrative operations, so they
	// use the synchronous bridge posture (ApplicationBridge pattern);
	// translation writes are the hot path and use the async TranslationBridge
	// (ADR-0037 section 4).
	auditErrors := &auditErrorCounter{}
	translationBridge := audit.NewTranslationBridge(idStack.appender, auditErrors.recordTranslation)
	applicationBridge := audit.NewApplicationBridge(idStack.appender, auditErrors.record)
	structureBridge := audit.NewStructureBridge(idStack.appender, auditErrors.record)

	// The applications service's audit recorder is a composite: it forwards to
	// the durable ApplicationBridge AND invalidates the engine's decision-input
	// cache, because application creation mutates authorization inputs (the
	// initial Owner's grant set) and the cache must not serve a pre-creation
	// grant scope set after the commit (ADR-0035 section 6). The audit event is
	// the service's post-commit signal, so the invalidation fires exactly when
	// the grants have landed. The structure and translations services mutate no
	// authorization inputs, so their recorders wire straight to their bridges.
	applicationAudit := applications.AuditRecorderFunc(func(ctx context.Context, event applications.AuditEvent) {
		applicationBridge.RecordAudit(ctx, event)
		engine.InvalidateAll()
	})

	// The tx-aware user lookup reads through the given handle (which may be the
	// ambient DoTx transaction) via identity.UserStore.ByIDTx — the P2-013
	// round-1 PERF MAJOR-1 fix: a pool-backed read inside the DoTx handler
	// deadlocks when the pool is exhausted.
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

	// P3-008 (SEC-004): the snapshot temporary-storage bounds come from
	// configuration (overload.snapshot.*), plumbed through for the first time
	// (ADR-0044 explicitly deferred this plumbing to P3-008). The manager
	// root lives beside the SQLite database when one is configured, so
	// temporary files share the database volume's access profile; otherwise
	// the OS temp directory applies (the DefaultManager pattern).
	snapshotRoot := filepath.Join(os.TempDir(), "i18n-snapshots")
	if cfg.Database.Driver == config.DriverSQLite && cfg.Database.Path != "" {
		snapshotRoot = filepath.Join(filepath.Dir(cfg.Database.Path), "snapshots")
	}
	snapshotManager, err := snapshotfile.NewManager(snapshotRoot, snapshotfile.Bounds{
		MaxFileBytes:  cfg.Overload.Snapshot.MaxFileBytes,
		MaxTotalBytes: cfg.Overload.Snapshot.MaxTotalBytes,
		MaxOpenFiles:  cfg.Overload.Snapshot.MaxOpenFiles,
	})
	if err != nil {
		return nil, fmt.Errorf("construct snapshot file manager: %w", err)
	}

	// P4-006 (RT-003, DFF-006): the generic transactional outbox appender the
	// atomic copy apply appends its one environment-replaced event through,
	// inside the apply transaction. The primitive stays generic (ADR-0050);
	// the event policy lives in internal/translations (ADR-0055).
	outboxAppender, err := outbox.NewAppender(handle, handle.Backend)
	if err != nil {
		return nil, fmt.Errorf("construct outbox appender: %w", err)
	}

	// P5-001 (RT-002/RT-003/DOM-011): the durable per-application change feed
	// over the migrated database. The translations service appends typed
	// change-feed events inside its content transactions when this is
	// configured (additive; never blocks a write).
	changeFeed, err := changefeed.NewFeed(handle, handle.Backend)
	if err != nil {
		return nil, fmt.Errorf("construct change feed: %w", err)
	}

	// P5-002/P5-003 (RT-002/RT-003/AUTH-009): the in-memory WebSocket hub
	// with the engine-backed scope resolver. Constructed before the
	// translations service so the service can notify the hub after commit
	// (RT-003 post-commit wakeup). The hub's background relay loop starts
	// here and runs for the process lifetime.
	realtimeResolver := newEngineScopeResolver(engine, appStore)
	realtimeHub, err := realtime.NewHub(changeFeed, realtimeResolver)
	if err != nil {
		return nil, fmt.Errorf("construct realtime hub: %w", err)
	}
	hubCtx, hubCancel := context.WithCancel(ctx)
	go realtimeHub.Run(hubCtx)
	// Cleanup guard: if any subsequent construction step fails, stop the
	// hub's relay loop and disconnect connections before returning the error
	// (go vet context-leak check). Disarmed on the success path below.
	hubConstructed := false
	defer func() {
		if !hubConstructed {
			hubCancel()
			_ = realtimeHub.Close()
		}
	}()

	translationsService, err := translations.NewService(translations.Config{
		DB:           handle,
		Rebind:       handle.Backend,
		Applications: appStore,
		Languages:    languageStore,
		Namespaces:   namespaceStore,
		Environments: environmentStore,
		Engine:       engine,
		Idempotency:  idStack.idempotency,
		// Wire the receipts primitive constructed by the identity stack —
		// without it the production preview/validate handlers fail closed
		// with a coded 500.
		Receipts:      idStack.receipts,
		Audit:         translationBridge,
		SnapshotFiles: snapshotManager,
		// P3-008: configurable bulk upsert limits (clamped to the DOM-013
		// ceilings inside NewService).
		BulkUpsertMaxValues:       cfg.Overload.Write.MaxValues,
		BulkUpsertMaxDecodedBytes: cfg.Overload.Write.MaxDecodedBytes,
		// P4-006 (coordinator pin 5, ADR-0055): the in-transaction
		// authorization revalidation of the atomic copy apply builds a
		// cache-less engine per call whose every input read runs through the
		// ambient apply transaction — fresh grant and marker state, never the
		// pool (the SQLite self-deadlock rule) and never the decision cache
		// (which could serve pre-revocation grants up to its TTL). The grant
		// store's existing-user lookup port is required by the constructor but
		// never invoked on the list path this engine uses.
		EngineOn: func(db domain.DBTX) *authz.Engine {
			return authz.NewEngine(
				authz.NewSubjectGrantReader(
					domain.NewGrantStore(db, handle.Backend, domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
						user, err := users.ByIDTx(ctx, db, id)
						if err != nil {
							if errors.Is(err, identity.ErrUserNotFound) {
								return domain.ExistingUser{}, domain.ErrUserNotFound
							}
							return domain.ExistingUser{}, err
						}
						return domain.ExistingUser{ID: user.ID}, nil
					})),
					domain.NewAPIKeyStore(db, handle.Backend, apiKeyHMAC),
				),
				&authz.IdentityMarkerReaderOn{Users: users, DB: db},
			)
		},
		Outbox: outboxAppender,
		// P5-001 (RT-002/RT-003): the durable change feed the service appends
		// typed events to inside content transactions.
		Changefeed: changeFeed,
		// P5-003 (RT-003): the post-commit wakeup port — after a content
		// transaction commits, the hub wakes subscribed connections. The
		// polling relay recovers any missed wakeup from the durable feed.
		RealtimeNotifier: translations.RealtimeNotifierFunc(realtimeHub.NotifyCommitted),
	})
	if err != nil {
		return nil, fmt.Errorf("construct translations service: %w", err)
	}
	applicationsService, err := applications.NewService(applications.Config{
		DB:          handle,
		Rebind:      handle.Backend,
		Catalog:     languageCatalog,
		UserByIDTx:  userByIDTx,
		Engine:      engine,
		Idempotency: idStack.idempotency,
		Audit:       applicationAudit,
	})
	if err != nil {
		return nil, fmt.Errorf("construct applications service: %w", err)
	}
	structureService, err := structure.NewService(structure.Config{
		DB:          handle,
		Rebind:      handle.Backend,
		Catalog:     languageCatalog,
		Engine:      engine,
		Idempotency: idStack.idempotency,
		Audit:       structureBridge,
	})
	if err != nil {
		return nil, fmt.Errorf("construct structure service: %w", err)
	}

	// The P2-005 reqscope gates. The Authenticator binds the identity (session
	// cookie or API-key bearer); the Enforcer resolves applications and
	// authorizes actions. Both fail closed when mounted without a credential.
	authenticator, err := reqscope.NewAuthenticator(idStack.service, apiKeyStore, policy)
	if err != nil {
		return nil, fmt.Errorf("construct reqscope authenticator: %w", err)
	}
	enforcer, err := reqscope.NewEnforcer(engine, appStore)
	if err != nil {
		return nil, fmt.Errorf("construct reqscope enforcer: %w", err)
	}

	applicationHandler, err := applicationapi.NewHandler(applicationsService, enforcer)
	if err != nil {
		return nil, fmt.Errorf("construct applicationapi handler: %w", err)
	}
	structureHandler, err := structureapi.NewHandler(structureService, enforcer)
	if err != nil {
		return nil, fmt.Errorf("construct structureapi handler: %w", err)
	}
	// P3-008 (SEC-004, PERF-002): wire the configurable overload controls
	// into the translation HTTP surface. The defaults permit PERF-002's
	// sustained mixed load; operators may lower any limit to shed load more
	// aggressively. The bucket idle timeout (10 minutes) bounds memory for
	// fleets of distinct subjects.
	exportSemaphore := overload.NewSemaphore(cfg.Overload.Export.MaxConcurrent)
	exportRateLimit := overload.NewBucketManager(
		cfg.Overload.Export.PerSubjectPerSecond,
		cfg.Overload.Export.PerSubjectBurst,
		10*time.Minute,
		nil,
	)
	writeRateLimit := overload.NewBucketManager(
		cfg.Overload.Write.PerSubjectPerSecond,
		cfg.Overload.Write.PerSubjectBurst,
		10*time.Minute,
		nil,
	)
	translationHandler, err := translationapi.NewHandler(translationsService, enforcer,
		translationapi.WithExportConcurrencyLimit(exportSemaphore),
		translationapi.WithExportRateLimit(exportRateLimit),
		translationapi.WithWriteRateLimit(writeRateLimit),
		translationapi.WithExportTimeout(cfg.Overload.Export.Timeout),
		translationapi.WithWriteTimeout(cfg.Overload.Write.Timeout),
		translationapi.WithMaxBulkBodyBytes(cfg.Overload.Write.MaxBodyBytes),
		translationapi.WithRetryAfterSeconds(int(cfg.Overload.RetryAfterSeconds)),
	)
	if err != nil {
		return nil, fmt.Errorf("construct translationapi handler: %w", err)
	}

	// P5-002 (RT-002, AUTH-009): the WebSocket subscription handler, mounted
	// on the same /v1 mux behind the reqscope Authenticator so subscriptions
	// enforce exactly the same authentication as the REST API.
	realtimeHandler, err := newRealtimeHandler(realtimeHub, authenticator)
	if err != nil {
		return nil, fmt.Errorf("construct realtime handler: %w", err)
	}

	// P6-003/P6-005/P6-010 (TR-003/TR-004/TR-009): the auto-translation job
	// management handler. The runner is constructed with a no-op provider
	// (Google credentials are not configured in this deployment; the port
	// pattern allows injecting the real Google provider when credentials are
	// present), a no-op eligibility checker, the in-memory job store, and a
	// no-op apply function. The port adapters allow upgrading each dependency
	// to its production implementation without changing the handler.
	autoTranslateJobStore := newInMemoryJobStore()
	autoTranslateRunner, err := autotranslate.NewRunner(
		&noopProvider{},
		&noopEligibilityChecker{},
		autoTranslateJobStore,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			return nil // no-op apply: the production ApplyFunc wires the domain store
		},
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) {
			realtimeHub.NotifyCommitted(job.ApplicationSlug)
		},
	)
	if err != nil {
		return nil, fmt.Errorf("construct auto-translate runner: %w", err)
	}
	autoTranslateHandler, err := newAutoTranslateHandler(
		autoTranslateRunner,
		autoTranslateJobStore,
		engine,
		appStore,
		idStack.idempotency,
		authenticator,
	)
	if err != nil {
		return nil, fmt.Errorf("construct auto-translate handler: %w", err)
	}

	// P7-004 (AUTH-003, OPS-004): the scoped audit reading handler. Application
	// scope requires ActionAuditRead at the application; instance scope
	// requires instance-administrator authorization. SQL-level scope filtering
	// ensures callers only see records within their granted scope.
	auditHandler, err := newAuditHandler(handle, handle.Backend, engine, appStore, authenticator)
	if err != nil {
		return nil, fmt.Errorf("construct audit handler: %w", err)
	}

	// One shared /v1 ServeMux. The application, structure, and translation
	// route templates interleave under /v1/applications/ and cannot be
	// separated into disjoint subtrees, so every package registers its
	// distinct method+path patterns on this single mux through RegisterRoutes
	// (the P2-014 mounting seam); Go's ServeMux ranks the overlapping path
	// templates by specificity. No structure DELETE or cascade route is
	// registered by any package (P7-006 owns approved DELETE activation).
	apiMux := http.NewServeMux()
	applicationHandler.RegisterRoutes(apiMux)
	structureHandler.RegisterRoutes(apiMux)
	translationHandler.RegisterRoutes(apiMux)
	realtimeHandler.RegisterRoutes(apiMux)
	autoTranslateHandler.RegisterRoutes(apiMux)
	auditHandler.RegisterRoutes(apiMux)

	// The middleware chain, outermost first:
	//  1. reqscope Authenticator — authenticates the credential (session cookie
	//     or API-key bearer) and binds the identity; unauthenticated requests
	//     fail closed with 401 before any route logic.
	//  2. CSRF for cookie-authenticated mutations — API-key bearer requests do
	//     not use the browser CSRF flow (ADR-0035 section 7), and safe-method
	//     reads need no token.
	//  3. OPS-003 instrumentation — request throughput and latency measured
	//     around the mux so route labels come from ServeMux patterns (server-
	//     defined templates), never raw user paths (redaction by construction).
	//  4. the combined /v1 mux.
	metricsRegistry := observability.NewRegistry()
	var handler http.Handler = observability.Instrument(metricsRegistry, apiMux)
	handler = csrfForCookieMutations(idStack.identityHandler, handler)
	handler = authenticator.Middleware(handler)

	// P8-006 (OPS-003): the protected Prometheus metrics endpoint, wrapped in
	// the same Authenticator so unauthenticated scrapes fail closed with 401
	// before the handler's instance-administrator authorization runs.
	metricsEndpoint, err := newMetricsHandler(metricsRegistry, engine)
	if err != nil {
		return nil, fmt.Errorf("construct metrics handler: %w", err)
	}
	var metricsHandler http.Handler = authenticator.Middleware(metricsEndpoint)

	// Construction succeeded: disarm the hub cleanup guard — the apiStack
	// now owns the hub lifecycle (close() stops it on graceful shutdown).
	hubConstructed = true

	return &apiStack{
		engine:            engine,
		authenticator:     authenticator,
		enforcer:          enforcer,
		translationBridge: translationBridge,
		realtime: &realtimeStack{
			feed:   changeFeed,
			hub:    realtimeHub,
			cancel: hubCancel,
		},
		handler:        handler,
		metrics:        metricsRegistry,
		metricsHandler: metricsHandler,
	}, nil
}

// csrfForCookieMutations wraps next with the P1-003 identity.Handler.RequireCSRF
// for cookie-authenticated MUTATIONS only (ADR-0035 section 7). Confirmed
// API-key (machine) identities bypass the browser CSRF flow; safe-method reads
// (GET/HEAD/OPTIONS) require no token; user (session-cookie) and absent
// identities have CSRF applied (fail closed). This keeps the CSRF defense on
// the browser flow without breaking machine credentials.
func csrfForCookieMutations(identityHandler *identity.Handler, next http.Handler) http.Handler {
	if identityHandler == nil {
		return next
	}
	return csrfMiddleware(identityHandler.RequireCSRF(next), next)
}

// bypassCSRF reports whether an authenticated request bypasses the browser
// CSRF flow (P2-014 round-1 MAJOR-6 M2 + Quality m3). ONLY a confirmed API-key
// (machine) identity bound by the reqscope Authenticator bypasses — machine
// credentials do not use the browser CSRF flow (ADR-0035 section 7). User
// (session-cookie) identities and absent/malformed identities do NOT bypass
// (fail closed). The decision reads the authenticated identity TYPE from the
// request context rather than raw Authorization-header presence, so a request
// carrying a stray or malformed Authorization header alongside a session
// cookie is still treated as the session flow and remains CSRF-protected.
// Extracted as a pure function so the bypass condition is unit-testable.
func bypassCSRF(identity reqscope.Identity, ok bool) bool {
	return ok && identity.Subject.Kind == authz.SubjectAPIKey
}

// csrfMiddleware applies csrfCheck to cookie-authenticated MUTATIONS and
// bypasses it for confirmed API-key identities and for safe methods. It runs
// INSIDE the reqscope Authenticator (which binds the identity to the request
// context before this middleware runs), so the identity type is read from the
// context. Extracted from csrfForCookieMutations so the method-routing and
// bypass wiring is unit-testable with fake handlers (round-1 MAJOR-6 M2).
func csrfMiddleware(csrfCheck, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			// Mutation — decide CSRF below.
		default:
			// Safe method — no CSRF token required.
			next.ServeHTTP(w, r)
			return
		}
		identity, ok := reqscope.IdentityFromContext(r.Context())
		if bypassCSRF(identity, ok) {
			next.ServeHTTP(w, r)
			return
		}
		csrfCheck.ServeHTTP(w, r)
	})
}

// close drains and stops the async TranslationBridge within the grace period
// (ADR-0037: composition roots must CloseCtx on graceful shutdown; a crash
// between commit and drain loses queued events — the accepted crash window).
func (s *apiStack) close(ctx context.Context) {
	if s.translationBridge != nil {
		if err := s.translationBridge.CloseCtx(ctx); err != nil {
			slog.Warn("translation audit bridge drain failed", "error", err)
		}
	}
	// P5-003: stop the realtime hub's background relay loop and disconnect
	// every WebSocket connection on graceful shutdown.
	if s.realtime != nil {
		s.realtime.Close()
	}
}
