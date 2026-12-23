package domain

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file covers the P1-009 linear environment store primitives in
// `make test` (DOM-006, DOM-011): ordered creation and insertion, re-linking
// removal, reorder without value changes, immediate-predecessor resolution at
// execution time, the EnvironmentLinearOrder port descriptor, display-name
// mutation, structure-revision/export-hash scope, atomicity, the ambient
// transaction pattern, cross-application isolation, and the zero-row new
// environment catalog. The integrated projection acceptance and missing-cell
// synthesis live in environments_projection_test.go; route absence is pinned
// by absence_test.go (TestNoPublicEndpointSurface now includes
// EnvironmentStore and StructureProjector); concurrent operation safety is
// proven in environments_concurrency_test.go.
//
// Per the P1-009 plan text, acceptance remains structure-only: no
// translation values are implemented (P2-006 scope), no confirmed cascading
// deletion (P1-010), and no public endpoint (P2-014).

// environmentFixture bundles the domain stores for the P1-009 tests over one
// handle with a shared manual clock and deterministic ID generator. The
// integrated projector wires the REAL P1-007/P1-008/P1-009 stores into the
// consumer ports — the first integrated acceptance uses no synthetic port.
type environmentFixture struct {
	applications *ApplicationStore
	environments *EnvironmentStore
	languages    *LanguageStore
	namespaces   *NamespaceStore
	projector    *StructureProjector
	clock        *testutil.ManualClock
}

// newEnvironmentFixture builds every store over the handle with the shared
// manual clock, the normative catalog, and the deterministic ID generator.
func newEnvironmentFixture(t *testing.T, handle *contract.Handle) *environmentFixture {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	environments := NewEnvironmentStore(handle.DB, handle.Backend, options...)
	languages := NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	return &environmentFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		projector:    NewStructureProjector(environments, languages, namespaces),
		clock:        clock,
	}
}

// createApplication creates an application through the domain store.
func (f *environmentFixture) createApplication(t *testing.T, slug string) Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// assertStructureRevision reads the application structure revision and
// compares it with the wanted value.
func (f *environmentFixture) assertStructureRevision(t *testing.T, applicationID string, want int64) {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if revisions.StructureRevision != want {
		t.Errorf("structure revision = %d, want %d", revisions.StructureRevision, want)
	}
}

// orderSlugs returns the application's environment slugs in ascending linear
// order through the EnvironmentPort descriptor.
func (f *environmentFixture) orderSlugs(t *testing.T, applicationID string) []string {
	t.Helper()
	order, err := f.environments.EnvironmentOrder(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	var slugs []string
	for _, environment := range order.Environments() {
		slugs = append(slugs, environment.Slug)
	}
	return slugs
}

// assertOrder asserts the application's exact linear environment order.
func (f *environmentFixture) assertOrder(t *testing.T, applicationID string, want []string) {
	t.Helper()
	if got := f.orderSlugs(t, applicationID); !reflect.DeepEqual(got, want) {
		t.Errorf("environment order = %v, want %v", got, want)
	}
}

// projectionStructureHash returns the published export-structure hash over
// the projection's declared ordered locale list and namespace set — the
// DOM-011 hash input.
func projectionStructureHash(t *testing.T, projection StructureProjection) string {
	t.Helper()
	hash, err := canonical.ExportStructureHash(projection.Locales.Locales(), projection.Namespaces.Slugs())
	if err != nil {
		t.Fatalf("ExportStructureHash: %v", err)
	}
	return hash
}

// testingTB is the shared surface of *testing.T and *testing.B, so fixture
// helpers serve both unit tests and benchmarks.
type testingTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

// emptyKeyInputs returns the valid empty environment-local key input set.
func emptyKeyInputs(t testingTB) EnvironmentKeyInputs {
	t.Helper()
	keys, err := NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(nil): %v", err)
	}
	return keys
}

// assertNoShellTables proves the prohibited per-environment shell tables do
// not exist on the leg database, and that the P2-006 translation tables
// (production migration 0010) hold no rows after pure structure operations:
// no physical missing-value shell rows and no empty-shell key rows are ever
// created, because a missing value is the absence of a row (DOM-009) and
// namespace/language availability is a virtual projection.
func assertNoShellTables(t *testing.T, handle *contract.Handle) {
	t.Helper()
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists with %d rows", table, count)
		}
	}
	for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
		var count int
		if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Errorf("translation table %q missing after migration 0010: %v", table, err)
			continue
		}
		if count != 0 {
			t.Errorf("translation table %q holds %d rows after pure structure operations, want 0 (no shell rows)", table, count)
		}
	}
}

