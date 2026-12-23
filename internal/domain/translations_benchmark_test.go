package domain

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file holds the P2-006 translation store benchmarks (review round 2,
// perf m2), including the F1 verification benchmark: a 10,000-item atomic
// bulk upsert must complete in well under a second on PostgreSQL (the
// row-by-row implementation measured 7.83s per batch there). Benchmarks run
// on SQLite always and on PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is
// configured, mirroring the domain test legs.
//
// Run all translation benchmarks on both backends:
//
//	go test ./internal/domain/ -run XXX -bench Translation -benchtime 3x -benchmem

// openTranslationBenchmarkHandle opens an isolated database on the requested
// backend with the production migrations applied. PostgreSQL is skipped when
// no DSN is configured, exactly like the test legs.
func openTranslationBenchmarkHandle(b *testing.B, backend contract.Backend) *contract.Handle {
	b.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{
			Backend:   contract.BackendSQLite,
			Directory: b.TempDir(),
		})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			b.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{
			Backend: contract.BackendPostgreSQL,
			DSN:     dsn,
		})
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

// newTranslationBenchmarkFixture seeds one application with languages en/de,
// namespaces app/admin, and environments dev/prod through the real stores.
func newTranslationBenchmarkFixture(b *testing.B, handle *contract.Handle) (*translationFixture, string) {
	b.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	fixture := &translationFixture{
		applications: NewApplicationStore(handle.DB, handle.Backend, options...),
		environments: NewEnvironmentStore(handle.DB, handle.Backend, options...),
		languages:    NewLanguageStore(handle.DB, handle.Backend, loadBenchmarkCatalog(b), options...),
		namespaces:   NewNamespaceStore(handle.DB, handle.Backend, options...),
		translations: NewTranslationStore(handle.DB, handle.Backend, options...),
		clock:        clock,
	}
	ctx := context.Background()
	application, err := fixture.applications.Create(ctx, "bench-translation-app", "Benchmark Application")
	if err != nil {
		b.Fatalf("create application: %v", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(ctx, application.ID, locale, false); err != nil {
			b.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := fixture.namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
			b.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := fixture.environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
			b.Fatalf("Create environment %q: %v", slug, err)
		}
	}
	return fixture, application.ID
}

// translationBenchmarkBackends runs body on SQLite always and PostgreSQL when
// configured.
func translationBenchmarkBackends(b *testing.B, body func(b *testing.B, handle *contract.Handle)) {
	b.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		b.Run(backend.String(), func(b *testing.B) {
			handle := openTranslationBenchmarkHandle(b, backend)
			body(b, handle)
		})
	}
}

// bulkBenchmarkItems builds n items with keys unique to the given iteration
// so every measured op is a fresh-insert batch.
func bulkBenchmarkItems(iteration, n int) []BulkUpsertItem {
	items := make([]BulkUpsertItem, 0, n)
	for index := 0; index < n; index++ {
		items = append(items, BulkUpsertItem{
			NamespaceSlug: "app",
			Key:           fmt.Sprintf("b%d-k%05d", iteration, index),
			Locale:        "en",
			Value:         fmt.Sprintf("value-%d-%d", iteration, index),
		})
	}
	return items
}

// BenchmarkTranslationBulkUpsert10KFresh is the F1 verification benchmark: a
// 10,000-item atomic bulk upsert of fresh keys. The review-round-1
// row-by-row implementation measured 7.83s per batch on PostgreSQL; the
// set-based implementation must stay well under one second.
func BenchmarkTranslationBulkUpsert10KFresh(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", bulkBenchmarkItems(iteration, MaxBulkUpsertValues)); err != nil {
				b.Fatalf("BulkUpsert: %v", err)
			}
		}
	})
}

// BenchmarkTranslationBulkUpsert10KMixed measures a 10,000-item batch over
// existing keys where half the bytes are identical (no-ops) and half change
// (version-incrementing updates) — the actual-change comparison path.
func BenchmarkTranslationBulkUpsert10KMixed(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		seed := bulkBenchmarkItems(0, MaxBulkUpsertValues)
		if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", seed); err != nil {
			b.Fatalf("seed BulkUpsert: %v", err)
		}
		// Half the items keep their seeded bytes (no-ops); the other half
		// alternate between two distinct values every iteration, so EVERY
		// measured iteration — including the first — exercises the mixed
		// path: half the batch changes, half is identical (review round 3,
		// ux minor 2: the previous flip-back loop made iteration 1 measure
		// an all-no-op batch instead).
		mixed := make([]BulkUpsertItem, len(seed))
		copy(mixed, seed)
		alternate := make([]string, len(seed))
		for index := range seed {
			alternate[index] = seed[index].Value + "-changed"
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			for index := 0; index < len(mixed); index += 2 {
				if iteration%2 == 0 {
					mixed[index].Value = alternate[index]
				} else {
					mixed[index].Value = seed[index].Value
				}
			}
			if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", mixed); err != nil {
				b.Fatalf("BulkUpsert: %v", err)
			}
		}
	})
}

