package conformance

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
)

// This file holds the integrated projection cases of the environments
// conformance suite (P1-009, REQ DOM-006, DOM-011): the first integrated
// current/future virtual-only projection acceptance over the REAL P1-007
// LanguageStore and P1-008 NamespaceStore, then-current future sets, zero-row
// new environments, read/export missing-cell synthesis, and the
// revision/export-hash scope. Acceptance remains structure-only with
// translation-aware behavior deferred to P2-006/P2-007.

// environmentsIntegratedProjectionCurrentAndFuture is the first integrated
// current/future virtual-only projection acceptance on both backends
// (DOM-006, DOM-011): the projector wires the REAL P1-007 LanguageStore and
// P1-008 NamespaceStore into the consumer ports, adding a language or
// namespace changes subsequent projections without environment-shell writes,
// future environments use the then-current sets, and only environment-local
// key input appears in the output.
func environmentsIntegratedProjectionCurrentAndFuture(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "projection-app")

	// Real P1-007/P1-008 setup: one language, one namespace.
	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add language en: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add namespace app: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create dev: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	keys := emptyEnvironmentKeys(t)
	initial, err := fixture.projector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("Project dev: %v", err)
	}
	if initial.Environment != (domain.EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}) {
		t.Errorf("projection environment = %+v", initial.Environment)
	}
	if got := initial.Locales.Locales(); !reflect.DeepEqual(got, []string{"en"}) || initial.Locales.DefaultSource() != "en" {
		t.Errorf("projection locales = %v (default %q), want [en] default en", got, initial.Locales.DefaultSource())
	}
	if got := initial.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app"}) {
		t.Errorf("projection namespaces = %v, want [app]", got)
	}
	if got := initial.Keys(); len(got) != 0 {
		t.Errorf("projection keys = %+v, want zero (no key rows for empty shells)", got)
	}
	initialHash := projectionHashOf(t, initial)

	// Adding a language and a namespace through the REAL stores changes the
	// SAME environment's subsequent projection with no environment-shell
	// writes.
	if _, err := fixture.languages.Add(background, application.ID, "de", false); err != nil {
		t.Fatalf("Add language de: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "billing", "Billing"); err != nil {
		t.Fatalf("Add namespace billing: %v", err)
	}
	updated, err := fixture.projector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("Project dev after adds: %v", err)
	}
	if got := updated.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("updated locales = %v, want [en de]", got)
	}
	if got := updated.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app", "billing"}) {
		t.Errorf("updated namespaces = %v, want ASCII-sorted [app billing]", got)
	}
	if got := updated.Keys(); len(got) != 0 {
		t.Errorf("updated keys = %+v, want zero", got)
	}
	if updatedHash := projectionHashOf(t, updated); updatedHash == initialHash {
		t.Error("export-structure hash unchanged after locale-list and namespace-set changes, want a changed hash")
	}
	// Only the application-owned rows were persisted: the environments table
	// still holds exactly the one identity row, and no shell or translation
	// table exists.
	if got := countTable(t, ctx, "environments"); got != 1 {
		t.Errorf("environments = %d rows after language/namespace adds, want 1 (no environment-shell writes)", got)
	}
	if got := countTable(t, ctx, "application_languages"); got != 2 {
		t.Errorf("application_languages = %d rows, want 2 application-owned rows", got)
	}
	if got := countTable(t, ctx, "application_namespaces"); got != 2 {
		t.Errorf("application_namespaces = %d rows, want 2 application-owned rows", got)
	}
	assertNoShellTables(t, ctx)

	// A FUTURE environment uses the then-current sets and starts with zero
	// keys and zero value rows.
	if _, err := fixture.environments.Create(background, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("Create prod: %v", err)
	}
	future, err := fixture.projector.Project(background, application.ID, "prod", keys)
	if err != nil {
		t.Fatalf("Project prod: %v", err)
	}
	if future.Environment != (domain.EnvironmentIdentity{Slug: "prod", DisplayName: "Production", Position: 1}) {
		t.Errorf("future projection environment = %+v", future.Environment)
	}
	if got := future.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("future locales = %v, want then-current [en de]", got)
	}
	if got := future.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app", "billing"}) {
		t.Errorf("future namespaces = %v, want then-current [app billing]", got)
	}
	if got := future.Keys(); len(got) != 0 {
		t.Errorf("future keys = %+v, want zero", got)
	}
	if got := countTable(t, ctx, "environments"); got != 2 {
		t.Errorf("environments = %d rows, want 2 identity rows", got)
	}
	for _, slug := range []string{"dev", "prod"} {
		stored, err := fixture.environments.Get(background, application.ID, slug)
		if err != nil {
			t.Fatalf("Get(%q): %v", slug, err)
		}
		if stored.ContentRevision != 0 {
			t.Errorf("Get(%q) content revision = %d, want 0", slug, stored.ContentRevision)
		}
	}

	// Only the projected environment's own key input appears.
	environmentKeys, err := domain.NewEnvironmentKeyInputs([]domain.EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
		{EnvironmentSlug: "prod", NamespaceSlug: "app", Key: "hello"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	devProjection, err := fixture.projector.Project(background, application.ID, "dev", environmentKeys)
	if err != nil {
		t.Fatalf("Project dev with keys: %v", err)
	}
	if got := devProjection.Keys(); len(got) != 2 || got[0].Key != "hello" || got[1].Key != "invoice.title" {
		t.Errorf("dev projection keys = %+v, want the two dev-local inputs in order", got)
	}
	prodProjection, err := fixture.projector.Project(background, application.ID, "prod", environmentKeys)
	if err != nil {
		t.Fatalf("Project prod with keys: %v", err)
	}
	if got := prodProjection.Keys(); len(got) != 1 || got[0].Key != "hello" || got[0].NamespaceSlug != "app" {
		t.Errorf("prod projection keys = %+v, want only the prod-local input", got)
	}

	// A key input for a namespace outside the declared set (a ghost
	// namespace) is rejected by the projector validation.
	ghostKeys, err := domain.NewEnvironmentKeyInputs([]domain.EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "ghost", Key: "k"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs ghost: %v", err)
	}
	if _, err := fixture.projector.Project(background, application.ID, "dev", ghostKeys); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("Project with ghost-namespace key error = %v, want ErrInvalidDescriptor", err)
	}

	// Unknown environments and applications are honest errors.
	if _, err := fixture.projector.Project(background, application.ID, "staging", keys); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("Project unknown environment error = %v, want ErrEnvironmentNotFound", err)
	}
	if _, err := fixture.projector.Project(background, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Project unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// environmentsIntegratedProjectionCachedDescriptors proves on both backends
// that the optional revision-keyed descriptor cache (P1-009 review round 1,
// F2) preserves the integrated projection contract: unchanged structure is
// served from the cache, a namespace-set or ordered-locale-list change
// invalidates it through the structure revision, and an environment
// display-name change — which does NOT move the revision — still appears
// immediately because the order descriptor is never cached.
func environmentsIntegratedProjectionCachedDescriptors(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "cached-projection-app")

	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add en: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add app: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create dev: %v", err)
	}
	keys := emptyEnvironmentKeys(t)

	// Warm the cache, then project again at the same revision: identical
	// output, served from the cache.
	first, err := fixture.cachedProjector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("first cached Project: %v", err)
	}
	second, err := fixture.cachedProjector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("second cached Project: %v", err)
	}
	if second.Environment != first.Environment ||
		!reflect.DeepEqual(second.Locales.Locales(), first.Locales.Locales()) ||
		!reflect.DeepEqual(second.Namespaces.Slugs(), first.Namespaces.Slugs()) {
		t.Errorf("cached projection drifted: first=%+v second=%+v", first, second)
	}

	// A namespace-set change moves the structure revision: the cache must
	// invalidate and the projection must show the new namespace.
	if _, err := fixture.namespaces.Add(background, application.ID, "billing", "Billing"); err != nil {
		t.Fatalf("Add billing: %v", err)
	}
	third, err := fixture.cachedProjector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("third cached Project: %v", err)
	}
	if got := third.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app", "billing"}) {
		t.Errorf("cached projection namespaces after add = %v, want [app billing] (cache invalidated by the revision)", got)
	}

	// An ordered-locale-list change likewise invalidates the cache.
	if _, err := fixture.languages.Add(background, application.ID, "de", false); err != nil {
		t.Fatalf("Add de: %v", err)
	}
	fourth, err := fixture.cachedProjector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("fourth cached Project: %v", err)
	}
	if got := fourth.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("cached projection locales after add = %v, want [en de] (cache invalidated by the revision)", got)
	}

	// A display-name change does NOT move the structure revision: the sets
	// stay cached, but the order descriptor is read fresh, so the new display
	// name appears immediately (the soundness case for never caching it).
	if _, err := fixture.environments.UpdateDisplayName(background, application.ID, "dev", "Renamed Development"); err != nil {
		t.Fatalf("UpdateDisplayName: %v", err)
	}
	fifth, err := fixture.cachedProjector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("fifth cached Project: %v", err)
	}
	if fifth.Environment.DisplayName != "Renamed Development" {
		t.Errorf("cached projection display name = %q, want Renamed Development (order read fresh, never cached)", fifth.Environment.DisplayName)
	}
	if got := fifth.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app", "billing"}) {
		t.Errorf("cached projection namespaces = %v, want [app billing]", got)
	}

	// The cached projector honors the same error contract as the uncached one.
	if _, err := fixture.cachedProjector.Project(background, application.ID, "staging", keys); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("cached Project unknown environment error = %v, want ErrEnvironmentNotFound", err)
	}
	if _, err := fixture.cachedProjector.Project(background, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("cached Project unknown application error = %v, want ErrApplicationNotFound", err)
	}
	assertNoShellTables(t, ctx)
}

