package conformance

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
)

// EnvironmentsSuite is the executable mapping for `make conformance
// SUITE=environments` (implementation plan P1-009, REQ DOM-006, DOM-011). It
// runs the real dual-backend linear environment behavior of the
// internal/domain primitives against the production migrations on every
// selected backend leg, including the FIRST INTEGRATED current/future
// virtual-only projection acceptance over the REAL P1-007 LanguageStore and
// P1-008 NamespaceStore wired into the consumer ports.
//
// Per the P1-009 plan text, the suite claims real dual-backend ordered
// creation, insertion, predecessor resolution, reordering without value
// changes, re-linking removal, the integrated current/future projection with
// then-current future sets, zero-row new environments, read/export
// missing-cell synthesis, and the revision/export-hash scope. It claims no
// translation-aware acceptance (P2-006/P2-007 — key inputs are
// caller-supplied identity only and no value rows exist), no confirmed
// cascading deletion (P1-010/P7-006), and no public environment endpoint
// (P2-014); the pure projector goldens, environment-route absence, and
// concurrent-operation safety live in `make test` (internal/domain tests).
func EnvironmentsSuite() Suite {
	return Suite{
		Name: "environments",
		Cases: []Case{
			{Name: "environment_create_insert_list_order", Requirements: []string{"DOM-006"}, Run: environmentsCreateInsertListOrder},
			{Name: "environment_reorder", Requirements: []string{"DOM-006", "DOM-011"}, Run: environmentsReorder},
			{Name: "environment_remove_relinks_order", Requirements: []string{"DOM-006"}, Run: environmentsRemoveRelinksOrder},
			{Name: "predecessor_resolution", Requirements: []string{"DOM-006"}, Run: environmentsPredecessorResolution},
			{Name: "environment_validation_and_uniqueness", Requirements: []string{"DOM-002", "DOM-006"}, Run: environmentsValidationAndUniqueness},
			{Name: "environment_display_name_mutation", Requirements: []string{"DOM-002", "DOM-011"}, Run: environmentsDisplayNameMutation},
			{Name: "integrated_projection_current_and_future", Requirements: []string{"DOM-006", "DOM-011"}, Run: environmentsIntegratedProjectionCurrentAndFuture},
			{Name: "integrated_projection_cached_descriptors", Requirements: []string{"DOM-006", "DOM-011"}, Run: environmentsIntegratedProjectionCachedDescriptors},
			{Name: "zero_row_new_environments", Requirements: []string{"DOM-006"}, Run: environmentsZeroRowNewEnvironments},
			{Name: "missing_cell_synthesis", Requirements: []string{"DOM-006"}, Run: environmentsMissingCellSynthesis},
			{Name: "structure_revision_export_hash_scope", Requirements: []string{"DOM-011", "DOM-006"}, Run: environmentsStructureRevisionExportHashScope},
			{Name: "environment_mutation_atomicity", Requirements: []string{"DOM-006", "DOM-011"}, Run: environmentsMutationAtomicity},
			{Name: "cross_application_isolation", Requirements: []string{"DOM-006", "DOM-011"}, Run: environmentsCrossApplicationIsolation},
			{Name: "no_environment_shell_rows", Requirements: []string{"DOM-006"}, Run: environmentsNoShellRows},
		},
	}
}

// environmentFixture bundles the domain stores for one suite case on one
// backend leg. The integrated projector wires the REAL P1-007/P1-008/P1-009
// stores into the consumer ports — the first integrated acceptance uses no
// synthetic port.
type environmentFixture struct {
	applications *domain.ApplicationStore
	environments *domain.EnvironmentStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	projector    *domain.StructureProjector
	// cachedProjector is the same wiring with the optional revision-keyed
	// descriptor cache enabled (P1-009 review round 1, F2), its revision
	// source adapted from the real application store.
	cachedProjector *domain.StructureProjector
}

// newEnvironmentFixture applies the production migrations and builds every
// store over the leg database with the leg's manual clock, deterministic
// ULID generator, and the normative language catalog.
func newEnvironmentFixture(t *testing.T, ctx *Context) *environmentFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	options := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend, options...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, options...)
	languages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t), options...)
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, options...)
	revisionSource := func(ctx context.Context, applicationID string) (int64, error) {
		revisions, err := applications.Revisions(ctx, applicationID)
		if err != nil {
			return 0, err
		}
		return revisions.StructureRevision, nil
	}
	return &environmentFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		projector:    domain.NewStructureProjector(environments, languages, namespaces),
		cachedProjector: domain.NewStructureProjector(environments, languages, namespaces,
			domain.WithStructureRevisionSource(revisionSource)),
	}
}

