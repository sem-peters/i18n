package translations

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file holds the P2-007 service-level ListCells benchmarks (round-2 perf
// minor 3: the repo previously benchmarked only the P2-006 domain store, not
// the authorization- and idempotency-aware service grid read). They measure
// the full ListCells path — structure reads, the repeatable-read content
// snapshot, missing-cell synthesis, the in-Go total-order sort, and the
// keyset cursor skip — on SQLite always and on PostgreSQL when
// I18N_CONFORMANCE_POSTGRES_DSN is configured, mirroring the domain benchmark
// legs. The fixture is self-contained in this file (a *testing.B variant of
// the test fixture) so it does not depend on translations_test.go helpers.
//
// Run on both backends:
//
//	go test ./internal/translations/ -run XXX -bench ListCells -benchtime 3x -benchmem
//
// These benchmarks document the round-1 F5 scalability finding: readCells
// reads the whole selected scope and sorts in Go per call, so a deep page
// costs about the same as the first page (both are O(cells)). The structural
// fix (SQL keyset pushdown) is deferred and currently unscheduled — see
// ADR-0030 decision 5.

// openBenchmarkHandle opens an isolated database on the requested backend with
// the production migrations applied. PostgreSQL is skipped when no DSN is
// configured, exactly like the test legs.
func openBenchmarkHandle(b *testing.B, backend contract.Backend) *contract.Handle {
	b.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: b.TempDir()})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			b.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: dsn})
	default:
		b.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		b.Fatalf("open isolated %s: %v", backend, err)
	}
	b.Cleanup(func() {
		if err := handle.Close(); err != nil {
			b.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		b.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// loadBenchmarkCatalog loads the normative language catalog for the fixture.
func loadBenchmarkCatalog(b *testing.B) *domain.LanguageCatalog {
	b.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		b.Fatal("resolve benchmark source path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file))) // internal/translations/ -> repository root
	data, err := os.ReadFile(filepath.Join(root, "docs", "contract", "language-catalog-v1.json"))
	if err != nil {
		b.Fatalf("read language catalog: %v", err)
	}
	catalog, err := domain.ParseLanguageCatalog(data)
	if err != nil {
		b.Fatalf("parse language catalog: %v", err)
	}
	return catalog
}

// benchFixture is the *testing.B service fixture: the full P2-007 stack plus
// the application, a read-granted actor, and the domain store used to seed
// cells directly (bypassing idempotency so seeding is not the measured path).
type benchFixture struct {
	service *Service
	store   *domain.TranslationStore
	app     domain.Application
	actor   Actor
}

// newBenchFixture builds the full service over the handle and creates one
// application (en+de locales, app+admin namespaces, dev+prod environments)
// with a user holding application-scope content.read.
func newBenchFixture(b *testing.B, handle *contract.Handle) *benchFixture {
	b.Helper()
	bg := context.Background()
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
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, loadBenchmarkCatalog(b), storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	store := domain.NewTranslationStore(handle.DB, handle.Backend, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		b.Fatalf("NewService(idempotency): %v", err)
	}
	service, err := NewService(Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        &recordingAuditLog{},
	})
	if err != nil {
		b.Fatalf("NewService: %v", err)
	}

	application, err := applications.Create(bg, "bench-app", "Benchmark Application")
	if err != nil {
		b.Fatalf("Create application: %v", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := languages.Add(bg, application.ID, locale, false); err != nil {
			b.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := namespaces.Add(bg, application.ID, slug, "Name "+slug); err != nil {
			b.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := environments.Create(bg, application.ID, slug, "Name "+slug); err != nil {
			b.Fatalf("Create environment %q: %v", slug, err)
		}
	}
	user, err := users.Create(bg, "bench@example.com", "Bench User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		b.Fatalf("Create user: %v", err)
	}
	if _, err := grants.Grant(bg, application.ID, user.ID, domain.Scope("content.read")); err != nil {
		b.Fatalf("Grant content.read: %v", err)
	}
	return &benchFixture{
		service: service,
		store:   store,
		app:     application,
		actor:   Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}},
	}
}

// seedGrid writes keysPerNamespace keys x two locales (en, de) into the "app"
// namespace directly through the domain store, so seeding is not measured.
func (f *benchFixture) seedGrid(b *testing.B, keysPerNamespace int) {
	b.Helper()
	bg := context.Background()
	for i := 0; i < keysPerNamespace; i++ {
		key := fmt.Sprintf("key.%04d", i)
		for _, locale := range []string{"en", "de"} {
			if _, err := f.store.PutValue(bg, f.app.ID, "dev", "app", key, locale, "value-"+locale); err != nil {
				b.Fatalf("seed PutValue %s/%s: %v", key, locale, err)
			}
		}
	}
}

// benchmarkBackends runs body on SQLite always and PostgreSQL when configured.
func benchmarkBackends(b *testing.B, body func(b *testing.B, f *benchFixture)) {
	b.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		b.Run(backend.String(), func(b *testing.B) {
			handle := openBenchmarkHandle(b, backend)
			body(b, newBenchFixture(b, handle))
		})
	}
}

// BenchmarkListCellsFirstPage measures a first-page grid read (limit 100) over
// a seeded grid, the common ListCells case.
func BenchmarkListCellsFirstPage(b *testing.B) {
	benchmarkBackends(b, func(b *testing.B, f *benchFixture) {
		f.seedGrid(b, 300) // 300 keys x 2 locales = 600 cells in "app"
		bg := context.Background()
		filter := CellFilter{EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en"}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			page, err := f.service.ListCells(bg, f.actor, f.app.Slug, filter, "", 100)
			if err != nil {
				b.Fatalf("ListCells: %v", err)
			}
			if len(page.Cells) != 100 {
				b.Fatalf("first page returned %d cells, want 100", len(page.Cells))
			}
		}
	})
}

// BenchmarkListCellsDeepPage measures a page fetched from a cursor deep into
// the grid. Per round-1 F5 this costs about the same as the first page because
// readCells reads and sorts the whole selected scope per call; the benchmark
// documents that O(cells) behavior pending the unscheduled keyset pushdown.
func BenchmarkListCellsDeepPage(b *testing.B) {
	benchmarkBackends(b, func(b *testing.B, f *benchFixture) {
		f.seedGrid(b, 300)
		bg := context.Background()
		filter := CellFilter{EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en"}

		// Advance a cursor ~halfway into the grid during setup (not measured).
		cursor := ""
		for page := 0; page < 2; page++ {
			p, err := f.service.ListCells(bg, f.actor, f.app.Slug, filter, cursor, 100)
			if err != nil {
				b.Fatalf("setup paginate: %v", err)
			}
			cursor = p.NextCursor
		}
		if cursor == "" {
			b.Fatal("setup did not produce a deep cursor")
		}

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			page, err := f.service.ListCells(bg, f.actor, f.app.Slug, filter, cursor, 100)
			if err != nil {
				b.Fatalf("ListCells deep page: %v", err)
			}
			if len(page.Cells) == 0 {
				b.Fatal("deep page returned no cells")
			}
		}
	})
}
