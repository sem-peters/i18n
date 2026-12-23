package domain

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file covers the P1-009 integrated virtual-only projection acceptance
// in `make test` (DOM-006, DOM-011): the first integrated current/future
// projection over the REAL P1-007 LanguageStore and P1-008 NamespaceStore
// wired into the consumer ports, then-current future sets, zero-row new
// environments, read-time missing-cell synthesis, and the pure projector and
// synthesis goldens over stub ports (no database).
//
// Per the P1-009 plan text, acceptance remains structure-only with
// translation-aware behavior deferred to P2-006/P2-007: key inputs are
// caller-supplied identity only, no value rows exist, and missing cells are
// synthesized at read/export time, never stored and never represented as
// empty strings.

// TestIntegratedProjectionCurrentAndFuture is the first integrated
// current/future virtual-only projection acceptance on both backends
// (DOM-006, DOM-011): the projector wires the REAL P1-007 LanguageStore and
// P1-008 NamespaceStore into the consumer ports, adding a language or
// namespace changes subsequent projections without environment-shell writes,
// future environments use the then-current sets, and only environment-local
// key input appears in the output.
func TestEnvironmentIntegratedProjectionCurrentAndFuture(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "projection-app")

		// Real P1-007/P1-008 setup: one language, one namespace.
		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add language en: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add namespace app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}
		fixture.assertStructureRevision(t, application.ID, InitialStructureRevision+3)

		keys := emptyKeyInputs(t)
		initial, err := fixture.projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("Project dev: %v", err)
		}
		if initial.Environment != (EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}) {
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
		initialHash := projectionStructureHash(t, initial)

		// Adding a language and a namespace through the REAL stores changes
		// the SAME environment's subsequent projection with no
		// environment-shell writes.
		if _, err := fixture.languages.Add(ctx, application.ID, "de", false); err != nil {
			t.Fatalf("Add language de: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "billing", "Billing"); err != nil {
			t.Fatalf("Add namespace billing: %v", err)
		}
		updated, err := fixture.projector.Project(ctx, application.ID, "dev", keys)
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
		if updatedHash := projectionStructureHash(t, updated); updatedHash == initialHash {
			t.Error("export-structure hash unchanged after locale-list and namespace-set changes, want a changed hash")
		}
		// Only the application-owned rows were persisted: the environments
		// table still holds exactly the one identity row, and no shell or
		// translation table exists.
		if got := countRows(t, handle, "environments"); got != 1 {
			t.Errorf("environments = %d rows after language/namespace adds, want 1 (no environment-shell writes)", got)
		}
		if got := countRows(t, handle, "application_languages"); got != 2 {
			t.Errorf("application_languages = %d rows, want 2 application-owned rows", got)
		}
		if got := countRows(t, handle, "application_namespaces"); got != 2 {
			t.Errorf("application_namespaces = %d rows, want 2 application-owned rows", got)
		}
		assertNoShellTables(t, handle)

		// A FUTURE environment uses the then-current sets and starts with
		// zero keys and zero value rows.
		if _, err := fixture.environments.Create(ctx, application.ID, "prod", "Production"); err != nil {
			t.Fatalf("Create prod: %v", err)
		}
		future, err := fixture.projector.Project(ctx, application.ID, "prod", keys)
		if err != nil {
			t.Fatalf("Project prod: %v", err)
		}
		if future.Environment != (EnvironmentIdentity{Slug: "prod", DisplayName: "Production", Position: 1}) {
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
		if got := countRows(t, handle, "environments"); got != 2 {
			t.Errorf("environments = %d rows, want 2 identity rows", got)
		}
		for _, slug := range []string{"dev", "prod"} {
			stored, err := fixture.environments.Get(ctx, application.ID, slug)
			if err != nil {
				t.Fatalf("Get(%q): %v", slug, err)
			}
			if stored.ContentRevision != 0 {
				t.Errorf("Get(%q) content revision = %d, want 0", slug, stored.ContentRevision)
			}
		}

		// Only the projected environment's own key input appears.
		environmentKeys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
			{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
			{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
			{EnvironmentSlug: "prod", NamespaceSlug: "app", Key: "hello"},
		})
		if err != nil {
			t.Fatalf("NewEnvironmentKeyInputs: %v", err)
		}
		devProjection, err := fixture.projector.Project(ctx, application.ID, "dev", environmentKeys)
		if err != nil {
			t.Fatalf("Project dev with keys: %v", err)
		}
		if got := devProjection.Keys(); len(got) != 2 || got[0].Key != "hello" || got[1].Key != "invoice.title" {
			t.Errorf("dev projection keys = %+v, want the two dev-local inputs in order", got)
		}
		prodProjection, err := fixture.projector.Project(ctx, application.ID, "prod", environmentKeys)
		if err != nil {
			t.Fatalf("Project prod with keys: %v", err)
		}
		if got := prodProjection.Keys(); len(got) != 1 || got[0].Key != "hello" || got[0].NamespaceSlug != "app" {
			t.Errorf("prod projection keys = %+v, want only the prod-local input", got)
		}

		// A key input for a namespace outside the declared set (a ghost
		// namespace) is rejected by the projector validation.
		ghostKeys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
			{EnvironmentSlug: "dev", NamespaceSlug: "ghost", Key: "k"},
		})
		if err != nil {
			t.Fatalf("NewEnvironmentKeyInputs ghost: %v", err)
		}
		if _, err := fixture.projector.Project(ctx, application.ID, "dev", ghostKeys); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("Project with ghost-namespace key error = %v, want ErrInvalidDescriptor", err)
		}

		// Unknown environments and applications are honest errors.
		if _, err := fixture.projector.Project(ctx, application.ID, "staging", keys); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("Project unknown environment error = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.projector.Project(ctx, application.ID, "Invalid_Slug", keys); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Project invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if _, err := fixture.projector.Project(ctx, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Project unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestZeroRowNewEnvironments proves on both backends that a new environment
// persists exactly one identity/linear-order row with zero keys and zero
// value rows (DOM-006): no environment_languages/environment_namespaces rows,
// no physical missing-value shell rows, no empty-shell key rows, and no
// change to the application-owned language/namespace rows.
func TestEnvironmentZeroRowNewEnvironments(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "zero-row-app")
		for _, locale := range []string{"en", "de"} {
			if _, err := fixture.languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%q): %v", locale, err)
			}
		}
		for _, slug := range []string{"app", "billing"} {
			if _, err := fixture.namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add(%q): %v", slug, err)
			}
		}
		languagesBefore := countRows(t, handle, "application_languages")
		namespacesBefore := countRows(t, handle, "application_namespaces")

		created, err := fixture.environments.Create(ctx, application.ID, "dev", "Development")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if created.ContentRevision != 0 {
			t.Errorf("new environment content revision = %d, want 0", created.ContentRevision)
		}
		if got := countRows(t, handle, "environments"); got != 1 {
			t.Errorf("environments = %d rows, want exactly 1 identity row", got)
		}
		// Environment creation writes no application-owned rows and no shell
		// rows of any kind.
		if got := countRows(t, handle, "application_languages"); got != languagesBefore {
			t.Errorf("application_languages = %d rows after environment creation, want unchanged %d", got, languagesBefore)
		}
		if got := countRows(t, handle, "application_namespaces"); got != namespacesBefore {
			t.Errorf("application_namespaces = %d rows after environment creation, want unchanged %d", got, namespacesBefore)
		}
		assertNoShellTables(t, handle)

		// The virtual projection of the new environment contains every
		// application namespace and language but zero keys, and the read-time
		// cell synthesis yields zero cells.
		projection, err := fixture.projector.Project(ctx, application.ID, "dev", emptyKeyInputs(t))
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
		if got := SynthesizeCells(projection); len(got) != 0 {
			t.Errorf("synthesized cells = %+v, want zero for a zero-key environment", got)
		}
	})
}