// environmentsZeroRowNewEnvironments proves on both backends that a new
// environment persists exactly one identity/linear-order row with zero keys
// and zero value rows (DOM-006): no environment_languages/
// environment_namespaces rows, no physical missing-value shell rows, no
// empty-shell key rows, and no change to the application-owned
// language/namespace rows.
func environmentsZeroRowNewEnvironments(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "zero-row-app")
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%q): %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "billing"} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add(%q): %v", slug, err)
		}
	}
	languagesBefore := countTable(t, ctx, "application_languages")
	namespacesBefore := countTable(t, ctx, "application_namespaces")

	created, err := fixture.environments.Create(background, application.ID, "dev", "Development")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ContentRevision != 0 {
		t.Errorf("new environment content revision = %d, want 0", created.ContentRevision)
	}
	if got := countTable(t, ctx, "environments"); got != 1 {
		t.Errorf("environments = %d rows, want exactly 1 identity row", got)
	}
	// Environment creation writes no application-owned rows and no shell
	// rows of any kind.
	if got := countTable(t, ctx, "application_languages"); got != languagesBefore {
		t.Errorf("application_languages = %d rows after environment creation, want unchanged %d", got, languagesBefore)
	}
	if got := countTable(t, ctx, "application_namespaces"); got != namespacesBefore {
		t.Errorf("application_namespaces = %d rows after environment creation, want unchanged %d", got, namespacesBefore)
	}
	assertNoShellTables(t, ctx)

	// The virtual projection of the new environment contains every
	// application namespace and language but zero keys, and the read-time
	// cell synthesis yields zero cells.
	projection, err := fixture.projector.Project(background, application.ID, "dev", emptyEnvironmentKeys(t))
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if got := projection.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("projection locales = %v, want every application language [en de]", got)
	}
	if got := projection.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app", "billing"}) {
		t.Errorf("projection namespaces = %v, want every application namespace [app billing]", got)
	}
	if got := projection.Keys(); len(got) != 0 {
		t.Errorf("projection keys = %+v, want zero keys", got)
	}
	if got := domain.SynthesizeCells(projection); len(got) != 0 {
		t.Errorf("synthesized cells = %+v, want zero for a zero-key environment", got)
	}
}