// TestEnvironmentCreateInsertListOrder covers ordered creation, insertion at
// an explicit position, and the linear-order list on both backends (DOM-006).
func TestEnvironmentCreateInsertListOrder(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "environment-app")

		// An application creates zero environments unless explicitly defined
		// (DOM-003).
		order, err := fixture.environments.EnvironmentOrder(ctx, application.ID)
		if err != nil {
			t.Fatalf("EnvironmentOrder empty: %v", err)
		}
		if order.Len() != 0 {
			t.Errorf("EnvironmentOrder Len() = %d, want 0 for a fresh application", order.Len())
		}
		if list, err := fixture.environments.ListForApplication(ctx, application.ID); err != nil || len(list) != 0 {
			t.Errorf("ListForApplication empty = %v, %v, want empty", list, err)
		}

		// Create appends at the end of the linear order.
		dev, err := fixture.environments.Create(ctx, application.ID, "dev", "Development")
		if err != nil {
			t.Fatalf("Create dev: %v", err)
		}
		if dev.Position != 0 || dev.ContentRevision != 0 || dev.Slug != "dev" || dev.DisplayName != "Development" {
			t.Errorf("Create dev = %+v, want position 0, content revision 0", dev)
		}
		if !dev.CreatedAt.Equal(fixture.clock.Now()) || !dev.UpdatedAt.Equal(fixture.clock.Now()) {
			t.Errorf("timestamps = %v/%v, want the injected clock %v", dev.CreatedAt, dev.UpdatedAt, fixture.clock.Now())
		}
		prod, err := fixture.environments.Create(ctx, application.ID, "prod", "Production")
		if err != nil {
			t.Fatalf("Create prod: %v", err)
		}
		if prod.Position != 1 {
			t.Errorf("Create prod position = %d, want 1 (append)", prod.Position)
		}

		// Insert shifts every environment at or above the position up by one.
		staging, err := fixture.environments.Insert(ctx, application.ID, "staging", "Staging", 1)
		if err != nil {
			t.Fatalf("Insert staging at 1: %v", err)
		}
		if staging.Position != 1 {
			t.Errorf("Insert staging position = %d, want 1", staging.Position)
		}
		fixture.assertOrder(t, application.ID, []string{"dev", "staging", "prod"})
		gotProd, err := fixture.environments.Get(ctx, application.ID, "prod")
		if err != nil {
			t.Fatalf("Get prod: %v", err)
		}
		if gotProd.Position != 2 {
			t.Errorf("prod position after insert = %d, want 2 (shifted up)", gotProd.Position)
		}

		// Insert at position 0 makes the new environment the first one.
		if _, err := fixture.environments.Insert(ctx, application.ID, "local", "Local", 0); err != nil {
			t.Fatalf("Insert local at 0: %v", err)
		}
		fixture.assertOrder(t, application.ID, []string{"local", "dev", "staging", "prod"})

		// Insert at position == count appends, exactly like Create.
		if _, err := fixture.environments.Insert(ctx, application.ID, "qa", "QA", 4); err != nil {
			t.Fatalf("Insert qa at count: %v", err)
		}
		fixture.assertOrder(t, application.ID, []string{"local", "dev", "staging", "prod", "qa"})

		// Out-of-range positions are rejected and write nothing.
		if _, err := fixture.environments.Insert(ctx, application.ID, "bad", "Bad", 6); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("Insert at position 6 of 5 error = %v, want ErrInvalidDescriptor", err)
		}
		if _, err := fixture.environments.Insert(ctx, application.ID, "bad", "Bad", -1); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("Insert at negative position error = %v, want ErrInvalidDescriptor", err)
		}
		fixture.assertOrder(t, application.ID, []string{"local", "dev", "staging", "prod", "qa"})

		// Every committed creation/insertion incremented the structure
		// revision exactly once; the rejected inserts incremented nothing.
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+5)

		// The descriptor lists identities in ascending position order with
		// contiguous positions, and Get reads back every row.
		order, err = fixture.environments.EnvironmentOrder(ctx, application.ID)
		if err != nil {
			t.Fatalf("EnvironmentOrder: %v", err)
		}
		for index, identity := range order.Environments() {
			if identity.Position != index {
				t.Errorf("order[%d] position = %d, want contiguous %d", index, identity.Position, index)
			}
			stored, err := fixture.environments.Get(ctx, application.ID, identity.Slug)
			if err != nil {
				t.Fatalf("Get(%q): %v", identity.Slug, err)
			}
			if stored.Identity() != identity {
				t.Errorf("Get(%q) identity = %+v, want %+v", identity.Slug, stored.Identity(), identity)
			}
			if stored.ContentRevision != 0 {
				t.Errorf("Get(%q) content revision = %d, want 0 (environment structure operations are not content changes)", identity.Slug, stored.ContentRevision)
			}
		}
		if _, ok := order.BySlug("staging"); !ok {
			t.Error("BySlug(staging) not found in the order descriptor")
		}
		if _, ok := order.BySlug("missing"); ok {
			t.Error("BySlug(missing) found, want absent")
		}
	})
}

