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

// NamespacesSuite is the executable mapping for `make conformance
// SUITE=namespaces` (implementation plan P1-008, REQ DOM-005, DOM-011). It
// runs the real dual-backend application-owned namespace behavior of the
// internal/domain primitives against the production migrations on every
// selected backend leg.
//
// Per the P1-008 plan text, the suite claims only real dual-backend
// application-owned namespace behavior. It claims no language behavior
// (P1-007 — the suite uses synthetic locale input and never imports a
// language service), no integrated current/future environment acceptance
// (P1-009), no confirmed cascading deletion (P1-010/P7-006), no translation
// values (P2-006), and no public namespace endpoint (P2-014); the pure
// virtual-projector goldens, ASCII-ordering, P1-007 isolation, empty-key
// input, and route-absence checks live in `make test` (internal/domain
// tests).
func NamespacesSuite() Suite {
	return Suite{
		Name: "namespaces",
		Cases: []Case{
			{Name: "namespace_add_get_list_remove", Requirements: []string{"DOM-005"}, Run: namespacesAddGetListRemove},
			{Name: "namespace_slug_ascii_sorting", Requirements: []string{"DOM-005"}, Run: namespacesSlugASCIISorting},
			{Name: "namespace_validation_and_uniqueness", Requirements: []string{"DOM-002", "DOM-005"}, Run: namespacesValidationAndUniqueness},
			{Name: "namespace_display_name_mutation", Requirements: []string{"DOM-002", "DOM-011"}, Run: namespacesDisplayNameMutation},
			{Name: "structure_revision_effects", Requirements: []string{"DOM-011", "DOM-005"}, Run: namespacesStructureRevisionEffects},
			{Name: "namespace_add_remove_atomicity", Requirements: []string{"DOM-005", "DOM-011"}, Run: namespacesAddRemoveAtomicity},
			{Name: "cross_application_isolation", Requirements: []string{"DOM-005", "DOM-011"}, Run: namespacesCrossApplicationIsolation},
			{Name: "virtual_projection_after_add", Requirements: []string{"DOM-005", "DOM-011"}, Run: namespacesVirtualProjectionAfterAdd},
			{Name: "no_environment_shell_rows", Requirements: []string{"DOM-005"}, Run: namespacesNoEnvironmentShellRows},
		},
	}
}

// namespaceFixture bundles the domain stores for one suite case on one
// backend leg. It deliberately has no language-service dependency: P1-008
// consumes only P1-006 shared pure descriptors plus synthetic locale input.
type namespaceFixture struct {
	applications *domain.ApplicationStore
	namespaces   *domain.NamespaceStore
}

// newNamespaceFixture applies the production migrations and builds the
// application and namespace stores over the leg database with the leg's
// manual clock and deterministic ULID generator.
func newNamespaceFixture(t *testing.T, ctx *Context) *namespaceFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	options := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	return &namespaceFixture{
		applications: domain.NewApplicationStore(ctx.DB, ctx.Backend, options...),
		namespaces:   domain.NewNamespaceStore(ctx.DB, ctx.Backend, options...),
	}
}