// createApplication creates an application through the domain store.
func (f *environmentFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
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

// projectionHashOf returns the published export-structure hash over the
// projection's declared ordered locale list and namespace set — the DOM-011
// hash input.
func projectionHashOf(t *testing.T, projection domain.StructureProjection) string {
	t.Helper()
	hash, err := canonical.ExportStructureHash(projection.Locales.Locales(), projection.Namespaces.Slugs())
	if err != nil {
		t.Fatalf("ExportStructureHash: %v", err)
	}
	return hash
}

// emptyEnvironmentKeys returns the valid empty environment-local key input
// set.
func emptyEnvironmentKeys(t *testing.T) domain.EnvironmentKeyInputs {
	t.Helper()
	keys, err := domain.NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(nil): %v", err)
	}
	return keys
}

// assertNoShellTables proves the prohibited per-environment shell tables do
// not exist on the leg database, and that the P2-006 translation tables
// (production migration 0010) hold no rows after pure structure operations:
// no physical missing-value shell rows and no empty-shell key rows are ever
// created, because a missing value is the absence of a row (DOM-009).
func assertNoShellTables(t *testing.T, ctx *Context) {
	t.Helper()
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists with %d rows", table, count)
		}
	}
	for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
		var count int
		if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Errorf("translation table %q missing after migration 0010: %v", table, err)
			continue
		}
		if count != 0 {
			t.Errorf("translation table %q holds %d rows after pure structure operations, want 0 (no shell rows)", table, count)
		}
	}
}

