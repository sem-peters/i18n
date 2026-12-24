package conformance

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/sempeters/i18n/internal/api/applicationapi"
	"github.com/sempeters/i18n/internal/api/structureapi"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/spaassets"
	"github.com/sempeters/i18n/internal/translations"
)

// p4_008_fixture.go bundles the full production HTTP surface the P4-008 SPA
// review suites drive (make e2e SUITE=spa_diff_copy /
// spa_diff_copy_idempotency): the P2-010 surface (identity login, the
// ADR-0035 §7 cookie-mutation CSRF gate, the reqscope Authenticator and
// Enforcer, the production SPA asset handler) PLUS the P4-003..P4-007 wiring
// the review flows need — the internal/receipts service, the P4-005
// transactional outbox appender, and a translations.Service constructed with
// the in-transaction authorization factory (Config.EngineOn), the receipts
// service, the outbox appender, and the leg's manual clock — the same options
// the production composition root wires (cmd/server/api.go, ADR-0055/0056).
//
// The base p2_014Fixture translations service deliberately carries NO
// receipts/outbox wiring (the P2-010 slices never exercise the preview
// family), so this fixture builds a second, fully wired service over the same
// leg database and mounts ITS handler — the base service stays untouched for
// the sibling suites.

// p4_008Fixture bundles the P4-008 stack over one leg database.
type p4_008Fixture struct {
	*p2_010Fixture
	reviewService *translations.Service
	receipts      *receipts.Service
}

// newP4_008Fixture builds the P2-010 surface and adds the receipts-wired
// translations service over the same leg database with the leg's manual
// clock and deterministic ULID generator.
func newP4_008Fixture(t *testing.T, ctx *Context) *p4_008Fixture {
	t.Helper()
	base := newP2_010Fixture(t, ctx)
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(base.newID),
	}
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	outboxAppender, err := outbox.NewAppender(ctx.DB, ctx.Backend,
		outbox.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewAppender(outbox): %v", err)
	}
	// The tx-bound authorization factory (coordinator pin 5, ADR-0055): a
	// cache-less engine per call whose every input read runs through the
	// given handle — the same shape cmd/server wires. These suites never
	// authenticate an API-key subject against the apply flows (seeding runs
	// in-process through the service with the user actor), so the fixed
	// 32-byte HMAC key never verifies a credential here.
	hmacKey := []byte("0123456789abcdef0123456789abcdef")
	engineOn := func(db domain.DBTX) *authz.Engine {
		lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := base.users.ByIDTx(ctx, db, id)
			if err != nil {
				if errors.Is(err, identity.ErrUserNotFound) {
					return domain.ExistingUser{}, domain.ErrUserNotFound
				}
				return domain.ExistingUser{}, err
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(db, ctx.Backend, lookup, storeOptions...),
				domain.NewAPIKeyStore(db, ctx.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: base.users, DB: db},
			authz.WithClock(ctx.Clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: base.appStore,
		Languages:    base.languages,
		Namespaces:   base.namespaces,
		Environments: base.environments,
		Engine:       base.engine,
		Idempotency:  base.idem,
		Receipts:     receiptService,
		Audit:        base.translationBridge,
		EngineOn:     engineOn,
		Outbox:       outboxAppender,
		Clock:        ctx.Clock.Now,
	})
	if err != nil {
		t.Fatalf("NewService(translations, P4-008 wiring): %v", err)
	}
	return &p4_008Fixture{
		p2_010Fixture: base,
		reviewService: service,
		receipts:      receiptService,
	}
}

// handler builds the complete production-style HTTP surface for one case —
// identical to p2_010Fixture.handler except the translation handler mounts
// the receipts-wired review service. The SPA assets are served from the
// generated cmd/server/spa/dist directory through os.DirFS (the exact files
// the go:embed directive packages; the suite wrapper rebuilds them from
// web/spa sources before every run).
func (f *p4_008Fixture) handler(t *testing.T, ctx *Context, spaDistDir string) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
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
	translationHandler, err := translationapi.NewHandler(f.reviewService, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(translationapi): %v", err)
	}
	apiMux := http.NewServeMux()
	applicationHandler.RegisterRoutes(apiMux)
	structureHandler.RegisterRoutes(apiMux)
	translationHandler.RegisterRoutes(apiMux)
	var apiHandler http.Handler = apiMux
	apiHandler = spaCSRFForCookieMutations(f.identityHandler, apiHandler)
	apiHandler = authenticator.Middleware(apiHandler)

	spaHandler, err := spaassets.NewHandler(os.DirFS(spaDistDir))
	if err != nil {
		t.Fatalf("spaassets.NewHandler: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /v1/auth/", f.identityHandler.Routes())
	mux.Handle("POST /v1/auth/", f.identityHandler.Routes())
	for _, method := range []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	} {
		mux.Handle(method+" /v1/", apiHandler)
	}
	mux.Handle("GET /", spaHandler)
	return mux
}