// createApplication creates an application through the domain store.
func (f *namespaceFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// assertStructureRevision reads the application structure revision and
// compares it with the wanted value.
func (f *namespaceFixture) assertStructureRevision(t *testing.T, applicationID string, want int64) {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if revisions.StructureRevision != want {
		t.Errorf("structure revision = %d, want %d", revisions.StructureRevision, want)
	}
}

// namespacesAddGetListRemove proves real dual-backend namespace lifecycle
// behavior: add, get, ASCII-sorted list, and basic remove over the
// application_namespaces table (DOM-005).
func namespacesAddGetListRemove(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "namespace-app")

	// An application creates zero namespaces unless explicitly defined
	// (DOM-003).
	empty, err := fixture.namespaces.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication empty: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ListForApplication = %d rows, want 0 for a fresh application", len(empty))
	}

	created, err := fixture.namespaces.Add(background, application.ID, "billing", "Billing")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if created.ApplicationID != application.ID || created.Slug != "billing" || created.DisplayName != "Billing" {
		t.Errorf("Add = %+v", created)
	}
	if !created.CreatedAt.Equal(ctx.Clock.Now()) || !created.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("timestamps = %v/%v, want the leg clock %v", created.CreatedAt, created.UpdatedAt, ctx.Clock.Now())
	}

	got, err := fixture.namespaces.Get(background, application.ID, "billing")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Slug != created.Slug || got.DisplayName != created.DisplayName ||
		!got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) {
		t.Errorf("Get = %+v, want %+v", got, created)
	}

	for _, slug := range []string{"app", "a-1", "aa"} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add(%q): %v", slug, err)
		}
	}
	list, err := fixture.namespaces.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	wantOrder := []string{"a-1", "aa", "app", "billing"}
	if len(list) != len(wantOrder) {
		t.Fatalf("ListForApplication = %d rows, want %d", len(list), len(wantOrder))
	}
	for index, want := range wantOrder {
		if list[index].Slug != want {
			t.Errorf("ListForApplication[%d].Slug = %q, want ASCII order %v", index, list[index].Slug, wantOrder)
		}
	}

	if err := fixture.namespaces.Remove(background, application.ID, "billing"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := fixture.namespaces.Get(background, application.ID, "billing"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("Get after Remove error = %v, want ErrNamespaceNotFound", err)
	}
	remaining, err := fixture.namespaces.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication after Remove: %v", err)
	}
	if len(remaining) != 3 {
		t.Errorf("ListForApplication after Remove = %d rows, want 3", len(remaining))
	}
}

