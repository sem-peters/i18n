package domain

import (
	"context"
	"fmt"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file holds the P1-008 namespace benchmarks at the PERF-001 reference
// shape (benchmark/dataset.ReferenceShape: 50 namespaces per application, 20
// ordered locales, 200 keys per namespace, 4 environments). The import of
// benchmark/dataset is test-only: the architecture import-graph guard
// excludes test imports from the production graph, and dataset imports no
// i18n packages, so no cycle exists. Dual-backend correctness evidence lives
// in the conformance suite; these benchmarks measure the SQLite leg plus the
// pure projector, matching the package-level benchmark convention
// (BenchmarkLoginRateLimiterAtCap in internal/identity).
//
// Run all namespace benchmarks:
//
//	go test ./internal/domain/ -run XXX -bench Namespace -benchtime 1000x

// openBenchmarkHandle opens an isolated SQLite database with the production
// migrations applied for a benchmark. Benchmarks use *testing.B, so this
// mirrors the *testing.T helper openTestDB for the SQLite leg only.
func openBenchmarkHandle(b *testing.B) *contract.Handle {
	b.Helper()
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:   contract.BackendSQLite,
		Directory: b.TempDir(),
	})
	if err != nil {
		b.Fatalf("open isolated sqlite: %v", err)
	}
	b.Cleanup(func() {
		if err := handle.Close(); err != nil {
			b.Errorf("close handle: %v", err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		b.Fatalf("migrate: %v", err)
	}
	return handle
}

// newBenchmarkStores builds the application and namespace stores over the
// benchmark handle with a manual clock and deterministic ID generator, and
// seeds one application holding the reference shape's 50 namespaces.
func newBenchmarkStores(b *testing.B, handle *contract.Handle) (*ApplicationStore, *NamespaceStore, string) {
	b.Helper()
	ctx := context.Background()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	application, err := applications.Create(ctx, "bench-app", "Benchmark Application")
	if err != nil {
		b.Fatalf("create application: %v", err)
	}
	for _, slug := range dataset.ReferenceShape.NamespaceSlugs() {
		if _, err := namespaces.Add(ctx, application.ID, slug, "Namespace "+slug); err != nil {
			b.Fatalf("seed Add(%q): %v", slug, err)
		}
	}
	return applications, namespaces, application.ID
}

// BenchmarkNamespaceStoreNamespaceSlugsReferenceShape measures the
// NamespacePort read — listing the application's namespace rows and building
// the ASCII-sorted NamespaceSlugs descriptor — with the reference shape's 50
// application-owned namespaces already persisted.
//
// Run: go test ./internal/domain/ -run XXX -bench NamespaceSlugsReferenceShape -benchtime 1000x
func BenchmarkNamespaceStoreNamespaceSlugsReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, namespaces, applicationID := newBenchmarkStores(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		descriptor, err := namespaces.NamespaceSlugs(ctx, applicationID)
		if err != nil {
			b.Fatalf("NamespaceSlugs: %v", err)
		}
		if descriptor.Len() != dataset.ReferenceNamespaces {
			b.Fatalf("NamespaceSlugs Len() = %d, want %d", descriptor.Len(), dataset.ReferenceNamespaces)
		}
	}
}

// BenchmarkNamespaceStoreAddReferenceShape measures one namespace Add — the
// application-owned row insert plus the atomic structure-revision increment —
// against an application that already holds the reference shape's 50
// namespaces. Every measured iteration persists one additional uniquely
// named namespace row.
//
// Run: go test ./internal/domain/ -run XXX -bench NamespaceStoreAddReferenceShape -benchtime 1000x
func BenchmarkNamespaceStoreAddReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, namespaces, applicationID := newBenchmarkStores(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := namespaces.Add(ctx, applicationID, fmt.Sprintf("ns-bench-%06d", i), "Benchmark Namespace"); err != nil {
			b.Fatalf("Add: %v", err)
		}
	}
}

// BenchmarkNamespaceProjectStructureReferenceShape measures the pure
// virtual-only projector at the reference shape: 20 ordered locales, 50
// ASCII-sorted namespaces, and 40,000 environment-local key inputs (4
// environments x 50 namespaces x 200 keys), projecting one environment so the
// measured cost includes full input validation and environment filtering.
//
// Run: go test ./internal/domain/ -run XXX -bench NamespaceProjectStructureReferenceShape -benchtime 100x
func BenchmarkNamespaceProjectStructureReferenceShape(b *testing.B) {
	shape := dataset.ReferenceShape
	locales, err := NewOrderedLocales(shape.LocaleSlugs(), dataset.SourceLocale)
	if err != nil {
		b.Fatalf("NewOrderedLocales: %v", err)
	}
	namespaces, err := NewNamespaceSlugs(shape.NamespaceSlugs())
	if err != nil {
		b.Fatalf("NewNamespaceSlugs: %v", err)
	}
	inputs := make([]EnvironmentLocalKeyInput, 0, shape.Environments*shape.Namespaces*shape.KeysPerNamespace)
	for _, environment := range shape.EnvironmentSlugs() {
		for _, namespace := range shape.NamespaceSlugs() {
			for keyIndex := 0; keyIndex < shape.KeysPerNamespace; keyIndex++ {
				inputs = append(inputs, EnvironmentLocalKeyInput{
					EnvironmentSlug: environment,
					NamespaceSlug:   namespace,
					Key:             fmt.Sprintf("key.%04d", keyIndex),
				})
			}
		}
	}
	keys, err := NewEnvironmentKeyInputs(inputs)
	if err != nil {
		b.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	environment := EnvironmentIdentity{Slug: shape.EnvironmentSlug(0), DisplayName: "Development", Position: 0}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		projection, err := ProjectStructure(environment, locales, namespaces, keys)
		if err != nil {
			b.Fatalf("ProjectStructure: %v", err)
		}
		want := shape.Namespaces * shape.KeysPerNamespace
		if got := len(projection.Keys()); got != want {
			b.Fatalf("projected keys = %d, want %d", got, want)
		}
	}
}
