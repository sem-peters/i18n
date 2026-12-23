package domain

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file holds the P1-009 environment benchmarks at the PERF-001 reference
// shape (benchmark/dataset.ReferenceShape: 20 ordered locales, 50 namespaces,
// 200 keys per namespace, 4 environments — 40,000 environment-local key
// inputs across the application, 10,000 of them in the projected
// environment). It covers the integrated StructureProjector.Project read path
// (uncached and revision-keyed-cached), the pure SynthesizeCells read/export
// synthesis, and the EnvironmentStore mutators, per P1-009 review round 1
// (F2, Perf minor#2). The import of benchmark/dataset is test-only, matching
// the package-level benchmark convention in namespaces_benchmark_test.go;
// dual-backend correctness evidence lives in the conformance suite, and these
// benchmarks measure the SQLite leg plus the pure synthesis.
//
// Run all environment benchmarks:
//
//	go test ./internal/domain/ -run XXX -bench Environment -benchtime 100x -benchmem
//
// Review-round-1 before/after evidence for the F2 root cause (per-call
// validation over ALL cross-environment key inputs with per-input regex):
// BenchmarkNamespaceProjectStructureReferenceShape measured 10.3ms/op and
// 8.97MB/op before the fix and 1.5ms/op and 2.0MB/op after it; the remaining
// cost is the unavoidable output construction (copying the projected
// environment's 10,000 key inputs into the projection value).

// loadBenchmarkCatalog reads and parses the normative catalog document for a
// benchmark (loadTestCatalog serves *testing.T; benchmarks carry *testing.B).
func loadBenchmarkCatalog(b *testing.B) *LanguageCatalog {
	b.Helper()
	data, err := os.ReadFile(normativeCatalogPath)
	if err != nil {
		b.Fatalf("read normative language catalog: %v", err)
	}
	catalog, err := ParseLanguageCatalog(data)
	if err != nil {
		b.Fatalf("parse normative language catalog: %v", err)
	}
	return catalog
}

// newEnvironmentBenchmarkFixture seeds one application at the reference shape
// through the REAL stores — 20 ordered locales, 50 namespaces, 4
// environments — and returns the stores, the application ID, and the
// projector under test.
func newEnvironmentBenchmarkFixture(b *testing.B, handle *contract.Handle) (*ApplicationStore, *EnvironmentStore, *LanguageStore, *NamespaceStore, *StructureProjector, string) {
	b.Helper()
	ctx := context.Background()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	environments := NewEnvironmentStore(handle.DB, handle.Backend, options...)
	languages := NewLanguageStore(handle.DB, handle.Backend, loadBenchmarkCatalog(b), options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	application, err := applications.Create(ctx, "bench-env-app", "Benchmark Application")
	if err != nil {
		b.Fatalf("create application: %v", err)
	}
	for _, locale := range dataset.ReferenceShape.LocaleSlugs() {
		if _, err := languages.Add(ctx, application.ID, locale, false); err != nil {
			b.Fatalf("seed Add locale %q: %v", locale, err)
		}
	}
	for _, slug := range dataset.ReferenceShape.NamespaceSlugs() {
		if _, err := namespaces.Add(ctx, application.ID, slug, "Namespace "+slug); err != nil {
			b.Fatalf("seed Add namespace %q: %v", slug, err)
		}
	}
	for index, slug := range dataset.ReferenceShape.EnvironmentSlugs() {
		if _, err := environments.Create(ctx, application.ID, slug, fmt.Sprintf("Environment %d", index)); err != nil {
			b.Fatalf("seed Create environment %q: %v", slug, err)
		}
	}
	projector := NewStructureProjector(environments, languages, namespaces)
	return applications, environments, languages, namespaces, projector, application.ID
}

// referenceKeyInputs builds the reference shape's 40,000 environment-local
// key inputs (4 environments x 50 namespaces x 200 keys) once per benchmark.
func referenceKeyInputs(b *testing.B) EnvironmentKeyInputs {
	b.Helper()
	shape := dataset.ReferenceShape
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
	return keys
}

// BenchmarkEnvironmentProjectReferenceShape measures the integrated
// StructureProjector.Project read path over the real stores at the reference
// shape: the environment-order read (with its folded existence check), the
// two application-set reads through the skip-check paths, and the pure
// projection over 40,000 key inputs of which 10,000 belong to the projected
// environment.
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentProjectReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentProjectReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, _, _, _, projector, applicationID := newEnvironmentBenchmarkFixture(b, handle)
	ctx := context.Background()
	keys := referenceKeyInputs(b)
	environment := dataset.ReferenceShape.EnvironmentSlug(0)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		projection, err := projector.Project(ctx, applicationID, environment, keys)
		if err != nil {
			b.Fatalf("Project: %v", err)
		}
		want := dataset.ReferenceShape.Namespaces * dataset.ReferenceShape.KeysPerNamespace
		if got := len(projection.Keys()); got != want {
			b.Fatalf("projected keys = %d, want %d", got, want)
		}
	}
}