// namespacesSlugASCIISorting proves the NamespacePort implementation on both
// backends: the returned descriptor is sorted ascending by ASCII byte order
// regardless of insertion order, an application without namespaces yields the
// valid empty descriptor, and an unknown application returns
// ErrApplicationNotFound (DOM-005).
func namespacesSlugASCIISorting(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "slugs-app")

	empty, err := fixture.namespaces.NamespaceSlugs(background, application.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs empty: %v", err)
	}
	if empty.Len() != 0 {
		t.Errorf("empty NamespaceSlugs Len() = %d, want 0", empty.Len())
	}

	// Insert in deliberately non-ASCII order. ASCII byte order:
	// '-'(0x2d) < '1'(0x31) < 'a'(0x61) < 'b'(0x62).
	for _, slug := range []string{"billing", "app", "aa", "a1", "a-1"} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add(%q): %v", slug, err)
		}
	}
	descriptor, err := fixture.namespaces.NamespaceSlugs(background, application.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs: %v", err)
	}
	want := []string{"a-1", "a1", "aa", "app", "billing"}
	if got := descriptor.Slugs(); !reflect.DeepEqual(got, want) {
		t.Errorf("NamespaceSlugs = %v, want ASCII-sorted %v", got, want)
	}
	if !descriptor.Contains("app") || descriptor.Contains("missing") {
		t.Error("NamespaceSlugs Contains returned wrong results")
	}

	if _, err := fixture.namespaces.NamespaceSlugs(background, "01MISSING000000000000000001"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("NamespaceSlugs unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// namespacesValidationAndUniqueness proves slug and display-name validation,
// application-scoped slug uniqueness, and the unknown-application and
// unknown-namespace sentinels on both backends (DOM-002, DOM-005).
func namespacesValidationAndUniqueness(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "validation-app")

	for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b", strings.Repeat("a", 33)} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name"); !errors.Is(err, domain.ErrInvalidSlug) {
			t.Errorf("Add(%q) error = %v, want ErrInvalidSlug", slug, err)
		}
	}
	for _, name := range []string{"", " padded", "padded ", strings.Repeat("x", 201)} {
		if _, err := fixture.namespaces.Add(background, application.ID, "valid-slug", name); !errors.Is(err, domain.ErrInvalidDisplayName) {
			t.Errorf("Add display name %q error = %v, want ErrInvalidDisplayName", name, err)
		}
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 0 {
		t.Errorf("application_namespaces = %d rows after rejected adds, want 0", got)
	}

	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "Duplicate"); !errors.Is(err, domain.ErrDuplicateNamespaceSlug) {
		t.Errorf("duplicate Add error = %v, want ErrDuplicateNamespaceSlug", err)
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 1 {
		t.Errorf("application_namespaces = %d rows after duplicate add, want 1", got)
	}

	// Namespace slugs are unique within their application, not instance-wide.
	other := fixture.createApplication(t, "other-app")
	if _, err := fixture.namespaces.Add(background, other.ID, "app", "Other App Namespace"); err != nil {
		t.Errorf("Add same slug in another application: %v", err)
	}

	if _, err := fixture.namespaces.Add(background, "01MISSING000000000000000001", "app", "App"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if err := fixture.namespaces.Remove(background, application.ID, "missing"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("Remove missing error = %v, want ErrNamespaceNotFound", err)
	}
	if err := fixture.namespaces.Remove(background, "01MISSING000000000000000001", "app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Remove unknown application error = %v, want ErrApplicationNotFound", err)
	}
	if _, err := fixture.namespaces.Get(background, application.ID, "missing"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("Get missing error = %v, want ErrNamespaceNotFound", err)
	}
	if _, err := fixture.namespaces.ListForApplication(background, "01MISSING000000000000000001"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("ListForApplication unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// namespacesDisplayNameMutation proves mutable namespace display names on
// both backends (DOM-002): the display name changes while the immutable slug
// and CreatedAt stay put, UpdatedAt moves to the leg clock, and — per
// DOM-011/ADR-0017 — a display-metadata change does NOT increment the
// application structure revision (only namespace-set changes do).
func namespacesDisplayNameMutation(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "rename-app")

	created, err := fixture.namespaces.Add(background, application.ID, "app", "App")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	before, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}

	ctx.Clock.Advance(1000)
	updated, err := fixture.namespaces.UpdateDisplayName(background, application.ID, "app", "Renamed App")
	if err != nil {
		t.Fatalf("UpdateDisplayName: %v", err)
	}
	if updated.DisplayName != "Renamed App" || updated.Slug != "app" {
		t.Errorf("updated = %+v, want display-name change only", updated)
	}
	if !updated.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("UpdatedAt = %v, want the advanced leg clock %v", updated.UpdatedAt, ctx.Clock.Now())
	}
	if !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Errorf("CreatedAt changed: %v -> %v", created.CreatedAt, updated.CreatedAt)
	}

	got, err := fixture.namespaces.Get(background, application.ID, "app")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.DisplayName != "Renamed App" || !got.UpdatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("Get after update = %+v", got)
	}

	// Display metadata never increments the structure revision (DOM-011).
	after, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions after update: %v", err)
	}
	if after.StructureRevision != before.StructureRevision {
		t.Errorf("structure revision = %d after display-name change, want unchanged %d (DOM-011)",
			after.StructureRevision, before.StructureRevision)
	}

	// Validation and sentinel behavior match Add/Remove/Get.
	if _, err := fixture.namespaces.UpdateDisplayName(background, application.ID, "Invalid_Slug", "Name"); !errors.Is(err, domain.ErrInvalidSlug) {
		t.Errorf("UpdateDisplayName invalid slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := fixture.namespaces.UpdateDisplayName(background, application.ID, "app", ""); !errors.Is(err, domain.ErrInvalidDisplayName) {
		t.Errorf("UpdateDisplayName empty name error = %v, want ErrInvalidDisplayName", err)
	}
	if _, err := fixture.namespaces.UpdateDisplayName(background, application.ID, "missing", "Name"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("UpdateDisplayName missing error = %v, want ErrNamespaceNotFound", err)
	}
	if _, err := fixture.namespaces.UpdateDisplayName(background, "01MISSING000000000000000001", "app", "Name"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("UpdateDisplayName unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// namespacesStructureRevisionEffects proves the DOM-011 structure-revision
// effects on both backends: every committed namespace-set change increments
// the application structure revision exactly once, failed operations write no
// revision increment, and unrelated applications are unaffected.
func namespacesStructureRevisionEffects(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "revision-app")
	other := fixture.createApplication(t, "unrelated-app")

	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)

	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
	if _, err := fixture.namespaces.Add(background, application.ID, "billing", "Billing"); err != nil {
		t.Fatalf("Add second: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)

	// A rejected duplicate add writes no revision increment.
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "Duplicate"); !errors.Is(err, domain.ErrDuplicateNamespaceSlug) {
		t.Fatalf("duplicate Add error = %v, want ErrDuplicateNamespaceSlug", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)

	if err := fixture.namespaces.Remove(background, application.ID, "billing"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	// A rejected remove writes no revision increment.
	if err := fixture.namespaces.Remove(background, application.ID, "billing"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Fatalf("second Remove error = %v, want ErrNamespaceNotFound", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	// Unrelated applications must not invalidate an operation (DOM-011).
	fixture.assertStructureRevision(t, other.ID, domain.InitialStructureRevision)
}

// namespacesAddRemoveAtomicity proves the namespace row change and its
// structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both.
func namespacesAddRemoveAtomicity(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "atomic-app")

	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hooked := domain.NewNamespaceStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))

	// Add rolls back entirely: no row, no revision increment.
	if _, err := hooked.Add(background, application.ID, "app", "App"); err == nil {
		t.Fatal("Add with injected before-commit failure succeeded, want error")
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 0 {
		t.Errorf("application_namespaces = %d rows after rolled-back add, want 0", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)

	// Remove rolls back entirely: the row survives and the revision is
	// unchanged.
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := hooked.Remove(background, application.ID, "app"); err == nil {
		t.Fatal("Remove with injected before-commit failure succeeded, want error")
	}
	if _, err := fixture.namespaces.Get(background, application.ID, "app"); err != nil {
		t.Errorf("namespace row lost despite rolled-back remove: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
}

// namespacesCrossApplicationIsolation proves namespace rows and revision
// effects are application-scoped on both backends (DOM-005, DOM-011).
func namespacesCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	first := fixture.createApplication(t, "first-app")
	second := fixture.createApplication(t, "second-app")

	if _, err := fixture.namespaces.Add(background, first.ID, "shared", "First Shared"); err != nil {
		t.Fatalf("Add first: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, second.ID, "shared", "Second Shared"); err != nil {
		t.Fatalf("Add second: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, second.ID, "second-only", "Second Only"); err != nil {
		t.Fatalf("Add second-only: %v", err)
	}

	firstSlugs, err := fixture.namespaces.NamespaceSlugs(background, first.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs first: %v", err)
	}
	if got := firstSlugs.Slugs(); !reflect.DeepEqual(got, []string{"shared"}) {
		t.Errorf("first application slugs = %v, want [shared]", got)
	}
	secondSlugs, err := fixture.namespaces.NamespaceSlugs(background, second.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs second: %v", err)
	}
	if got := secondSlugs.Slugs(); !reflect.DeepEqual(got, []string{"second-only", "shared"}) {
		t.Errorf("second application slugs = %v, want [second-only shared]", got)
	}

	if err := fixture.namespaces.Remove(background, first.ID, "shared"); err != nil {
		t.Fatalf("Remove first: %v", err)
	}
	if _, err := fixture.namespaces.Get(background, second.ID, "shared"); err != nil {
		t.Errorf("second application namespace lost after first application remove: %v", err)
	}
	fixture.assertStructureRevision(t, first.ID, domain.InitialStructureRevision+2)
	fixture.assertStructureRevision(t, second.ID, domain.InitialStructureRevision+2)
}

// namespacesVirtualProjectionAfterAdd proves on both backends that namespace
// addition changes subsequent projections without environment-shell writes:
// re-reading the port descriptor after Add and projecting again with
// synthetic locale input yields the new namespace set, the export-structure
// hash computed from the projection's declared sets changes, and no
// environment_namespaces/environment_languages rows, physical missing-value
// shell rows, or key rows for empty shells are created (DOM-005, DOM-011).
func namespacesVirtualProjectionAfterAdd(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "projection-app")

	// Synthetic locale input: P1-008 consumes only P1-006 shared pure
	// descriptors plus synthetic locales, never P1-007 service/files.
	locales, err := domain.NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	dev := domain.EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
	keys, err := domain.NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}

	project := func(t *testing.T) domain.StructureProjection {
		t.Helper()
		slugs, err := fixture.namespaces.NamespaceSlugs(background, application.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs: %v", err)
		}
		projection, err := domain.ProjectStructure(dev, locales, slugs, keys)
		if err != nil {
			t.Fatalf("ProjectStructure: %v", err)
		}
		return projection
	}
	hashOf := func(t *testing.T, projection domain.StructureProjection) string {
		t.Helper()
		hash, err := canonical.ExportStructureHash(projection.Locales.Locales(), projection.Namespaces.Slugs())
		if err != nil {
			t.Fatalf("ExportStructureHash: %v", err)
		}
		return hash
	}

	// Initial projection: zero namespaces, zero keys.
	initial := project(t)
	if initial.Namespaces.Len() != 0 || len(initial.Keys()) != 0 {
		t.Errorf("initial projection = %+v, want zero namespaces and zero keys", initial)
	}
	initialHash := hashOf(t, initial)

	// Namespace addition changes the subsequent projection without any
	// environment-shell write.
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	updated := project(t)
	if got := updated.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app"}) {
		t.Errorf("projection namespaces after Add = %v, want [app]", got)
	}
	if got := updated.Keys(); len(got) != 0 {
		t.Errorf("projection keys after Add = %+v, want zero (no key rows for empty shells)", got)
	}
	if got := updated.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR"}) {
		t.Errorf("projection locales = %v, want synthetic application order preserved", got)
	}
	if updated.Environment != dev {
		t.Errorf("projection environment = %+v, want %+v", updated.Environment, dev)
	}

	// The export-structure hash computed from the declared sets changes with
	// the namespace set (DOM-011).
	if updatedHash := hashOf(t, updated); updatedHash == initialHash {
		t.Error("export-structure hash unchanged after namespace addition, want a changed hash")
	}

	// Only the application-owned row was persisted, with its structure
	// revision increment.
	if got := countTable(t, ctx, "application_namespaces"); got != 1 {
		t.Errorf("application_namespaces = %d rows, want exactly 1 application-owned row", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists", table)
		}
	}
	// The P2-006 translation tables (production migration 0010) exist but hold
	// no rows after pure structure operations: no physical missing-value shell
	// rows or empty-shell key rows, because a missing value is the absence of
	// a row (DOM-009).
	for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Errorf("translation table %q missing after migration 0010: %v", table, err)
			continue
		}
		if count != 0 {
			t.Errorf("translation table %q holds %d rows after pure structure operations, want 0", table, count)
		}
	}
}

// namespacesNoEnvironmentShellRows proves the P1-008 row catalog on both
// backends: using the namespace primitives persists only application-owned
// namespace rows (plus structure-revision increments), and the prohibited
// per-environment shell tables never exist (DOM-005).
func namespacesNoEnvironmentShellRows(t *testing.T, ctx *Context) {
	fixture := newNamespaceFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "catalog-app")

	for _, slug := range []string{"app", "billing", "help"} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add(%q): %v", slug, err)
		}
	}
	if _, err := fixture.namespaces.NamespaceSlugs(background, application.ID); err != nil {
		t.Fatalf("NamespaceSlugs: %v", err)
	}
	if _, err := fixture.namespaces.ListForApplication(background, application.ID); err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if err := fixture.namespaces.Remove(background, application.ID, "help"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if got := countTable(t, ctx, "application_namespaces"); got != 2 {
		t.Errorf("application_namespaces = %d rows, want 2 application-owned rows", got)
	}
	if got := countTable(t, ctx, "applications"); got != 1 {
		t.Errorf("applications = %d, want 1", got)
	}
	if got := countTable(t, ctx, "application_revisions"); got != 1 {
		t.Errorf("application_revisions = %d, want 1", got)
	}
	if got := countTable(t, ctx, "environments"); got != 0 {
		t.Errorf("environments = %d rows, want 0 (P1-009 scope)", got)
	}
	if got := countTable(t, ctx, "application_languages"); got != 0 {
		t.Errorf("application_languages = %d rows, want 0 (P1-007 scope)", got)
	}
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists", table)
		}
	}
}