// environmentsMissingCellSynthesis proves on both backends that missing
// cells are synthesized at read/export time, never stored and never
// represented as empty strings (DOM-006 read/export behavior; the
// missing-versus-empty value semantics remain P2-006 scope).
func environmentsMissingCellSynthesis(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "cells-app")
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%q): %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "billing", "empty-ns"} {
		if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add(%q): %v", slug, err)
		}
	}
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create dev: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("Create prod: %v", err)
	}

	keys, err := domain.NewEnvironmentKeyInputs([]domain.EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	revisionBefore, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}

	projection, err := fixture.projector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("Project dev: %v", err)
	}
	cells := domain.SynthesizeCells(projection)
	// The complete matrix: 2 environment-local keys x 2 ordered locales.
	// The "empty-ns" namespace contributes no cells (no empty-shell key
	// rows). The order is deterministic: namespaces ASCII-sorted, keys in
	// input order, locales in application order.
	want := []domain.ProjectionCell{
		{NamespaceSlug: "app", Key: "hello", Locale: "en", State: domain.CellMissing},
		{NamespaceSlug: "app", Key: "hello", Locale: "de", State: domain.CellMissing},
		{NamespaceSlug: "billing", Key: "invoice.title", Locale: "en", State: domain.CellMissing},
		{NamespaceSlug: "billing", Key: "invoice.title", Locale: "de", State: domain.CellMissing},
	}
	if !reflect.DeepEqual(cells, want) {
		t.Errorf("SynthesizeCells = %+v, want %+v", cells, want)
	}
	for _, cell := range cells {
		if cell.State != domain.CellMissing {
			t.Errorf("cell %+v state = %v, want CellMissing (missing is never an empty string)", cell, cell.State)
		}
	}

	// The synthesis is read-time only: it writes no rows and moves no
	// revision.
	if got := countTable(t, ctx, "environments"); got != 2 {
		t.Errorf("environments = %d rows after synthesis, want 2", got)
	}
	revisionAfter, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions after synthesis: %v", err)
	}
	if revisionAfter.StructureRevision != revisionBefore.StructureRevision {
		t.Errorf("structure revision moved from %d to %d by read-time synthesis", revisionBefore.StructureRevision, revisionAfter.StructureRevision)
	}
	assertNoShellTables(t, ctx)

	// An environment with zero environment-local keys synthesizes zero
	// cells.
	emptyProjection, err := fixture.projector.Project(background, application.ID, "prod", keys)
	if err != nil {
		t.Fatalf("Project prod: %v", err)
	}
	if got := domain.SynthesizeCells(emptyProjection); len(got) != 0 {
		t.Errorf("prod cells = %+v, want zero (prod has no environment-local keys)", got)
	}
}