// environmentsCreateInsertListOrder proves real dual-backend ordered
// creation, insertion at an explicit position, and the linear-order list and
// EnvironmentLinearOrder descriptor (DOM-006).
func environmentsCreateInsertListOrder(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "environment-app")

	// An application creates zero environments unless explicitly defined
	// (DOM-003).
	order, err := fixture.environments.EnvironmentOrder(background, application.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder empty: %v", err)
	}
	if order.Len() != 0 {
		t.Errorf("EnvironmentOrder Len() = %d, want 0 for a fresh application", order.Len())
	}

	dev, err := fixture.environments.Create(background, application.ID, "dev", "Development")
	if err != nil {
		t.Fatalf("Create dev: %v", err)
	}
	if dev.Position != 0 || dev.ContentRevision != 0 {
		t.Errorf("Create dev = %+v, want position 0, content revision 0", dev)
	}
	if !dev.CreatedAt.Equal(ctx.Clock.Now()) || !dev.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("timestamps = %v/%v, want the leg clock %v", dev.CreatedAt, dev.UpdatedAt, ctx.Clock.Now())
	}
	prod, err := fixture.environments.Create(background, application.ID, "prod", "Production")
	if err != nil {
		t.Fatalf("Create prod: %v", err)
	}
	if prod.Position != 1 {
		t.Errorf("Create prod position = %d, want 1 (append)", prod.Position)
	}

	// Insert shifts every environment at or above the position up by one.
	if _, err := fixture.environments.Insert(background, application.ID, "staging", "Staging", 1); err != nil {
		t.Fatalf("Insert staging at 1: %v", err)
	}
	fixture.assertOrder(t, application.ID, []string{"dev", "staging", "prod"})
	gotProd, err := fixture.environments.Get(background, application.ID, "prod")
	if err != nil {
		t.Fatalf("Get prod: %v", err)
	}
	if gotProd.Position != 2 {
		t.Errorf("prod position after insert = %d, want 2 (shifted up)", gotProd.Position)
	}

	// Insert at position 0 makes the new environment the first one; insert
	// at position == count appends.
	if _, err := fixture.environments.Insert(background, application.ID, "local", "Local", 0); err != nil {
		t.Fatalf("Insert local at 0: %v", err)
	}
	if _, err := fixture.environments.Insert(background, application.ID, "qa", "QA", 4); err != nil {
		t.Fatalf("Insert qa at count: %v", err)
	}
	fixture.assertOrder(t, application.ID, []string{"local", "dev", "staging", "prod", "qa"})

	// Out-of-range positions are rejected and write nothing.
	if _, err := fixture.environments.Insert(background, application.ID, "bad", "Bad", 6); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("Insert at position 6 of 5 error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := fixture.environments.Insert(background, application.ID, "bad", "Bad", -1); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("Insert at negative position error = %v, want ErrInvalidDescriptor", err)
	}
	fixture.assertOrder(t, application.ID, []string{"local", "dev", "staging", "prod", "qa"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+5)

	// The descriptor lists identities in ascending position order with
	// contiguous positions, and every row reads back with content revision 0.
	order, err = fixture.environments.EnvironmentOrder(background, application.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	for index, identity := range order.Environments() {
		if identity.Position != index {
			t.Errorf("order[%d] position = %d, want contiguous %d", index, identity.Position, index)
		}
		stored, err := fixture.environments.Get(background, application.ID, identity.Slug)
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
}

// environmentsReorder proves real dual-backend reordering (DOM-006, DOM-011):
// order changes only, never membership; content revisions and display names
// are untouched; an identical order is an actual-change no-op; invalid
// permutations are rejected without writes.
func environmentsReorder(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "reorder-app")
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create(%q): %v", slug, err)
		}
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev", "staging"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	fixture.assertOrder(t, application.ID, []string{"prod", "dev", "staging"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)

	// Reordering never changes values or identity metadata.
	for index, slug := range []string{"prod", "dev", "staging"} {
		stored, err := fixture.environments.Get(background, application.ID, slug)
		if err != nil {
			t.Fatalf("Get(%q): %v", slug, err)
		}
		if stored.Position != index || stored.ContentRevision != 0 || stored.DisplayName != "Name "+slug {
			t.Errorf("Get(%q) = %+v, want position %d, content revision 0, display name unchanged", slug, stored, index)
		}
	}

	// An identical order is an actual-change no-op.
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev", "staging"}); err != nil {
		t.Fatalf("identical Reorder: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)

	// Invalid permutations write nothing, including no revision increment.
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "prod", "staging"}); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("duplicate Reorder error = %v, want ErrInvalidDescriptor", err)
	}
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev", "missing"}); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("unknown-slug Reorder error = %v, want ErrEnvironmentNotFound", err)
	}
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev"}); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("omitting Reorder error = %v, want ErrInvalidDescriptor", err)
	}
	fixture.assertOrder(t, application.ID, []string{"prod", "dev", "staging"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
}

// environmentsRemoveRelinksOrder proves real dual-backend removal with
// linear-order re-linking (DOM-006): the gap closes without copying,
// survivors keep their identity and zero content revisions, and predecessor
// resolution reflects the re-linked order immediately.
func environmentsRemoveRelinksOrder(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "remove-app")
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create(%q): %v", slug, err)
		}
	}

	// Removing the middle environment re-links dev -> prod.
	if err := fixture.environments.Remove(background, application.ID, "staging"); err != nil {
		t.Fatalf("Remove staging: %v", err)
	}
	fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
	prod, err := fixture.environments.Get(background, application.ID, "prod")
	if err != nil {
		t.Fatalf("Get prod: %v", err)
	}
	if prod.Position != 1 || prod.ContentRevision != 0 || prod.DisplayName != "Name prod" {
		t.Errorf("prod after re-link = %+v, want position 1, content revision 0, identity unchanged", prod)
	}
	if predecessor, ok, err := fixture.environments.Predecessor(background, application.ID, "prod"); err != nil || !ok || predecessor.Slug != "dev" {
		t.Errorf("Predecessor(prod) after re-link = %+v, %t, %v, want dev, true, nil", predecessor, ok, err)
	}

	// Removing the first environment shifts every survivor down; removing
	// the last remaining environment leaves the valid empty order.
	if err := fixture.environments.Remove(background, application.ID, "dev"); err != nil {
		t.Fatalf("Remove dev: %v", err)
	}
	fixture.assertOrder(t, application.ID, []string{"prod"})
	if err := fixture.environments.Remove(background, application.ID, "prod"); err != nil {
		t.Fatalf("Remove prod: %v", err)
	}
	fixture.assertOrder(t, application.ID, nil)
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+6)

	// A missing environment writes nothing, including no revision increment.
	if err := fixture.environments.Remove(background, application.ID, "prod"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("second Remove error = %v, want ErrEnvironmentNotFound", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+6)
	if got := countTable(t, ctx, "environments"); got != 0 {
		t.Errorf("environments = %d rows, want 0", got)
	}
}

