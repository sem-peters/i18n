package reference

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
)

// Fixture is the real product stack of one benchmark leg, constructed exactly
// the way the production composition root (cmd/server/api.go) and the P4-006
// conformance fixture wire it: the domain stores, the authorization engine
// plus the tx-bound cache-less EngineOn factory (coordinator pin 5), the
// shared idempotency primitive, the receipts service, the transactional outbox
// appender/reader, and the translations service — over the leg's real database
// handle with the REAL clock and REAL random ULIDs (a performance benchmark
// must not run on a manual clock). The optional ApplyTxHooks carry the P4-010
// write-lock instrumentation (ADR-0059).
type Fixture struct {
	Handle       *contract.Handle
	Backend      contract.Backend
	Clock        func() time.Time
	ULIDs        *ULIDGenerator
	Users        *identity.UserStore
	Applications *domain.ApplicationStore
	Grants       *domain.GrantStore
	Languages    *domain.LanguageStore
	Namespaces   *domain.NamespaceStore
	Environments *domain.EnvironmentStore
	Translations *domain.TranslationStore
	Engine       *authz.Engine
	Idem         *idempotency.Service
	Receipts     *receipts.Service
	Outbox       *outbox.Appender
	OutboxRead   *outbox.Reader
	Service      *translations.Service

	Application domain.Application
	User        identity.User
	Actor       translations.Actor
}

// FixtureOptions configures NewFixture.
type FixtureOptions struct {
	// LanguageCatalogPath is docs/contract/language-catalog-v1.json.
	LanguageCatalogPath string
	// ApplyTxHooks is the P4-010 write-lock instrumentation (nil allowed).
	ApplyTxHooks contract.TxHooks
}

// NewFixture builds the full real stack over an already-migrated handle.
func NewFixture(handle *contract.Handle, options FixtureOptions) (*Fixture, error) {
	if handle == nil {
		return nil, fmt.Errorf("reference: nil handle")
	}
	clock := func() time.Time { return time.Now().UTC() }
	ulids := NewULIDGenerator()
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{
		domain.WithClock(clock),
		domain.WithIDGenerator(newID),
	}

	catalogData, err := os.ReadFile(options.LanguageCatalogPath)
	if err != nil {
		return nil, fmt.Errorf("reference: read language catalog: %w", err)
	}
	catalog, err := domain.ParseLanguageCatalog(catalogData)
	if err != nil {
		return nil, fmt.Errorf("reference: parse language catalog: %w", err)
	}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock),
		identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByIDTx(ctx, dbOf(handle), id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, catalog, storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	translationStore := domain.NewTranslationStore(handle.DB, handle.Backend, storeOptions...)

	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock),
	)
	// The tx-bound cache-less authorization factory (coordinator pin 5,
	// ADR-0055): every input read runs through the given handle.
	hmacKey := []byte("0123456789abcdef0123456789abcdef") // fixed benchmark HMAC key; no API-key subject is used
	engineOn := func(db domain.DBTX) *authz.Engine {
		txLookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := users.ByIDTx(ctx, db, id)
			if err != nil {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(db, handle.Backend, txLookup, storeOptions...),
				domain.NewAPIKeyStore(db, handle.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: users, DB: db},
			authz.WithClock(clock),
		)
	}
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock))
	if err != nil {
		return nil, fmt.Errorf("reference: idempotency service: %w", err)
	}
	receiptService, err := receipts.NewService(handle.DB, handle.Backend,
		receipts.WithServiceClock(clock))
	if err != nil {
		return nil, fmt.Errorf("reference: receipts service: %w", err)
	}
	outboxAppender, err := outbox.NewAppender(handle.DB, handle.Backend, outbox.WithClock(clock))
	if err != nil {
		return nil, fmt.Errorf("reference: outbox appender: %w", err)
	}
	outboxReader, err := outbox.NewReader(handle.DB, handle.Backend)
	if err != nil {
		return nil, fmt.Errorf("reference: outbox reader: %w", err)
	}
	service, err := translations.NewService(translations.Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Receipts:     receiptService,
		EngineOn:     engineOn,
		Outbox:       outboxAppender,
		Clock:        clock,
		ApplyTxHooks: options.ApplyTxHooks,
	})
	if err != nil {
		return nil, fmt.Errorf("reference: translations service: %w", err)
	}
	return &Fixture{
		Handle:       handle,
		Backend:      handle.Backend,
		Clock:        clock,
		ULIDs:        ulids,
		Users:        users,
		Applications: applications,
		Grants:       grants,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Translations: translationStore,
		Engine:       engine,
		Idem:         idem,
		Receipts:     receiptService,
		Outbox:       outboxAppender,
		OutboxRead:   outboxReader,
		Service:      service,
	}, nil
}

// dbOf returns the pool handle for lookup closures that need a DBTX.
func dbOf(handle *contract.Handle) domain.DBTX {
	return handle.DB
}

// SetupStructure creates the leg application structure: the application, the
// shape locales in order, the shape namespaces, the shape environments in
// order, the benchmark user, and the grants the two apply flows need
// (content.read, content.write, environment.copy, environment.exact-replace).
func (f *Fixture) SetupStructure(ctx context.Context, shape LegShape) error {
	application, err := f.Applications.Create(ctx, shape.AppSlug, "Reference Application")
	if err != nil {
		return fmt.Errorf("reference: create application: %w", err)
	}
	f.Application = application
	for _, locale := range shape.Locales {
		if _, err := f.Languages.Add(ctx, application.ID, locale, false); err != nil {
			return fmt.Errorf("reference: add locale %q: %w", locale, err)
		}
	}
	for _, slug := range shape.NamespaceSlugs {
		if _, err := f.Namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
			return fmt.Errorf("reference: add namespace %q: %w", slug, err)
		}
	}
	for _, slug := range shape.EnvironmentSlugs {
		if _, err := f.Environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
			return fmt.Errorf("reference: create environment %q: %w", slug, err)
		}
	}
	user, err := f.Users.Create(ctx, "benchmark@example.test", "Benchmark User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		return fmt.Errorf("reference: create user: %w", err)
	}
	f.User = user
	f.Actor = translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
	for _, scope := range []domain.Scope{
		domain.ScopeContentRead,
		domain.ScopeContentWrite,
		domain.ScopeEnvironmentCopy,
		domain.ScopeEnvironmentExactReplace,
	} {
		if _, err := f.Grants.Grant(ctx, application.ID, user.ID, scope); err != nil {
			return fmt.Errorf("reference: grant %q: %w", scope, err)
		}
	}
	return nil
}

// BindExisting re-binds the fixture to the restored working database: the
// application, user and actor are read back from the restored state (the
// snapshot carries them), so every run's service operates on the restored
// working handle.
func (f *Fixture) BindExisting(ctx context.Context, appSlug string) error {
	application, err := f.Applications.BySlug(ctx, appSlug)
	if err != nil {
		return fmt.Errorf("reference: bind application: %w", err)
	}
	f.Application = application
	user, err := f.Users.ByEmail(ctx, "benchmark@example.test")
	if err != nil {
		return fmt.Errorf("reference: bind user: %w", err)
	}
	f.User = user
	f.Actor = translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
	return nil
}

// LanguageCatalogPathDefault resolves the normative language catalog relative
// to the repository root (the working directory of the benchmark command).
func LanguageCatalogPathDefault(root string) string {
	return filepath.Join(root, "docs", "contract", "language-catalog-v1.json")
}