// BenchmarkTranslationBulkUpsert10KNoOp measures the OVERSIZED all-no-op
// re-run via the lock-first path (review round 3, MAJOR-B): a 10,000-item
// batch exceeds preCheckMaxItems, so the pre-check is skipped and an
// identical re-run costs the revision-row lock plus its set-based reads under
// it — writing nothing and advancing no revision. The <=preCheckMaxItems
// pre-check fast path is measured by BenchmarkTranslationBulkUpsert2KNoOp.
func BenchmarkTranslationBulkUpsert10KNoOp(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		items := bulkBenchmarkItems(0, MaxBulkUpsertValues)
		if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", items); err != nil {
			b.Fatalf("seed BulkUpsert: %v", err)
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", items); err != nil {
				b.Fatalf("BulkUpsert: %v", err)
			}
		}
	})
}

// BenchmarkTranslationBulkUpsert2KNoOp measures the all-no-op PRE-CHECK fast
// path (review round 3, MAJOR-B): a batch of exactly preCheckMaxItems items
// still gets the single-statement pre-check, so an identical re-run costs
// exactly one read statement — no transaction, no lock, no dead tuple.
func BenchmarkTranslationBulkUpsert2KNoOp(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		items := bulkBenchmarkItems(0, preCheckMaxItems)
		if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", items); err != nil {
			b.Fatalf("seed BulkUpsert: %v", err)
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", items); err != nil {
				b.Fatalf("BulkUpsert: %v", err)
			}
		}
	})
}

// BenchmarkTranslationBulkUpsert10KManyNamespaces is the round-3 MAJOR-A
// verification benchmark: 10,000 items spread across 500 namespaces (20 keys
// each). Statement count must scale with the item count (globally chunked
// reads), not with the namespace count — the round-2 per-namespace reads
// needed 1,517 statements and 1.69 s here.
func BenchmarkTranslationBulkUpsert10KManyNamespaces(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		const namespaces = 500
		for index := 0; index < namespaces; index++ {
			if _, err := fixture.namespaces.Add(ctx, applicationID, fmt.Sprintf("ns%04d", index), "Namespace"); err != nil {
				b.Fatalf("Add namespace: %v", err)
			}
		}
		items := make([]BulkUpsertItem, 0, MaxBulkUpsertValues)
		for index := 0; index < MaxBulkUpsertValues; index++ {
			items = append(items, BulkUpsertItem{
				NamespaceSlug: fmt.Sprintf("ns%04d", index%namespaces),
				Key:           fmt.Sprintf("k%05d", index/namespaces),
				Locale:        "en",
				Value:         fmt.Sprintf("v%d", index),
			})
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			for index := range items {
				items[index].Value = fmt.Sprintf("v%d-%d", index, iteration)
			}
			if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", items); err != nil {
				b.Fatalf("BulkUpsert: %v", err)
			}
		}
	})
}

// BenchmarkTranslationPutValue measures the single-value write path,
// including the identical-byte no-op pre-check.
func BenchmarkTranslationPutValue(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, err := fixture.translations.PutValue(ctx, applicationID, "dev", "app", fmt.Sprintf("k%06d", iteration), "en", "v"); err != nil {
				b.Fatalf("PutValue: %v", err)
			}
		}
	})
}

// BenchmarkTranslationPutValueNoOp measures the identical-byte no-op path
// (review round 2, F5): one pre-check read, no transaction, no lock.
func BenchmarkTranslationPutValueNoOp(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		if _, err := fixture.translations.PutValue(ctx, applicationID, "dev", "app", "k", "en", "v"); err != nil {
			b.Fatalf("seed PutValue: %v", err)
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, err := fixture.translations.PutValue(ctx, applicationID, "dev", "app", "k", "en", "v"); err != nil {
				b.Fatalf("PutValue: %v", err)
			}
		}
	})
}

// BenchmarkTranslationGetValue measures the skip-check read path (review
// round 2, perf m1): a present value costs one round trip.
func BenchmarkTranslationGetValue(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		if _, err := fixture.translations.PutValue(ctx, applicationID, "dev", "app", "k", "en", "v"); err != nil {
			b.Fatalf("seed PutValue: %v", err)
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			if _, present, err := fixture.translations.GetValue(ctx, applicationID, "dev", "app", "k", "en"); err != nil || !present {
				b.Fatalf("GetValue = present %t, err %v", present, err)
			}
		}
	})
}

// BenchmarkTranslationListValues measures the namespace value listing over
// 10,000 stored values.
func BenchmarkTranslationListValues(b *testing.B) {
	translationBenchmarkBackends(b, func(b *testing.B, handle *contract.Handle) {
		fixture, applicationID := newTranslationBenchmarkFixture(b, handle)
		ctx := context.Background()
		if _, err := fixture.translations.BulkUpsert(ctx, applicationID, "dev", bulkBenchmarkItems(0, MaxBulkUpsertValues)); err != nil {
			b.Fatalf("seed BulkUpsert: %v", err)
		}
		b.ResetTimer()
		for iteration := 0; iteration < b.N; iteration++ {
			values, err := fixture.translations.ListValues(ctx, applicationID, "dev", "app")
			if err != nil {
				b.Fatalf("ListValues: %v", err)
			}
			if len(values) != MaxBulkUpsertValues {
				b.Fatalf("ListValues returned %d values, want %d", len(values), MaxBulkUpsertValues)
			}
		}
	})
}