// TestEnvironmentReorder covers explicit reordering on both backends
// (DOM-006, DOM-011): order changes only, never membership; content revisions
// and display names are untouched; an identical order is an actual-change
// no-op; invalid permutations are rejected without writes.
func TestEnvironmentReorder(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "reorder-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := fixture.environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+3)

		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev", "staging"}); err != nil {
			t.Fatalf("Reorder: %v", err)
		}
		fixture.assertOrder(t, application.ID, []string{"prod", "dev", "staging"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+4)

		// Reordering never changes values or identity metadata.
		for index, slug := range []string{"prod", "dev", "staging"} {
			stored, err := fixture.environments.Get(ctx, application.ID, slug)
			if err != nil {
				t.Fatalf("Get(%q): %v", slug, err)
			}
			if stored.Position != index || stored.ContentRevision != 0 || stored.DisplayName != "Name "+slug {
				t.Errorf("Get(%q) = %+v, want position %d, content revision 0, display name unchanged", slug, stored, index)
			}
		}

		// An identical order is an actual-change no-op.
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev", "staging"}); err != nil {
			t.Fatalf("identical Reorder: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+4)

		// Invalid permutations write nothing, including no revision increment.
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "prod", "staging"}); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("duplicate Reorder error = %v, want ErrInvalidDescriptor", err)
		}
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev", "missing"}); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("unknown-slug Reorder error = %v, want ErrEnvironmentNotFound", err)
		}
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev"}); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("omitting Reorder error = %v, want ErrInvalidDescriptor", err)
		}
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev", "Invalid_Slug"}); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("invalid-slug Reorder error = %v, want ErrInvalidSlug", err)
		}
		fixture.assertOrder(t, application.ID, []string{"prod", "dev", "staging"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+4)

		// Reordering an application with zero environments by an empty list is
		// a no-op; a non-empty list names environments that do not exist.
		other := fixture.createApplication(t, "reorder-empty-app")
		if err := fixture.environments.Reorder(ctx, other.ID, nil); err != nil {
			t.Errorf("Reorder empty application: %v", err)
		}
		fixture.assertStructureRevision(t, other.ID, InitialStructureRevision)
		if err := fixture.environments.Reorder(ctx, other.ID, []string{"dev"}); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("Reorder empty application with one slug error = %v, want ErrInvalidDescriptor", err)
		}
	})
}