// TestMissingCellSynthesisReadTime proves on both backends that missing
// cells are synthesized at read/export time, never stored and never
// represented as empty strings (DOM-006 read-time behavior; the
// missing-versus-empty value semantics remain P2-006 scope).
func TestEnvironmentMissingCellSynthesisReadTime(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newEnvironmentFixture(t, handle)
		application := fixture.createApplication(t, "cells-app")
		for _, locale := range []string{"en", "de"} {
			if _, err := fixture.languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%q): %v", locale, err)
			}
		}
		for _, slug := range []string{"app", "billing", "empty-ns"} {
			if _, err := fixture.namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add(%q): %v", slug, err)
			}
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "prod", "Production"); err != nil {
			t.Fatalf("Create prod: %v", err)
		}

		keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
			{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
			{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
		})
		if err != nil {
			t.Fatalf("NewEnvironmentKeyInputs: %v", err)
		}
		revisionBefore, err := fixture.applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}

		projection, err := fixture.projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("Project dev: %v", err)
		}
		cells := SynthesizeCells(projection)
		// The complete matrix: 2 environment-local keys x 2 ordered locales.
		// The "empty-ns" namespace contributes no cells (no empty-shell key
		// rows). The order is deterministic: namespaces ASCII-sorted, keys in
		// input order, locales in application order.
		want := []ProjectionCell{
			{NamespaceSlug: "app", Key: "hello", Locale: "en", State: CellMissing},
			{NamespaceSlug: "app", Key: "hello", Locale: "de", State: CellMissing},
			{NamespaceSlug: "billing", Key: "invoice.title", Locale: "en", State: CellMissing},
			{NamespaceSlug: "billing", Key: "invoice.title", Locale: "de", State: CellMissing},
		}
		if !reflect.DeepEqual(cells, want) {
			t.Errorf("SynthesizeCells = %+v, want %+v", cells, want)
		}
		for _, cell := range cells {
			if cell.State != CellMissing {
				t.Errorf("cell %+v state = %v, want CellMissing (missing is never an empty string)", cell, cell.State)
			}
			if cell.State.String() != "missing" {
				t.Errorf("cell state wire name = %q, want %q", cell.State.String(), "missing")
			}
		}

		// The synthesis is read-time only: it writes no rows and moves no
		// revision.
		if got := countRows(t, handle, "environments"); got != 2 {
			t.Errorf("environments = %d rows after synthesis, want 2", got)
		}
		revisionAfter, err := fixture.applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after synthesis: %v", err)
		}
		if revisionAfter.StructureRevision != revisionBefore.StructureRevision {
			t.Errorf("structure revision moved from %d to %d by read-time synthesis", revisionBefore.StructureRevision, revisionAfter.StructureRevision)
		}
		assertNoShellTables(t, handle)

		// An environment with zero environment-local keys synthesizes zero
		// cells.
		emptyProjection, err := fixture.projector.Project(ctx, application.ID, "prod", keys)
		if err != nil {
			t.Fatalf("Project prod: %v", err)
		}
		if got := SynthesizeCells(emptyProjection); len(got) != 0 {
			t.Errorf("prod cells = %+v, want zero (prod has no environment-local keys)", got)
		}
	})
}