// environmentsPredecessorResolution proves real dual-backend
// immediate-predecessor resolution at execution time (DOM-006): resolution
// reads the CURRENT linear order, so reorders and re-linking removals are
// reflected immediately, the first environment has no predecessor, and
// unknown slugs are distinguished from predecessor-less ones.
func environmentsPredecessorResolution(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "predecessor-app")
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create(%q): %v", slug, err)
		}
	}

	assertPredecessor := func(slug, wantSlug string, wantOK bool) {
		t.Helper()
		predecessor, ok, err := fixture.environments.Predecessor(background, application.ID, slug)
		if err != nil {
			t.Fatalf("Predecessor(%q): %v", slug, err)
		}
		if ok != wantOK || (ok && predecessor.Slug != wantSlug) {
			t.Errorf("Predecessor(%q) = %+v, %t, want slug %q, %t", slug, predecessor, ok, wantSlug, wantOK)
		}
		// The store-level resolution agrees with the pure descriptor over
		// the same current order.
		order, err := fixture.environments.EnvironmentOrder(background, application.ID)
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
	if err := fixture.environments.Reorder(background, application.ID, []string{"staging", "prod", "dev"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	assertPredecessor("staging", "", false)
	assertPredecessor("prod", "staging", true)
	assertPredecessor("dev", "prod", true)

	// After a re-linking removal the predecessor skips the removed row.
	if err := fixture.environments.Remove(background, application.ID, "prod"); err != nil {
		t.Fatalf("Remove prod: %v", err)
	}
	assertPredecessor("dev", "staging", true)
	assertPredecessor("staging", "", false)

	// Unknown slugs and unknown applications are honest errors.
	if _, _, err := fixture.environments.Predecessor(background, application.ID, "missing"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("Predecessor(missing) error = %v, want ErrEnvironmentNotFound", err)
	}
	if _, _, err := fixture.environments.Predecessor(background, "01MISSING000000000000000001", "dev"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Predecessor unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// environmentsValidationAndUniqueness proves slug and display-name
// validation, application-scoped slug uniqueness, insertion bounds, and the
// unknown-application and unknown-environment sentinels on both backends
// (DOM-002, DOM-006).
func environmentsValidationAndUniqueness(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "validation-app")

	for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b", strings.Repeat("a", 33)} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name"); !errors.Is(err, domain.ErrInvalidSlug) {
			t.Errorf("Create(%q) error = %v, want ErrInvalidSlug", slug, err)
		}
	}
	for _, name := range []string{"", " padded", "padded ", strings.Repeat("x", 201)} {
		if _, err := fixture.environments.Create(background, application.ID, "valid-slug", name); !errors.Is(err, domain.ErrInvalidDisplayName) {
			t.Errorf("Create display name %q error = %v, want ErrInvalidDisplayName", name, err)
		}
	}
	if got := countTable(t, ctx, "environments"); got != 0 {
		t.Errorf("environments = %d rows after rejected creates, want 0", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)

	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// A duplicate slug returns ErrDuplicateEnvironmentSlug and writes
	// nothing, including no revision increment — for Create and Insert.
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Duplicate"); !errors.Is(err, domain.ErrDuplicateEnvironmentSlug) {
		t.Errorf("duplicate Create error = %v, want ErrDuplicateEnvironmentSlug", err)
	}
	if _, err := fixture.environments.Insert(background, application.ID, "dev", "Duplicate", 0); !errors.Is(err, domain.ErrDuplicateEnvironmentSlug) {
		t.Errorf("duplicate Insert error = %v, want ErrDuplicateEnvironmentSlug", err)
	}
	if got := countTable(t, ctx, "environments"); got != 1 {
		t.Errorf("environments = %d rows after duplicate writes, want 1", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)

	// Environment slugs are unique within their application, not
	// instance-wide.
	other := fixture.createApplication(t, "other-app")
	if _, err := fixture.environments.Create(background, other.ID, "dev", "Other Dev"); err != nil {
		t.Errorf("Create same slug in another application: %v", err)
	}

	// Unknown applications return ErrApplicationNotFound on every path.
	const missingApp = "01MISSING000000000000000001"
	if _, err := fixture.environments.Create(background, missingApp, "dev", "Dev"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Create unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if err := fixture.environments.Remove(background, missingApp, "dev"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Remove unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if err := fixture.environments.Reorder(background, missingApp, []string{"dev"}); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Reorder unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if _, err := fixture.environments.Get(background, missingApp, "dev"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Get unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if _, err := fixture.environments.ListForApplication(background, missingApp); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("ListForApplication unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if _, err := fixture.environments.EnvironmentOrder(background, missingApp); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("EnvironmentOrder unknown application error = %v, want ErrApplicationNotFound", err)
	}

	// Unknown environments return ErrEnvironmentNotFound.
	if _, err := fixture.environments.Get(background, application.ID, "missing"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("Get missing error = %v, want ErrEnvironmentNotFound", err)
	}
	if err := fixture.environments.Remove(background, application.ID, "missing"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("Remove missing error = %v, want ErrEnvironmentNotFound", err)
	}
}

// environmentsDisplayNameMutation proves mutable environment display names
// on both backends (DOM-002): the display name changes while the immutable
// slug, position, content revision, and CreatedAt stay put, UpdatedAt moves
// to the leg clock, and — per DOM-011/ADR-0017 — a display-metadata change
// does NOT increment the application structure revision.
func environmentsDisplayNameMutation(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "rename-app")
	created, err := fixture.environments.Create(background, application.ID, "dev", "Development")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ctx.Clock.Advance(1000)
	updated, err := fixture.environments.UpdateDisplayName(background, application.ID, "dev", "Renamed Development")
	if err != nil {
		t.Fatalf("UpdateDisplayName: %v", err)
	}
	if updated.DisplayName != "Renamed Development" || updated.Slug != "dev" || updated.Position != created.Position {
		t.Errorf("updated = %+v, want display-name change only", updated)
	}
	if !updated.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("UpdatedAt = %v, want the advanced leg clock %v", updated.UpdatedAt, ctx.Clock.Now())
	}
	if !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Errorf("CreatedAt changed: %v -> %v", created.CreatedAt, updated.CreatedAt)
	}
	if updated.ContentRevision != 0 {
		t.Errorf("ContentRevision = %d, want 0", updated.ContentRevision)
	}

	got, err := fixture.environments.Get(background, application.ID, "dev")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.DisplayName != "Renamed Development" || !got.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("Get after update = %+v", got)
	}

	// Display metadata never increments the structure revision (DOM-011).
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)

	// Reassigning the CURRENT display name is an actual-change no-op
	// (P1-009 review round 1): no UPDATE runs, UpdatedAt stays put, and the
	// structure revision does not move.
	noop, err := fixture.environments.UpdateDisplayName(background, application.ID, "dev", "Renamed Development")
	if err != nil {
		t.Fatalf("UpdateDisplayName no-op: %v", err)
	}
	if noop.DisplayName != "Renamed Development" || !noop.UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("no-op update = %+v, want the stored row unchanged (UpdatedAt %v)", noop, got.UpdatedAt)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
	afterNoop, err := fixture.environments.Get(background, application.ID, "dev")
	if err != nil {
		t.Fatalf("Get after no-op: %v", err)
	}
	if !afterNoop.UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("UpdatedAt moved on a no-op update: %v -> %v", got.UpdatedAt, afterNoop.UpdatedAt)
	}

	if _, err := fixture.environments.UpdateDisplayName(background, application.ID, "missing", "Name"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("UpdateDisplayName missing error = %v, want ErrEnvironmentNotFound", err)
	}
	if _, err := fixture.environments.UpdateDisplayName(background, "01MISSING000000000000000001", "dev", "Name"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("UpdateDisplayName unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// environmentsMutationAtomicity proves the environment row change and its
// structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both, for every mutator.
func environmentsMutationAtomicity(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "atomic-app")

	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hooked := domain.NewEnvironmentStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))

	// Create rolls back entirely: no row, no revision increment.
	if _, err := hooked.Create(background, application.ID, "dev", "Development"); err == nil {
		t.Fatal("Create with injected before-commit failure succeeded, want error")
	}
	if got := countTable(t, ctx, "environments"); got != 0 {
		t.Errorf("environments = %d rows after rolled-back create, want 0", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)

	// Insert rolls back entirely, including the gap shift.
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("Create prod: %v", err)
	}
	if _, err := hooked.Insert(background, application.ID, "staging", "Staging", 1); err == nil {
		t.Fatal("Insert with injected before-commit failure succeeded, want error")
	}
	fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)

	// Remove rolls back entirely: the row survives at its position.
	if err := hooked.Remove(background, application.ID, "dev"); err == nil {
		t.Fatal("Remove with injected before-commit failure succeeded, want error")
	}
	fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)

	// Reorder rolls back entirely: the order is unchanged.
	if err := hooked.Reorder(background, application.ID, []string{"prod", "dev"}); err == nil {
		t.Fatal("Reorder with injected before-commit failure succeeded, want error")
	}
	fixture.assertOrder(t, application.ID, []string{"dev", "prod"})
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)
}