// TestEnvironmentRemoveRelinksOrder covers removal with linear-order
// re-linking on both backends (DOM-006): the gap closes without copying,
// survivors keep their identity and zero content revisions, and predecessor
// resolution reflects the re-linked order immediately.
func TestEnvironmentRemoveRelinksOrder(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "remove-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := fixture.environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}

		// Removing the middle environment re-links dev -> prod.
		if err := fixture.environments.Remove(ctx, application.ID, "staging"); err != nil {
			t.Fatalf("Remove staging: %v", err)
		}
		fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+4)
		prod, err := fixture.environments.Get(ctx, application.ID, "prod")
		if err != nil {
			t.Fatalf("Get prod: %v", err)
		}
		if prod.Position != 1 || prod.ContentRevision != 0 || prod.DisplayName != "Name prod" {
			t.Errorf("prod after re-link = %+v, want position 1, content revision 0, identity unchanged", prod)
		}
		if predecessor, ok, err := fixture.environments.Predecessor(ctx, application.ID, "prod"); err != nil || !ok || predecessor.Slug != "dev" {
			t.Errorf("Predecessor(prod) after re-link = %+v, %t, %v, want dev, true, nil", predecessor, ok, err)
		}

		// Removing the first environment shifts every survivor down.
		if err := fixture.environments.Remove(ctx, application.ID, "dev"); err != nil {
			t.Fatalf("Remove dev: %v", err)
		}
		fixture.assertOrder(t, application.ID, []string{"prod"})
		prod, err = fixture.environments.Get(ctx, application.ID, "prod")
		if err != nil {
			t.Fatalf("Get prod: %v", err)
		}
		if prod.Position != 0 {
			t.Errorf("prod position after first removal = %d, want 0", prod.Position)
		}
		if _, ok, err := fixture.environments.Predecessor(ctx, application.ID, "prod"); err != nil || ok {
			t.Errorf("Predecessor(prod) as first environment = ok %t, err %v, want false, nil", ok, err)
		}

		// Removing the last remaining environment leaves the valid empty order.
		if err := fixture.environments.Remove(ctx, application.ID, "prod"); err != nil {
			t.Fatalf("Remove prod: %v", err)
		}
		fixture.assertOrder(t, application.ID, nil)
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+6)

		// A missing environment writes nothing, including no revision increment.
		if err := fixture.environments.Remove(ctx, application.ID, "prod"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("second Remove error = %v, want ErrEnvironmentNotFound", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+6)
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environments rows = %d, want 0", got)
		}
	})
}

