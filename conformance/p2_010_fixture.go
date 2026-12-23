package conformance

import (
	"net/http"
	"os"
	"testing"

	"github.com/sempeters/i18n/internal/api/applicationapi"
	"github.com/sempeters/i18n/internal/api/structureapi"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/spaassets"
)

// p2_010Fixture bundles the full production HTTP surface the SPA drives
// (P2-010): the P2-014 stack (identity service, domain stores, authorization
// engine, idempotency primitive, translations/applications/structure services
// and their API handlers on one shared /v1 mux) PLUS the P1-003 identity HTTP
// routes (POST /v1/auth/login, GET /v1/auth/csrf), the ADR-0035 section 7 CSRF
// gate for cookie-authenticated mutations, and the production SPA asset
// handler (internal/spaassets) serving the generated bundle — exactly the
// cmd/server composition-root mounting (cmd/server/http.go newRouteMuxWithAPI
// and cmd/server/api.go newAPIStack/csrfForCookieMutations).
//
// The SPA assets are served from the generated cmd/server/spa/dist directory
// through os.DirFS rather than the embed.FS: the bytes are the exact files
// the go:embed directive packages (cmd/server/spa's own tests pin the embed to
// the same directory), and the suite wrapper rebuilds them from web/spa
// sources before every run (npm --prefix web run build:embedded), so the
// driver always exercises the current production bundle.
type p2_010Fixture struct {
	*p2_014Fixture
	identityHandler *identity.Handler
}

// newP2_010Fixture builds the P2-014 stack and adds the identity HTTP layer
// with the leg's manual clock and a generous login rate limit (the suites
// log in repeatedly and never exercise throttling).
func newP2_010Fixture(t *testing.T, ctx *Context) *p2_010Fixture {
	t.Helper()
	base := newP2_014Fixture(t, ctx)
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(generousRateLimit(), ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(base.identity, policy, limiter,
		identity.WithHandlerClock(ctx.Clock.Now),
		identity.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(identity): %v", err)
	}
	return &p2_010Fixture{p2_014Fixture: base, identityHandler: handler}
}

// spaCSRFForCookieMutations mirrors cmd/server's csrfForCookieMutations
// (ADR-0035 section 7): safe-method reads need no token; confirmed API-key
// (machine) identities bypass the browser CSRF flow; every other mutation —
// session-cookie and absent identities alike — must pass RequireCSRF (fail
// closed). It runs INSIDE the reqscope Authenticator so the identity type is
// read from the request context.
func spaCSRFForCookieMutations(identityHandler *identity.Handler, next http.Handler) http.Handler {
	csrfCheck := identityHandler.RequireCSRF(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			next.ServeHTTP(w, r)
			return
		}
		identity, ok := reqscope.IdentityFromContext(r.Context())
		if ok && identity.Subject.Kind == authz.SubjectAPIKey {
			next.ServeHTTP(w, r)
			return
		}
		csrfCheck.ServeHTTP(w, r)
	})
}

// handler builds the complete production-style HTTP surface for one case:
// identity routes under /v1/auth/, the combined /v1 API behind the reqscope
// Authenticator and the cookie-mutation CSRF gate, and the SPA asset handler
// at GET / with its client-route fallback — the exact mounting shape of
// cmd/server/http.go newRouteMuxWithAPI.
func (f *p2_010Fixture) handler(t *testing.T, ctx *Context, spaDistDir string) http.Handler {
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
	translationHandler, err := translationapi.NewHandler(f.translationsService, enforcer,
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