// TestStructureProjectorGolden is the pure integrated-projector golden: the
// three consumer ports (stubbed with shared descriptors, no database)
// assemble exactly environment identity + application ordered locales +
// application namespaces sorted ASCII by slug + only the projected
// environment's local keys.
func TestEnvironmentStructureProjectorGolden(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	locales, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	namespaces, err := NewNamespaceSlugs([]string{"billing", "app", "a-1"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
		{Slug: "prod", DisplayName: "Production", Position: 1},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	projector := NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
	)
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "prod", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}

	dev, err := projector.Project(ctx, "01JZZZ000000000000000000001", "dev", keys)
	if err != nil {
		t.Fatalf("Project dev: %v", err)
	}
	if dev.Environment != (EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}) {
		t.Errorf("dev environment = %+v", dev.Environment)
	}
	if got := dev.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR"}) {
		t.Errorf("dev locales = %v, want application order preserved", got)
	}
	if dev.Locales.DefaultSource() != "en" {
		t.Errorf("dev default source = %q, want en", dev.Locales.DefaultSource())
	}
	if got := dev.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"a-1", "app", "billing"}) {
		t.Errorf("dev namespaces = %v, want ASCII-sorted [a-1 app billing]", got)
	}
	if got := dev.Keys(); len(got) != 1 || got[0].Key != "hello" || got[0].NamespaceSlug != "app" {
		t.Errorf("dev keys = %+v, want only the dev-local input", got)
	}

	prod, err := projector.Project(ctx, "01JZZZ000000000000000000001", "prod", keys)
	if err != nil {
		t.Fatalf("Project prod: %v", err)
	}
	if got := prod.Keys(); len(got) != 1 || got[0].Key != "invoice.title" || got[0].NamespaceSlug != "billing" {
		t.Errorf("prod keys = %+v, want only the prod-local input", got)
	}
}