// environmentsCrossApplicationIsolation proves environment rows, linear
// orders, and revision effects are application-scoped on both backends
// (DOM-006, DOM-011).
func environmentsCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	first := fixture.createApplication(t, "first-app")
	second := fixture.createApplication(t, "second-app")

	for _, slug := range []string{"dev", "prod"} {
		if _, err := fixture.environments.Create(background, first.ID, slug, "First "+slug); err != nil {
			t.Fatalf("Create first(%q): %v", slug, err)
		}
	}
	if _, err := fixture.environments.Create(background, second.ID, "dev", "Second dev"); err != nil {
		t.Fatalf("Create second dev: %v", err)
	}
	if _, err := fixture.environments.Create(background, second.ID, "staging", "Second staging"); err != nil {
		t.Fatalf("Create second staging: %v", err)
	}

	// Operations on one application never touch the other's order.
	if err := fixture.environments.Reorder(background, first.ID, []string{"prod", "dev"}); err != nil {
		t.Fatalf("Reorder first: %v", err)
	}
	if err := fixture.environments.Remove(background, first.ID, "prod"); err != nil {
		t.Fatalf("Remove first prod: %v", err)
	}
	fixture.assertOrder(t, first.ID, []string{"dev"})
	fixture.assertOrder(t, second.ID, []string{"dev", "staging"})

	secondDev, err := fixture.environments.Get(background, second.ID, "dev")
	if err != nil {
		t.Fatalf("Get second dev: %v", err)
	}
	if secondDev.DisplayName != "Second dev" || secondDev.Position != 0 {
		t.Errorf("second dev = %+v, want untouched identity", secondDev)
	}

	// Revision effects are scoped per application (DOM-011: unrelated
	// applications must not invalidate an operation).
	fixture.assertStructureRevision(t, first.ID, domain.InitialStructureRevision+4)
	fixture.assertStructureRevision(t, second.ID, domain.InitialStructureRevision+2)
}