// TestEnvironmentPredecessorResolution covers immediate-predecessor
// resolution at execution time on both backends (DOM-006): resolution reads
// the CURRENT linear order, so reorders and re-linking removals are reflected
// immediately, the first environment has no predecessor, and unknown slugs
// are distinguished from predecessor-less ones.
func TestEnvironmentPredecessorResolution(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "predecessor-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := fixture.environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}

		assertPredecessor := func(slug, wantSlug string, wantOK bool) {
			t.Helper()
			predecessor, ok, err := fixture.environments.Predecessor(ctx, application.ID, slug)
			if err != nil {
				t.Fatalf("Predecessor(%q): %v", slug, err)
			}
			if ok != wantOK || (ok && predecessor.Slug != wantSlug) {
				t.Errorf("Predecessor(%q) = %+v, %t, want slug %q, %t", slug, predecessor, ok, wantSlug, wantOK)
			}
			// The store-level resolution agrees with the pure descriptor over
			// the same current order.
			order, err := fixture.environments.EnvironmentOrder(ctx, application.ID)
			if err != nil {
				t.Fatalf("EnvironmentOrder: %v", err)
			}
			descriptorPredecessor, descriptorOK := order.Predecessor(slug)
			if descriptorOK != ok || (ok && descriptorPredecessor != predecessor) {
				t.Errorf("descriptor Predecessor(%q) = %+v, %t, store returned %+v, %t", slug, descriptorPredecessor, descriptorOK, predecessor, ok)
			}
		}

		assertPredecessor("dev", "", false)
		assertPredecessor("staging", "dev", true)
		assertPredecessor("prod", "staging", true)

		// Execution-time semantics: after a reorder the predecessor is the
		// immediate predecessor in the NEW order, not at creation time.
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"staging", "prod", "dev"}); err != nil {
			t.Fatalf("Reorder: %v", err)
		}
		assertPredecessor("staging", "", false)
		assertPredecessor("prod", "staging", true)
		assertPredecessor("dev", "prod", true)

		// After a re-linking removal the predecessor skips the removed row.
		if err := fixture.environments.Remove(ctx, application.ID, "prod"); err != nil {
			t.Fatalf("Remove prod: %v", err)
		}
		assertPredecessor("dev", "staging", true)
		assertPredecessor("staging", "", false)

		// Unknown slugs and invalid slugs are honest errors, not silent
		// predecessor-less results.
		if _, _, err := fixture.environments.Predecessor(ctx, application.ID, "missing"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("Predecessor(missing) error = %v, want ErrEnvironmentNotFound", err)
		}
		if _, _, err := fixture.environments.Predecessor(ctx, application.ID, "Invalid_Slug"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Predecessor(Invalid_Slug) error = %v, want ErrInvalidSlug", err)
		}
		if _, _, err := fixture.environments.Predecessor(ctx, "01MISSING000000000000000001", "dev"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Predecessor unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestEnvironmentValidationAndUniqueness covers slug and display-name
// validation, application-scoped slug uniqueness, insertion bounds, and the
// unknown-application and unknown-environment sentinels on both backends
// (DOM-002, DOM-006).
func TestEnvironmentValidationAndUniqueness(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "validation-app")

		for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b", strings.Repeat("a", 33)} {
			if _, err := fixture.environments.Create(ctx, application.ID, slug, "Name"); !errors.Is(err, ErrInvalidSlug) {
				t.Errorf("Create(%q) error = %v, want ErrInvalidSlug", slug, err)
			}
			if _, err := fixture.environments.Insert(ctx, application.ID, slug, "Name", 0); !errors.Is(err, ErrInvalidSlug) {
				t.Errorf("Insert(%q) error = %v, want ErrInvalidSlug", slug, err)
			}
		}
		for _, name := range []string{"", " padded", "padded ", strings.Repeat("x", 201)} {
			if _, err := fixture.environments.Create(ctx, application.ID, "valid-slug", name); !errors.Is(err, ErrInvalidDisplayName) {
				t.Errorf("Create display name %q error = %v, want ErrInvalidDisplayName", name, err)
			}
		}
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environments = %d rows after rejected creates, want 0", got)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision)

		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create: %v", err)
		}
		// A duplicate slug returns ErrDuplicateEnvironmentSlug and writes
		// nothing, including no revision increment — for Create and Insert.
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Duplicate"); !errors.Is(err, ErrDuplicateEnvironmentSlug) {
			t.Errorf("duplicate Create error = %v, want ErrDuplicateEnvironmentSlug", err)
		}
		if _, err := fixture.environments.Insert(ctx, application.ID, "dev", "Duplicate", 0); !errors.Is(err, ErrDuplicateEnvironmentSlug) {
			t.Errorf("duplicate Insert error = %v, want ErrDuplicateEnvironmentSlug", err)
		}
		if got := countRows(t, handle, "environments"); got != 1 {
			t.Errorf("environments = %d rows after duplicate writes, want 1", got)
		}
		// The rejected insert rolled back its gap shift as well: the
		// surviving row keeps its position.
		fixture.assertOrder(t, application.ID, []string{"dev"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+1)

		// Environment slugs are unique within their application, not
		// instance-wide.
		other := fixture.createApplication(t, "other-app")
		if _, err := fixture.environments.Create(ctx, other.ID, "dev", "Other Dev"); err != nil {
			t.Errorf("Create same slug in another application: %v", err)
		}

		// Unknown applications return ErrApplicationNotFound on every path.
		const missingApp = "01MISSING000000000000000001"
		if _, err := fixture.environments.Create(ctx, missingApp, "dev", "Dev"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Create unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.environments.Insert(ctx, missingApp, "dev", "Dev", 0); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Insert unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if err := fixture.environments.Remove(ctx, missingApp, "dev"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Remove unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if err := fixture.environments.Reorder(ctx, missingApp, []string{"dev"}); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Reorder unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.environments.Get(ctx, missingApp, "dev"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Get unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.environments.ListForApplication(ctx, missingApp); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ListForApplication unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.environments.EnvironmentOrder(ctx, missingApp); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("EnvironmentOrder unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.environments.UpdateDisplayName(ctx, missingApp, "dev", "Name"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("UpdateDisplayName unknown application error = %v, want ErrApplicationNotFound", err)
		}

		// Unknown environments return ErrEnvironmentNotFound.
		if _, err := fixture.environments.Get(ctx, application.ID, "missing"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("Get missing error = %v, want ErrEnvironmentNotFound", err)
		}
		if err := fixture.environments.Remove(ctx, application.ID, "missing"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("Remove missing error = %v, want ErrEnvironmentNotFound", err)
		}
		if err := fixture.environments.Remove(ctx, application.ID, "Invalid_Slug"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Remove invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if _, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "missing", "Name"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("UpdateDisplayName missing error = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.environments.Get(ctx, application.ID, "Invalid_Slug"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Get invalid slug error = %v, want ErrInvalidSlug", err)
		}
	})
}

// TestEnvironmentUpdateDisplayName covers mutable environment display names
// on both backends (DOM-002): the display name changes while the immutable
// slug, position, content revision, and CreatedAt stay put, UpdatedAt moves to
// the injected clock, and — per DOM-011/ADR-0017 — a display-metadata change
// does NOT increment the application structure revision.
func TestEnvironmentUpdateDisplayName(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "rename-app")
		created, err := fixture.environments.Create(ctx, application.ID, "dev", "Development")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		fixture.clock.Advance(1000)
		updated, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "dev", "Renamed Development")
		if err != nil {
			t.Fatalf("UpdateDisplayName: %v", err)
		}
		if updated.DisplayName != "Renamed Development" || updated.Slug != "dev" || updated.Position != created.Position {
			t.Errorf("updated = %+v, want display-name change only", updated)
		}
		if !updated.UpdatedAt.Equal(fixture.clock.Now()) {
			t.Errorf("UpdatedAt = %v, want the advanced clock %v", updated.UpdatedAt, fixture.clock.Now())
		}
		if !updated.CreatedAt.Equal(created.CreatedAt) {
			t.Errorf("CreatedAt changed: %v -> %v", created.CreatedAt, updated.CreatedAt)
		}
		if updated.ContentRevision != 0 {
			t.Errorf("ContentRevision = %d, want 0", updated.ContentRevision)
		}

		got, err := fixture.environments.Get(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.DisplayName != "Renamed Development" || !got.UpdatedAt.Equal(fixture.clock.Now()) {
			t.Errorf("Get after update = %+v", got)
		}

		// Display metadata never increments the structure revision (DOM-011).
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+1)

		// Reassigning the CURRENT display name is an actual-change no-op
		// (P1-009 review round 1): no UPDATE runs, UpdatedAt stays put, the
		// stored row is returned as is, and the structure revision does not
		// move.
		noop, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "dev", "Renamed Development")
		if err != nil {
			t.Fatalf("UpdateDisplayName no-op: %v", err)
		}
		if noop.DisplayName != "Renamed Development" || !noop.UpdatedAt.Equal(got.UpdatedAt) {
			t.Errorf("no-op update = %+v, want the stored row unchanged (UpdatedAt %v)", noop, got.UpdatedAt)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+1)
		afterNoop, err := fixture.environments.Get(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("Get after no-op: %v", err)
		}
		if !afterNoop.UpdatedAt.Equal(got.UpdatedAt) {
			t.Errorf("UpdatedAt moved on a no-op update: %v -> %v", got.UpdatedAt, afterNoop.UpdatedAt)
		}

		// Validation and sentinel behavior match Create/Remove/Get.
		if _, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "Invalid_Slug", "Name"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("UpdateDisplayName invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if _, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "dev", ""); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("UpdateDisplayName empty name error = %v, want ErrInvalidDisplayName", err)
		}
	})
}

