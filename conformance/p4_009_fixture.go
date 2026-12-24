package conformance

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/sempeters/i18n/internal/api/structureapi"
	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/structure"
	"github.com/sempeters/i18n/internal/translations"
)

// p4_009_fixture.go bundles the full production HTTP surface the P4-009 CLI
// diff/copy/replace suites drive (make e2e SUITE=cli_diff_copy /
// cli_diff_copy_idempotency): the P2-009 surface (API-key bearer
// credentials, the reqscope Authenticator and Enforcer) PLUS the P4-003..
// P4-007 wiring the review flows need — the internal/receipts service, the
// P4-005 transactional outbox appender, and a translations.Service
// constructed with the in-transaction authorization factory (Config.EngineOn)
// whose API-key store verifies the SAME durable HMAC key the authenticator
// accepts (loaded from the secrets store exactly like the production
// composition root wires it in cmd/server/api.go) — plus the structure
// service whose environments read the CLI declares its preview basis from.
//
// The base p2_009Fixture translations service deliberately carries NO
// receipts/outbox wiring (the P2 slices never exercise the preview family),
// so this fixture builds a second, fully wired service over the same leg
// database and mounts ITS handler — the base service stays untouched for the
// sibling suites. Unlike the P4-008 SPA fixture (user sessions + CSRF), these
// suites authenticate with real API-key bearer credentials exactly like the
// P2-011 CLI suites, so the EngineOn factory MUST verify API-key subjects
// against the same HMAC key (the P4-006/P4-008 fixtures never authenticate an
// API-key subject against the apply flows and could use a fixed stand-in key;
// this fixture cannot).

// p4_009Fixture bundles the P4-009 stack over one leg database.
type p4_009Fixture struct {
	*p2_009Fixture
	reviewService    *translations.Service
	structureService *structure.Service
	receipts         *receipts.Service
	outboxReader     *outbox.Reader
}

// newP4_009Fixture builds the P2-009 surface and adds the receipts-wired
// translations service and the structure service over the same leg database
// with the leg's manual clock and deterministic ULID generator.
func newP4_009Fixture(t *testing.T, ctx *Context) *p4_009Fixture {
	t.Helper()
	base := newP2_009Fixture(t, ctx)
	bg := context.Background()
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(base.newID),
	}
	// The API-key HMAC key is loaded from the same durable secrets store the
	// base fixture provisioned, so the EngineOn factory's API-key store
	// verifies exactly the credentials the reqscope Authenticator accepts
	// (the production composition-root shape, cmd/server/api.go).
	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend, secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewSecretsStore: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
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
	// The outbox reader backs the H-4 execution counters (P4-009 fix round):
	// the durable environment-replaced event count proves an apply landed
	// exactly once — a counter a second mirror execution WOULD change, unlike
	// a value equality.
	outboxReader, err := outbox.NewReader(ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("NewReader(outbox): %v", err)
	}
	// The tx-bound authorization factory (coordinator pin 5, ADR-0055): a
	// cache-less engine per call whose every input read runs through the
	// given handle — the same shape cmd/server wires, with the SAME API-key
	// HMAC key so API-key subjects authorize inside apply transactions.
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
				domain.NewAPIKeyStore(db, ctx.Backend, apiKeyHMAC, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: base.users, DB: db},
			authz.WithClock(ctx.Clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: base.applications,
		Languages:    base.languages,
		Namespaces:   base.namespaces,
		Environments: base.environments,
		Engine:       base.engine,
		Idempotency:  base.idem,
		Receipts:     receiptService,
		Audit:        base.audit,
		EngineOn:     engineOn,
		Outbox:       outboxAppender,
		Clock:        ctx.Clock.Now,
	})
	if err != nil {
		t.Fatalf("NewService(translations, P4-009 wiring): %v", err)
	}
	structureService, err := structure.NewService(structure.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadSuiteCatalog(t),
		Engine:       base.engine,
		Idempotency:  base.idem,
		Audit:        structure.NoopAuditRecorder,
	})
	if err != nil {
		t.Fatalf("NewService(structure): %v", err)
	}
	return &p4_009Fixture{
		p2_009Fixture:    base,
		reviewService:    service,
		structureService: structureService,
		receipts:         receiptService,
		outboxReader:     outboxReader,
	}
}

// countEnvironmentReplaced returns the number of durable environment-replaced
// outbox events on the application's stream (P4-009 fix round H-4 execution
// counter). Every committed copy/exact-replace apply appends EXACTLY ONE such
// event in the same transaction as the content writes (RT-003, DFF-006), so
// the count is the execution counter: a replay, a rejected apply, or an
// expired key leaves it unchanged, and a second mirror execution would
// increment it. The read pages through the whole stream.
func (f *p4_009Fixture) countEnvironmentReplaced(t *testing.T, appSlug string) int {
	t.Helper()
	count := 0
	var afterSequence int64
	for {
		records, err := f.outboxReader.ReadStream(context.Background(), appSlug, afterSequence, outbox.MaxPageSize)
		if err != nil {
			t.Fatalf("ReadStream(outbox, %s): %v", appSlug, err)
		}
		for _, record := range records {
			if record.Type == translations.EventTypeEnvironmentReplaced {
				count++
			}
			afterSequence = record.Sequence
		}
		if len(records) < outbox.MaxPageSize {
			return count
		}
	}
}

// api builds the mounted HTTP surface for one case: the translationapi
// handler (mounting the receipts/outbox/EngineOn-wired review service) and
// the structureapi handler (the environments read the CLI declares its
// preview basis from) behind the reqscope Authenticator, with real API-key
// bearer credentials under the loopback HTTP transport mode — the same
// surface shape the P2-011 CLI suites drive, extended with the review
// family.
func (f *p4_009Fixture) api(t *testing.T, ctx *Context) http.Handler {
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
	enforcer, err := reqscope.NewEnforcer(f.engine, f.applications,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	translationHandler, err := translationapi.NewHandler(f.reviewService, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(translationapi): %v", err)
	}
	structureHandler, err := structureapi.NewHandler(f.structureService, enforcer,
		structureapi.WithClock(ctx.Clock.Now),
		structureapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler(structureapi): %v", err)
	}
	mux := http.NewServeMux()
	translationHandler.RegisterRoutes(mux)
	structureHandler.RegisterRoutes(mux)
	return authenticator.Middleware(mux)
}

// setupReviewApp creates the standard review structure (locales en+de,
// namespaces app+admin, environments dev+prod in that order — prod's
// immediate predecessor is dev) and one API key holding every scope the
// review flows need: content.read + content.write (seeding and the diff
// gate), environment.copy (the AUTH-003 copy row), and
// environment.exact-replace (the AUTH-003 exact-replace row). It returns the
// application and the raw API-key secret.
func (f *p4_009Fixture) setupReviewApp(t *testing.T, appSlug string) (domain.Application, string) {
	t.Helper()
	application, secret := f.setupAPIKey(t, appSlug,
		domain.ScopeContentRead,
		domain.ScopeContentWrite,
		domain.ScopeEnvironmentCopy,
		domain.ScopeEnvironmentExactReplace,
	)
	return application, secret
}