// environmentsStructureRevisionExportHashScope proves the DOM-011 revision
// and export-hash scope on both backends with the real stores:
// environment-only creation/reorder increment structureRevision but leave
// the export-structure hash unchanged; display metadata increments nothing;
// namespace-set and ordered-locale-list changes increment structureRevision
// and change only the exports whose declared sets change; default-source-only
// changes increment structureRevision without changing the hash; and an
// empty projection changes no contentRevision or translation values.
func environmentsStructureRevisionExportHashScope(t *testing.T, ctx *Context) {
	fixture := newEnvironmentFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "revision-app")
	other := fixture.createApplication(t, "unrelated-app")

	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add en: %v", err)
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add app: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Development"); err != nil {
		t.Fatalf("Create dev: %v", err)
	}
	keys := emptyEnvironmentKeys(t)
	project := func() domain.StructureProjection {
		t.Helper()
		projection, err := fixture.projector.Project(background, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("Project dev: %v", err)
		}
		return projection
	}
	baseline := project()
	baselineHash := projectionHashOf(t, baseline)
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	// Environment-only creation increments structureRevision but leaves the
	// export-structure hash unchanged (DOM-011).
	if _, err := fixture.environments.Create(background, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("Create prod: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
	if got := projectionHashOf(t, project()); got != baselineHash {
		t.Errorf("hash after environment-only creation = %q, want unchanged %q", got, baselineHash)
	}

	// Environment-only reorder increments structureRevision but leaves the
	// hash unchanged.
	if err := fixture.environments.Reorder(background, application.ID, []string{"prod", "dev"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+5)
	reordered := project()
	if reordered.Environment.Position != 1 {
		t.Errorf("dev position after reorder = %d, want 1", reordered.Environment.Position)
	}
	if got := projectionHashOf(t, reordered); got != baselineHash {
		t.Errorf("hash after environment-only reorder = %q, want unchanged %q", got, baselineHash)
	}

	// Environment display metadata increments nothing and changes no hash.
	if _, err := fixture.environments.UpdateDisplayName(background, application.ID, "dev", "Renamed"); err != nil {
		t.Fatalf("UpdateDisplayName: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+5)
	if got := projectionHashOf(t, project()); got != baselineHash {
		t.Errorf("hash after display-name change = %q, want unchanged %q", got, baselineHash)
	}

	// A namespace-set change through the REAL P1-008 store increments
	// structureRevision and changes the hash.
	if _, err := fixture.namespaces.Add(background, application.ID, "billing", "Billing"); err != nil {
		t.Fatalf("Add billing: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+6)
	namespaceHash := projectionHashOf(t, project())
	if namespaceHash == baselineHash {
		t.Error("hash unchanged after namespace-set change, want a changed hash")
	}

	// An ordered-locale-list change through the REAL P1-007 store increments
	// structureRevision and changes the hash.
	if _, err := fixture.languages.Add(background, application.ID, "de", false); err != nil {
		t.Fatalf("Add de: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+7)
	localeHash := projectionHashOf(t, project())
	if localeHash == namespaceHash {
		t.Error("hash unchanged after ordered-locale-list change, want a changed hash")
	}
	if err := fixture.languages.Reorder(background, application.ID, []string{"de", "en"}); err != nil {
		t.Fatalf("Reorder locales: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+8)
	reorderHash := projectionHashOf(t, project())
	if reorderHash == localeHash {
		t.Error("hash unchanged after locale reorder, want a changed hash (locale order is significant)")
	}

	// A default-source-only change through the REAL P1-007 store increments
	// structureRevision WITHOUT changing the hash: the default source is not
	// part of the hash input. The default source is still "en" here (adds
	// and reorders never moved it), so reassigning "de" is a real change.
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+9)
	afterSource := project()
	if afterSource.Locales.DefaultSource() != "de" {
		t.Errorf("default source = %q, want de", afterSource.Locales.DefaultSource())
	}
	if got := projectionHashOf(t, afterSource); got != reorderHash {
		t.Errorf("hash after default-source-only change = %q, want unchanged %q", got, reorderHash)
	}

	// An empty projection changes no contentRevision and no translation
	// values: both environments keep content revision 0, the structure
	// revision does not move, and the translation tables (migration 0010)
	// stay empty — structure operations never write translation rows.
	before, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	emptyProjection, err := fixture.projector.Project(background, application.ID, "prod", keys)
	if err != nil {
		t.Fatalf("Project prod: %v", err)
	}
	if got := domain.SynthesizeCells(emptyProjection); len(got) != 0 {
		t.Errorf("empty projection cells = %+v, want zero", got)
	}
	after, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions after empty projection: %v", err)
	}
	if after.StructureRevision != before.StructureRevision {
		t.Errorf("structure revision moved from %d to %d by an empty projection", before.StructureRevision, after.StructureRevision)
	}
	for _, slug := range []string{"dev", "prod"} {
		stored, err := fixture.environments.Get(background, application.ID, slug)
		if err != nil {
			t.Fatalf("Get(%q): %v", slug, err)
		}
		if stored.ContentRevision != 0 {
			t.Errorf("Get(%q) content revision = %d after empty projection, want 0", slug, stored.ContentRevision)
		}
	}
	assertNoShellTables(t, ctx)

	// Unrelated applications must not invalidate an operation (DOM-011).
	fixture.assertStructureRevision(t, other.ID, domain.InitialStructureRevision)
}