// TestEnvironmentStoreAtomicRollback proves the environment row change and
// its structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both, for every mutator.
func TestEnvironmentStoreAtomicRollback(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "rollback-app")
		hooks := &failBeforeCommitHooks{err: errors.New("injected before-commit failure")}
		hooked := NewEnvironmentStore(handle.DB, handle.Backend,
			WithClock(fixture.clock.Now), WithTxHooks(hooks))

		// Create rolls back entirely: no row, no revision increment.
		if _, err := hooked.Create(ctx, application.ID, "dev", "Development"); err == nil {
			t.Fatal("Create with injected before-commit failure succeeded, want error")
		}
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environments = %d rows after rolled-back create, want 0", got)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision)

		// Insert rolls back entirely, including the gap shift.
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "prod", "Production"); err != nil {
			t.Fatalf("Create prod: %v", err)
		}
		if _, err := hooked.Insert(ctx, application.ID, "staging", "Staging", 1); err == nil {
			t.Fatal("Insert with injected before-commit failure succeeded, want error")
		}
		fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+2)

		// Remove rolls back entirely: the row survives at its position.
		if err := hooked.Remove(ctx, application.ID, "dev"); err == nil {
			t.Fatal("Remove with injected before-commit failure succeeded, want error")
		}
		fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+2)

		// Reorder rolls back entirely: the order is unchanged.
		if err := hooked.Reorder(ctx, application.ID, []string{"prod", "dev"}); err == nil {
			t.Fatal("Reorder with injected before-commit failure succeeded, want error")
		}
		fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+2)
	})
}