// TestStructureProjectorErrors proves the pure projector's error behavior:
// unknown environment slugs, invalid slugs, and port errors propagate
// honestly so callers can map ErrApplicationNotFound.
func TestEnvironmentStructureProjectorErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	locales, err := NewOrderedLocales([]string{"en"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	namespaces, err := NewNamespaceSlugs(nil)
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	keys := emptyKeyInputs(t)
	projector := NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
	)
	if _, err := projector.Project(ctx, "01JZZZ000000000000000000001", "missing", keys); !errors.Is(err, ErrEnvironmentNotFound) {
		t.Errorf("Project unknown environment error = %v, want ErrEnvironmentNotFound", err)
	}
	if _, err := projector.Project(ctx, "01JZZZ000000000000000000001", "Invalid_Slug", keys); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("Project invalid slug error = %v, want ErrInvalidSlug", err)
	}

	failing := NewStructureProjector(
		stubEnvironmentPort{err: ErrApplicationNotFound},
		stubLanguagePort{locales: locales},
		stubNamespacePort{slugs: namespaces},
	)
	if _, err := failing.Project(ctx, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("Project environment-port error = %v, want ErrApplicationNotFound", err)
	}
	failing = NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{err: ErrApplicationNotFound},
		stubNamespacePort{slugs: namespaces},
	)
	if _, err := failing.Project(ctx, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("Project language-port error = %v, want ErrApplicationNotFound", err)
	}
	failing = NewStructureProjector(
		stubEnvironmentPort{order: order},
		stubLanguagePort{locales: locales},
		stubNamespacePort{err: ErrApplicationNotFound},
	)
	if _, err := failing.Project(ctx, "01MISSING000000000000000001", "dev", keys); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("Project namespace-port error = %v, want ErrApplicationNotFound", err)
	}
}

// TestEnvironmentSynthesizeCellsGolden is the pure missing-cell synthesis
// golden: the complete namespace x key x locale matrix is enumerated
// deterministically, every cell is synthesized as missing (never an empty
// string), namespaces without environment-local keys contribute no cells, and
// an empty projection yields zero cells.
func TestEnvironmentSynthesizeCellsGolden(t *testing.T) {
	t.Parallel()
	// The zero value of CellState is deliberately invalid, not missing
	// (P1-009 review round 1): a zero-value cell must not read as "missing".
	if CellState(0) != CellStateInvalid {
		t.Errorf("CellState(0) = %v, want CellStateInvalid", CellState(0))
	}
	if CellState(0) == CellMissing {
		t.Error("CellState(0) == CellMissing; the zero value must be invalid, not missing")
	}
	if CellStateInvalid.String() != "invalid" {
		t.Errorf("CellStateInvalid.String() = %q, want %q", CellStateInvalid.String(), "invalid")
	}
	if CellMissing.String() != "missing" {
		t.Errorf("CellMissing.String() = %q, want %q", CellMissing.String(), "missing")
	}
	locales, err := NewOrderedLocales([]string{"en", "de"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	namespaces, err := NewNamespaceSlugs([]string{"billing", "app", "empty-ns"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	environment := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	projection, err := ProjectStructure(environment, locales, namespaces, keys)
	if err != nil {
		t.Fatalf("ProjectStructure: %v", err)
	}
	want := []ProjectionCell{
		{NamespaceSlug: "app", Key: "hello", Locale: "en", State: CellMissing},
		{NamespaceSlug: "app", Key: "hello", Locale: "de", State: CellMissing},
		{NamespaceSlug: "billing", Key: "invoice.title", Locale: "en", State: CellMissing},
		{NamespaceSlug: "billing", Key: "invoice.title", Locale: "de", State: CellMissing},
	}
	if got := SynthesizeCells(projection); !reflect.DeepEqual(got, want) {
		t.Errorf("SynthesizeCells = %+v, want %+v", got, want)
	}

	// A zero-key projection yields zero cells: an empty projection changes
	// no contentRevision and no translation values.
	emptyProjection, err := ProjectStructure(environment, locales, namespaces, emptyKeyInputs(t))
	if err != nil {
		t.Fatalf("ProjectStructure empty: %v", err)
	}
	if got := SynthesizeCells(emptyProjection); len(got) != 0 {
		t.Errorf("SynthesizeCells empty = %+v, want zero cells", got)
	}
}