// environmentsNoShellRows proves the environment row catalog on both
// backends: using the environment primitives persists only environment
// identity/linear-order rows (plus structure-revision increments), the
// prohibited per-environment shell tables never exist, and the P2-006
// translation tables (migration 0010) hold no rows after pure structure
// operations (DOM-006).
func environmentsNoShellRows(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "catalog-app")

	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add en: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add app: %v", err)
	}
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create(%q): %v", slug, err)
		}
	}
	if _, err := fixture.environments.EnvironmentOrder(background, application.ID); err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	if _, err := fixture.environments.ListForApplication(background, application.ID); err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev", "staging"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	if err := fixture.environments.Remove(background, application.ID, "staging"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	// Exactly the allowed rows exist: one application, its revision row, one
	// application-owned language, one application-owned namespace, and two
	// environment identity rows — nothing else.
	if got := countTable(t, ctx, "applications"); got != 1 {
		t.Errorf("applications = %d, want 1", got)
	}
	if got := countTable(t, ctx, "application_revisions"); got != 1 {
		t.Errorf("application_revisions = %d, want 1", got)
	}
	if got := countTable(t, ctx, "application_languages"); got != 1 {
		t.Errorf("application_languages = %d, want 1 application-owned row", got)
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 1 {
		t.Errorf("application_namespaces = %d, want 1 application-owned row", got)
	}
	if got := countTable(t, ctx, "environments"); got != 2 {
		t.Errorf("environments = %d rows, want 2 identity rows", got)
	}
	assertNoShellTables(t, ctx)
}