// TestEnvironmentStoreAmbientTransaction proves the ambient-transaction
// pattern P2-013 will use for full aggregate orchestration: an
// EnvironmentStore constructed over a caller-owned *sql.Tx joins that
// transaction, so a rollback undoes the environment row and its
// structure-revision increment together, and a commit persists both.
func TestEnvironmentStoreAmbientTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "ambient-app")

		rollbackTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin rollback tx: %v", err)
		}
		rollbackStore := NewEnvironmentStore(rollbackTx, handle.Backend, WithClock(fixture.clock.Now))
		if _, err := rollbackStore.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create inside ambient tx: %v", err)
		}
		if err := rollbackTx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environment row persisted despite ambient rollback: %d rows", got)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision)

		commitTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin commit tx: %v", err)
		}
		commitStore := NewEnvironmentStore(commitTx, handle.Backend, WithClock(fixture.clock.Now))
		if _, err := commitStore.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create inside ambient tx: %v", err)
		}
		if err := commitTx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		if got := countRows(t, handle, "environments"); got != 1 {
			t.Errorf("environments = %d rows after ambient commit, want 1", got)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+1)
	})
}

// TestStructureRevisionExportHashScope proves the DOM-011 revision and
// export-hash scope on both backends with the real stores: environment-only
// creation/reorder increment structureRevision but leave the export-structure
// hash unchanged; display metadata increments nothing; namespace-set and
// ordered-locale-list changes increment structureRevision and change the
// hash; default-source-only changes increment structureRevision without
// changing the hash; and an empty projection changes no contentRevision.
func TestEnvironmentStructureRevisionExportHashScope(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "revision-app")
		other := fixture.createApplication(t, "unrelated-app")

		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add en: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}
		keys := emptyKeyInputs(t)
		project := func() StructureProjection {
			t.Helper()
			projection, err := fixture.projector.Project(ctx, application.ID, "dev", keys)
			if err != nil {
				t.Fatalf("Project dev: %v", err)
			}
			return projection
		}
		baseline := project()
		baselineHash := projectionStructureHash(t, baseline)
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+3)

		// Environment-only creation increments structureRevision but leaves
		// the export-structure hash unchanged (DOM-011).
		if _, err := fixture.environments.Create(ctx, application.ID, "prod", "Production"); err != nil {
			t.Fatalf("Create prod: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+4)
		if got := projectionStructureHash(t, project()); got != baselineHash {
			t.Errorf("hash after environment-only creation = %q, want unchanged %q", got, baselineHash)
		}

		// Environment-only reorder increments structureRevision but leaves
		// the hash unchanged.
		if err := fixture.environments.Reorder(ctx, application.ID, []string{"prod", "dev"}); err != nil {
			t.Fatalf("Reorder: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+5)
		reordered := project()
		if reordered.Environment.Position != 1 {
			t.Errorf("dev position after reorder = %d, want 1", reordered.Environment.Position)
		}
		if got := projectionStructureHash(t, reordered); got != baselineHash {
			t.Errorf("hash after environment-only reorder = %q, want unchanged %q", got, baselineHash)
		}

		// Environment display metadata increments nothing and changes no hash.
		if _, err := fixture.environments.UpdateDisplayName(ctx, application.ID, "dev", "Renamed"); err != nil {
			t.Fatalf("UpdateDisplayName: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+5)
		if got := projectionStructureHash(t, project()); got != baselineHash {
			t.Errorf("hash after display-name change = %q, want unchanged %q", got, baselineHash)
		}

		// A namespace-set change through the REAL P1-008 store increments
		// structureRevision and changes the hash.
		if _, err := fixture.namespaces.Add(ctx, application.ID, "billing", "Billing"); err != nil {
			t.Fatalf("Add billing: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+6)
		afterNamespace := project()
		namespaceHash := projectionStructureHash(t, afterNamespace)
		if namespaceHash == baselineHash {
			t.Error("hash unchanged after namespace-set change, want a changed hash")
		}

		// An ordered-locale-list change through the REAL P1-007 store
		// increments structureRevision and changes the hash.
		if _, err := fixture.languages.Add(ctx, application.ID, "de", false); err != nil {
			t.Fatalf("Add de: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+7)
		afterLocale := project()
		localeHash := projectionStructureHash(t, afterLocale)
		if localeHash == namespaceHash {
			t.Error("hash unchanged after ordered-locale-list change, want a changed hash")
		}
		if err := fixture.languages.Reorder(ctx, application.ID, []string{"de", "en"}); err != nil {
			t.Fatalf("Reorder locales: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+8)
		afterReorder := project()
		reorderHash := projectionStructureHash(t, afterReorder)
		if reorderHash == localeHash {
			t.Error("hash unchanged after locale reorder, want a changed hash (locale order is significant)")
		}

		// A default-source-only change through the REAL P1-007 store
		// increments structureRevision WITHOUT changing the hash: the default
		// source is not part of the hash input. The default source is still
		// "en" here (adds and reorders never moved it), so reassigning "de"
		// is a real change.
		if err := fixture.languages.SetDefaultSource(ctx, application.ID, "de"); err != nil {
			t.Fatalf("SetDefaultSource: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+9)
		afterSource := project()
		if afterSource.Locales.DefaultSource() != "de" {
			t.Errorf("default source = %q, want de", afterSource.Locales.DefaultSource())
		}
		if got := projectionStructureHash(t, afterSource); got != reorderHash {
			t.Errorf("hash after default-source-only change = %q, want unchanged %q", got, reorderHash)
		}

		// An empty projection changes no contentRevision and no translation
		// values: both environments keep content revision 0, the structure
		// revision does not move, and the translation tables (migration 0010)
		// stay empty — structure operations never write translation rows.
		before, err := fixture.applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		emptyProjection, err := fixture.projector.Project(ctx, application.ID, "prod", keys)
		if err != nil {
			t.Fatalf("Project prod: %v", err)
		}
		if got := SynthesizeCells(emptyProjection); len(got) != 0 {
			t.Errorf("empty projection cells = %+v, want zero", got)
		}
		after, err := fixture.applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after empty projection: %v", err)
		}
		if after.StructureRevision != before.StructureRevision {
			t.Errorf("structure revision moved from %d to %d by an empty projection", before.StructureRevision, after.StructureRevision)
		}
		for _, slug := range []string{"dev", "prod"} {
			stored, err := fixture.environments.Get(ctx, application.ID, slug)
			if err != nil {
				t.Fatalf("Get(%q): %v", slug, err)
			}
			if stored.ContentRevision != 0 {
				t.Errorf("Get(%q) content revision = %d after empty projection, want 0 (structure operations are not content changes)", slug, stored.ContentRevision)
			}
		}
		assertNoShellTables(t, handle)

		// Unrelated applications must not invalidate an operation (DOM-011).
		fixture.assertStructureRevision(t, other.ID, InitialStructureRevision)
	})
}

// TestEnvironmentCrossApplicationIsolation proves environment rows, linear
// orders, and revision effects are application-scoped on both backends
// (DOM-006, DOM-011).
func TestEnvironmentCrossApplicationIsolation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		first := fixture.createApplication(t, "first-app")
		second := fixture.createApplication(t, "second-app")

		for _, slug := range []string{"dev", "prod"} {
			if _, err := fixture.environments.Create(ctx, first.ID, slug, "First "+slug); err != nil {
				t.Fatalf("Create first(%q): %v", slug, err)
			}
		}
		if _, err := fixture.environments.Create(ctx, second.ID, "dev", "Second dev"); err != nil {
			t.Fatalf("Create second dev: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, second.ID, "staging", "Second staging"); err != nil {
			t.Fatalf("Create second staging: %v", err)
		}

		// Operations on one application never touch the other's order.
		if err := fixture.environments.Reorder(ctx, first.ID, []string{"prod", "dev"}); err != nil {
			t.Fatalf("Reorder first: %v", err)
		}
		if err := fixture.environments.Remove(ctx, first.ID, "prod"); err != nil {
			t.Fatalf("Remove first prod: %v", err)
		}
		fixture.assertOrder(t, first.ID, []string{"dev"})
		fixture.assertOrder(t, second.ID, []string{"dev", "staging"})

		secondDev, err := fixture.environments.Get(ctx, second.ID, "dev")
		if err != nil {
			t.Fatalf("Get second dev: %v", err)
		}
		if secondDev.DisplayName != "Second dev" || secondDev.Position != 0 {
			t.Errorf("second dev = %+v, want untouched identity", secondDev)
		}

		// Revision effects are scoped per application.
		fixture.assertStructureRevision(t, first.ID, InitialStructureRevision+4)
		fixture.assertStructureRevision(t, second.ID, InitialStructureRevision+2)
	})
}