// BenchmarkEnvironmentProjectCachedReferenceShape measures the same
// integrated read path with the optional revision-keyed descriptor cache
// enabled and warm: the application-set descriptors are served from the cache
// and only the environment-order read and the revision read hit the database.
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentProjectCachedReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentProjectCachedReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	applications, environments, languages, namespaces, _, applicationID := newEnvironmentBenchmarkFixture(b, handle)
	ctx := context.Background()
	keys := referenceKeyInputs(b)
	environment := dataset.ReferenceShape.EnvironmentSlug(0)

	// Rebuild the projector with the cache enabled over the same stores.
	projector := NewStructureProjector(environments, languages, namespaces,
		WithStructureRevisionSource(revisionSourceAdapter(applications)))
	if _, err := projector.Project(ctx, applicationID, environment, keys); err != nil {
		b.Fatalf("warm-up Project: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		projection, err := projector.Project(ctx, applicationID, environment, keys)
		if err != nil {
			b.Fatalf("Project: %v", err)
		}
		want := dataset.ReferenceShape.Namespaces * dataset.ReferenceShape.KeysPerNamespace
		if got := len(projection.Keys()); got != want {
			b.Fatalf("projected keys = %d, want %d", got, want)
		}
	}
}

// BenchmarkEnvironmentSynthesizeCellsReferenceShape measures the pure
// read/export missing-cell synthesis at the reference shape: the projected
// environment's 10,000 keys x 20 ordered locales = 200,000 synthesized cells,
// pre-grouped by namespace and pre-allocated (P1-009 review round 1, F2).
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentSynthesizeCellsReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentSynthesizeCellsReferenceShape(b *testing.B) {
	shape := dataset.ReferenceShape
	locales := mustOrderedLocales(b, shape.LocaleSlugs(), dataset.SourceLocale)
	namespaces := mustNamespaceSlugs(b, shape.NamespaceSlugs())
	keys := referenceKeyInputs(b)
	environment := EnvironmentIdentity{Slug: shape.EnvironmentSlug(0), DisplayName: "Development", Position: 0}
	projection, err := ProjectStructure(environment, locales, namespaces, keys)
	if err != nil {
		b.Fatalf("ProjectStructure: %v", err)
	}
	want := shape.Namespaces * shape.KeysPerNamespace * shape.Locales

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cells := SynthesizeCells(projection)
		if len(cells) != want {
			b.Fatalf("synthesized cells = %d, want %d", len(cells), want)
		}
	}
}

// BenchmarkEnvironmentStoreCreateReferenceShape measures one environment
// Create — the revision-row lock, the position allocation, the identity-row
// insert, and the atomic structure-revision increment — against an
// application that already holds the reference shape's 4 environments. Every
// measured iteration persists one additional uniquely named environment row,
// matching the house benchmark convention (BenchmarkNamespaceStoreAddReferenceShape).
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentStoreCreateReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentStoreCreateReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, environments, _, _, _, applicationID := newEnvironmentBenchmarkFixture(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := environments.Create(ctx, applicationID, fmt.Sprintf("env-bench-%06d", i), "Benchmark Environment"); err != nil {
			b.Fatalf("Create: %v", err)
		}
	}
}

// BenchmarkEnvironmentStoreReorderReferenceShape measures one environment
// Reorder over the reference shape's 4 environments, alternating between two
// orders so every measured iteration is a real change (set-based position
// rewrite plus the atomic structure-revision increment).
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentStoreReorderReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentStoreReorderReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, environments, _, _, _, applicationID := newEnvironmentBenchmarkFixture(b, handle)
	ctx := context.Background()
	slugs := dataset.ReferenceShape.EnvironmentSlugs()
	forward := append([]string(nil), slugs...)
	reverse := make([]string, len(slugs))
	for index := range slugs {
		reverse[index] = slugs[len(slugs)-1-index]
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		order := forward
		if i%2 == 1 {
			order = reverse
		}
		if err := environments.Reorder(ctx, applicationID, order); err != nil {
			b.Fatalf("Reorder: %v", err)
		}
	}
}

// BenchmarkEnvironmentStoreCreateRemoveRoundTripReferenceShape measures one
// environment Create+Remove round trip at the reference shape: the insert
// with position allocation, the re-linking gap close on removal, and both
// atomic structure-revision increments.
//
// Run: go test ./internal/domain/ -run XXX -bench EnvironmentStoreCreateRemoveRoundTripReferenceShape -benchtime 100x -benchmem
func BenchmarkEnvironmentStoreCreateRemoveRoundTripReferenceShape(b *testing.B) {
	handle := openBenchmarkHandle(b)
	_, environments, _, _, _, applicationID := newEnvironmentBenchmarkFixture(b, handle)
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		slug := fmt.Sprintf("env-roundtrip-%06d", i)
		if _, err := environments.Create(ctx, applicationID, slug, "Benchmark Environment"); err != nil {
			b.Fatalf("Create: %v", err)
		}
		if err := environments.Remove(ctx, applicationID, slug); err != nil {
			b.Fatalf("Remove: %v", err)
		}
	}
}
