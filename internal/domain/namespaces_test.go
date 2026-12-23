package domain

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file covers the P1-008 application-owned namespace primitives in
// `make test`: namespace add/remove/list on both backends, the ASCII-sorted
// NamespaceSlugs port descriptor, structure-revision effects, atomicity, the
// virtual-only projector goldens using synthetic locales (no P1-007
// service/files), empty-key input handling, export-structure-hash scope,
// P1-007 isolation, route absence, and the prohibited-shell-row catalog.
//
// Per the P1-008 plan text, integrated current/future environment acceptance
// remains P1-009; translation values are implemented separately by P2-006
// (internal/domain/translations.go, migration 0010) and are out of this
// file's scope. The conformance suite (make conformance SUITE=namespaces)
// covers only real dual-backend application-owned namespace behavior.

// newNamespaceFixture builds the application and namespace stores over one
// handle with a shared manual clock and deterministic ID generator.
func newNamespaceFixture(t *testing.T, handle *contract.Handle) (*ApplicationStore, *NamespaceStore, *testutil.ManualClock) {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	return applications, namespaces, clock
}

// TestNamespaceAddGetListRemove covers the basic namespace lifecycle on both
// backends: add, get, ASCII-sorted list, and basic remove (DOM-005).
func TestNamespaceAddGetListRemove(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, clock := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "namespace-app")

		// An application creates zero namespaces unless explicitly defined
		// (DOM-003).
		empty, err := namespaces.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication empty: %v", err)
		}
		if len(empty) != 0 {
			t.Errorf("ListForApplication = %d rows, want 0 for a fresh application", len(empty))
		}

		created, err := namespaces.Add(ctx, application.ID, "billing", "Billing")
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		if created.ApplicationID != application.ID || created.Slug != "billing" || created.DisplayName != "Billing" {
			t.Errorf("Add = %+v", created)
		}
		if !created.CreatedAt.Equal(clock.Now()) || !created.UpdatedAt.Equal(clock.Now()) {
			t.Errorf("timestamps = %v/%v, want the injected clock %v", created.CreatedAt, created.UpdatedAt, clock.Now())
		}

		got, err := namespaces.Get(ctx, application.ID, "billing")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.ApplicationID != created.ApplicationID || got.Slug != created.Slug || got.DisplayName != created.DisplayName ||
			!got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) {
			t.Errorf("Get = %+v, want %+v", got, created)
		}

		// List returns every row sorted ascending by slug in ASCII byte
		// order, independent of insertion order.
		for _, slug := range []string{"app", "a-1", "aa"} {
			if _, err := namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add(%q): %v", slug, err)
			}
		}
		list, err := namespaces.ListForApplication(ctx, application.ID)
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

		// Basic remove deletes only the application-owned row.
		if err := namespaces.Remove(ctx, application.ID, "billing"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if _, err := namespaces.Get(ctx, application.ID, "billing"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("Get after Remove error = %v, want ErrNamespaceNotFound", err)
		}
		remaining, err := namespaces.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication after Remove: %v", err)
		}
		if len(remaining) != 3 {
			t.Errorf("ListForApplication after Remove = %d rows, want 3", len(remaining))
		}
	})
}

// TestNamespaceAddValidation covers slug and display-name validation,
// application-scoped slug uniqueness, and unknown-application handling
// (DOM-002, DOM-005).
func TestNamespaceAddValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "validation-app")

		for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b", strings.Repeat("a", 33)} {
			if _, err := namespaces.Add(ctx, application.ID, slug, "Name"); !errors.Is(err, ErrInvalidSlug) {
				t.Errorf("Add(%q) error = %v, want ErrInvalidSlug", slug, err)
			}
		}
		for _, name := range []string{"", " padded", "padded ", strings.Repeat("x", 201)} {
			if _, err := namespaces.Add(ctx, application.ID, "valid-slug", name); !errors.Is(err, ErrInvalidDisplayName) {
				t.Errorf("Add display name %q error = %v, want ErrInvalidDisplayName", name, err)
			}
		}
		if got := countRows(t, handle, "application_namespaces"); got != 0 {
			t.Errorf("application_namespaces = %d rows after rejected adds, want 0", got)
		}

		if _, err := namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add: %v", err)
		}
		if _, err := namespaces.Add(ctx, application.ID, "app", "Duplicate"); !errors.Is(err, ErrDuplicateNamespaceSlug) {
			t.Errorf("duplicate Add error = %v, want ErrDuplicateNamespaceSlug", err)
		}
		if got := countRows(t, handle, "application_namespaces"); got != 1 {
			t.Errorf("application_namespaces = %d rows after duplicate add, want 1", got)
		}

		// Namespace slugs are unique within their application, not
		// instance-wide: the same slug in another application is independent.
		other := createTestApplication(t, applications, "other-app")
		if _, err := namespaces.Add(ctx, other.ID, "app", "Other App Namespace"); err != nil {
			t.Errorf("Add same slug in another application: %v", err)
		}

		if _, err := namespaces.Add(ctx, "01MISSING000000000000000001", "app", "App"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestNamespaceRemoveAndGetSemantics covers removal and point-lookup
// sentinel behavior on both backends.
func TestNamespaceRemoveAndGetSemantics(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "remove-app")
		if _, err := namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add: %v", err)
		}

		if err := namespaces.Remove(ctx, application.ID, "missing"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("Remove missing error = %v, want ErrNamespaceNotFound", err)
		}
		if err := namespaces.Remove(ctx, application.ID, "Invalid_Slug"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Remove invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if err := namespaces.Remove(ctx, "01MISSING000000000000000001", "app"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Remove unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := namespaces.Get(ctx, application.ID, "missing"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("Get missing error = %v, want ErrNamespaceNotFound", err)
		}
		if _, err := namespaces.Get(ctx, application.ID, "Invalid_Slug"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("Get invalid slug error = %v, want ErrInvalidSlug (validated like Add/Remove)", err)
		}
		if _, err := namespaces.Get(ctx, "01MISSING000000000000000001", "app"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Get unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := namespaces.ListForApplication(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ListForApplication unknown application error = %v, want ErrApplicationNotFound", err)
		}

		// A failed removal writes nothing: the row survives.
		if err := namespaces.Remove(ctx, application.ID, "missing"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Fatalf("Remove missing error = %v, want ErrNamespaceNotFound", err)
		}
		if _, err := namespaces.Get(ctx, application.ID, "app"); err != nil {
			t.Errorf("Get after failed removals: %v", err)
		}

		// A successful removal is not idempotent: the second remove fails.
		if err := namespaces.Remove(ctx, application.ID, "app"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if err := namespaces.Remove(ctx, application.ID, "app"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("second Remove error = %v, want ErrNamespaceNotFound", err)
		}
	})
}

// TestNamespaceUpdateDisplayName covers mutable display names on both
// backends (DOM-002): the display name changes, the immutable slug and
// CreatedAt stay put, UpdatedAt moves to the injected clock, and — per
// DOM-011/ADR-0017 — a display-metadata change does NOT increment the
// application structure revision (only namespace-set changes do).
func TestNamespaceUpdateDisplayName(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, clock := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "rename-app")

		created, err := namespaces.Add(ctx, application.ID, "app", "App")
		if err != nil {
			t.Fatalf("Add: %v", err)
		}
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}

		clock.Advance(1000)
		updated, err := namespaces.UpdateDisplayName(ctx, application.ID, "app", "Renamed App")
		if err != nil {
			t.Fatalf("UpdateDisplayName: %v", err)
		}
		if updated.DisplayName != "Renamed App" || updated.Slug != "app" {
			t.Errorf("updated = %+v, want display-name change only", updated)
		}
		if !updated.UpdatedAt.Equal(clock.Now()) {
			t.Errorf("UpdatedAt = %v, want the advanced clock %v", updated.UpdatedAt, clock.Now())
		}
		if !updated.CreatedAt.Equal(created.CreatedAt) {
			t.Errorf("CreatedAt changed: %v -> %v", created.CreatedAt, updated.CreatedAt)
		}

		// The change persists and reads back through Get and the list.
		got, err := namespaces.Get(ctx, application.ID, "app")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.DisplayName != "Renamed App" || !got.UpdatedAt.Equal(clock.Now()) {
			t.Errorf("Get after update = %+v", got)
		}

		// Display metadata never increments the structure revision.
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after update: %v", err)
		}
		if after.StructureRevision != before.StructureRevision {
			t.Errorf("structure revision = %d after display-name change, want unchanged %d (DOM-011)",
				after.StructureRevision, before.StructureRevision)
		}

		// Reassigning the CURRENT display name is an actual-change no-op
		// (review M2, matching the sibling structure stores): no UPDATE runs,
		// UpdatedAt stays put, and the structure revision does not move.
		noop, err := namespaces.UpdateDisplayName(ctx, application.ID, "app", "Renamed App")
		if err != nil {
			t.Fatalf("UpdateDisplayName no-op: %v", err)
		}
		if noop.DisplayName != "Renamed App" || !noop.UpdatedAt.Equal(got.UpdatedAt) {
			t.Errorf("no-op update = %+v, want the stored row unchanged (UpdatedAt %v)", noop, got.UpdatedAt)
		}
		afterNoop, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after no-op: %v", err)
		}
		if afterNoop.StructureRevision != before.StructureRevision {
			t.Errorf("structure revision = %d after no-op update, want unchanged %d", afterNoop.StructureRevision, before.StructureRevision)
		}

		// Validation and sentinel behavior match Add/Remove/Get.
		if _, err := namespaces.UpdateDisplayName(ctx, application.ID, "Invalid_Slug", "Name"); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("UpdateDisplayName invalid slug error = %v, want ErrInvalidSlug", err)
		}
		if _, err := namespaces.UpdateDisplayName(ctx, application.ID, "app", ""); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("UpdateDisplayName empty name error = %v, want ErrInvalidDisplayName", err)
		}
		if _, err := namespaces.UpdateDisplayName(ctx, application.ID, "missing", "Name"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("UpdateDisplayName missing error = %v, want ErrNamespaceNotFound", err)
		}
		if _, err := namespaces.UpdateDisplayName(ctx, "01MISSING000000000000000001", "app", "Name"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("UpdateDisplayName unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestNamespaceSlugsPortASCIISorting proves the NamespacePort implementation
// on both backends: the returned descriptor is sorted ascending by ASCII byte
// order regardless of insertion order, an application without namespaces
// yields the valid empty descriptor, and an unknown application returns
// ErrApplicationNotFound (DOM-005).
func TestNamespaceSlugsPortASCIISorting(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "slugs-app")

		// Empty set is valid: zero namespaces unless explicitly defined.
		empty, err := namespaces.NamespaceSlugs(ctx, application.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs empty: %v", err)
		}
		if empty.Len() != 0 {
			t.Errorf("empty NamespaceSlugs Len() = %d, want 0", empty.Len())
		}

		// Insert in deliberately non-ASCII order. ASCII byte order:
		// '-'(0x2d) < '1'(0x31) < 'a'(0x61) < 'b'(0x62).
		for _, slug := range []string{"billing", "app", "aa", "a1", "a-1"} {
			if _, err := namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add(%q): %v", slug, err)
			}
		}
		descriptor, err := namespaces.NamespaceSlugs(ctx, application.ID)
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

		if _, err := namespaces.NamespaceSlugs(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("NamespaceSlugs unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestNamespaceStructureRevisionEffects proves the DOM-011 structure-revision
// effects on both backends: every committed namespace-set change increments
// the application structure revision exactly once, failed operations write no
// revision increment, and unrelated applications are unaffected.
func TestNamespaceStructureRevisionEffects(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "revision-app")
		other := createTestApplication(t, applications, "unrelated-app")

		revisions, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if revisions.StructureRevision != InitialStructureRevision {
			t.Fatalf("initial structure revision = %d, want %d", revisions.StructureRevision, InitialStructureRevision)
		}

		// Each committed add increments the structure revision once.
		if _, err := namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add: %v", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+1)
		if _, err := namespaces.Add(ctx, application.ID, "billing", "Billing"); err != nil {
			t.Fatalf("Add second: %v", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+2)

		// A rejected duplicate add writes no revision increment.
		if _, err := namespaces.Add(ctx, application.ID, "app", "Duplicate"); !errors.Is(err, ErrDuplicateNamespaceSlug) {
			t.Fatalf("duplicate Add error = %v, want ErrDuplicateNamespaceSlug", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+2)

		// A committed remove increments the structure revision once.
		if err := namespaces.Remove(ctx, application.ID, "billing"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+3)

		// A rejected remove writes no revision increment.
		if err := namespaces.Remove(ctx, application.ID, "billing"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Fatalf("second Remove error = %v, want ErrNamespaceNotFound", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+3)

		// Unrelated applications must not invalidate an operation (DOM-011).
		otherRevisions, err := applications.Revisions(ctx, other.ID)
		if err != nil {
			t.Fatalf("Revisions other: %v", err)
		}
		if otherRevisions.StructureRevision != InitialStructureRevision {
			t.Errorf("unrelated application structure revision = %d, want untouched %d",
				otherRevisions.StructureRevision, InitialStructureRevision)
		}
	})
}

// assertStructureRevision reads the application structure revision and
// compares it with the wanted value.
func assertStructureRevision(t *testing.T, applications *ApplicationStore, applicationID string, want int64) {
	t.Helper()
	revisions, err := applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if revisions.StructureRevision != want {
		t.Errorf("structure revision = %d, want %d", revisions.StructureRevision, want)
	}
}

// TestNamespaceAddRemoveAtomicity proves the namespace row change and its
// structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both, leaving neither the row
// change nor the revision increment.
func TestNamespaceAddRemoveAtomicity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, clock := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "atomic-app")

		// Add rolls back entirely: no row, no revision increment.
		hooks := &failBeforeCommitHooks{err: errors.New("injected before-commit failure")}
		hooked := NewNamespaceStore(handle.DB, handle.Backend, WithClock(clock.Now), WithTxHooks(hooks))
		if _, err := hooked.Add(ctx, application.ID, "app", "App"); err == nil {
			t.Fatal("Add with injected before-commit failure succeeded, want error")
		}
		if got := countRows(t, handle, "application_namespaces"); got != 0 {
			t.Errorf("application_namespaces = %d rows after rolled-back add, want 0", got)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision)

		// Remove rolls back entirely: the row survives and the revision is
		// unchanged.
		if _, err := namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add: %v", err)
		}
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if err := hooked.Remove(ctx, application.ID, "app"); err == nil {
			t.Fatal("Remove with injected before-commit failure succeeded, want error")
		}
		if _, err := namespaces.Get(ctx, application.ID, "app"); err != nil {
			t.Errorf("namespace row lost despite rolled-back remove: %v", err)
		}
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after rolled-back remove: %v", err)
		}
		if after.StructureRevision != before.StructureRevision {
			t.Errorf("structure revision = %d after rolled-back remove, want unchanged %d",
				after.StructureRevision, before.StructureRevision)
		}
	})
}

// TestNamespaceCrossApplicationIsolation proves namespace rows and revision
// effects are application-scoped on both backends (DOM-005, DOM-011).
func TestNamespaceCrossApplicationIsolation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		first := createTestApplication(t, applications, "first-app")
		second := createTestApplication(t, applications, "second-app")

		if _, err := namespaces.Add(ctx, first.ID, "shared", "First Shared"); err != nil {
			t.Fatalf("Add first: %v", err)
		}
		if _, err := namespaces.Add(ctx, second.ID, "shared", "Second Shared"); err != nil {
			t.Fatalf("Add second: %v", err)
		}
		if _, err := namespaces.Add(ctx, second.ID, "second-only", "Second Only"); err != nil {
			t.Fatalf("Add second-only: %v", err)
		}

		firstSlugs, err := namespaces.NamespaceSlugs(ctx, first.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs first: %v", err)
		}
		if got := firstSlugs.Slugs(); !reflect.DeepEqual(got, []string{"shared"}) {
			t.Errorf("first application slugs = %v, want [shared]", got)
		}
		secondSlugs, err := namespaces.NamespaceSlugs(ctx, second.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs second: %v", err)
		}
		if got := secondSlugs.Slugs(); !reflect.DeepEqual(got, []string{"second-only", "shared"}) {
			t.Errorf("second application slugs = %v, want [second-only shared]", got)
		}

		// Removing from one application leaves the other untouched.
		if err := namespaces.Remove(ctx, first.ID, "shared"); err != nil {
			t.Fatalf("Remove first: %v", err)
		}
		if _, err := namespaces.Get(ctx, second.ID, "shared"); err != nil {
			t.Errorf("second application namespace lost after first application remove: %v", err)
		}
		assertStructureRevision(t, applications, first.ID, InitialStructureRevision+2)
		assertStructureRevision(t, applications, second.ID, InitialStructureRevision+2)
	})
}

// syntheticLocales returns the synthetic ordered-locale input P1-008 tests
// use in place of the P1-007 language service, which this task must not
// depend on.
func syntheticLocales(t *testing.T) OrderedLocales {
	t.Helper()
	locales, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	return locales
}

// TestProjectStructureGolden is the pure virtual-projector golden using
// synthetic locales: the output is environment identity + application ordered
// locales + application namespaces sorted ASCII by slug + only the
// environment-local keys supplied as input (DOM-005, DOM-011).
func TestNamespaceProjectStructureGolden(t *testing.T) {
	t.Parallel()
	locales := syntheticLocales(t)
	namespaces, err := NewNamespaceSlugs([]string{"billing", "app", "a-1"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "prod", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}

	dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
	projection, err := ProjectStructure(dev, locales, namespaces, keys)
	if err != nil {
		t.Fatalf("ProjectStructure: %v", err)
	}

	// Environment identity is carried through exactly.
	if projection.Environment != dev {
		t.Errorf("Environment = %+v, want %+v", projection.Environment, dev)
	}
	// Application ordered locales are preserved exactly, including the
	// default source.
	if got := projection.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR"}) {
		t.Errorf("Locales = %v, want application order [en de pt-BR]", got)
	}
	if projection.Locales.DefaultSource() != "en" {
		t.Errorf("DefaultSource = %q, want en", projection.Locales.DefaultSource())
	}
	// Application namespaces are sorted ASCII by slug regardless of input
	// order.
	if got := projection.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"a-1", "app", "billing"}) {
		t.Errorf("Namespaces = %v, want ASCII-sorted [a-1 app billing]", got)
	}
	// Only the environment-local keys supplied as input appear, in input
	// order; the prod key is excluded from the dev projection.
	projected := projection.Keys()
	if len(projected) != 2 {
		t.Fatalf("Keys = %d, want the 2 dev inputs", len(projected))
	}
	if projected[0].Key != "hello" || projected[0].NamespaceSlug != "app" {
		t.Errorf("Keys[0] = %+v, want dev/app/hello", projected[0])
	}
	if projected[1].Key != "invoice.title" || projected[1].NamespaceSlug != "billing" {
		t.Errorf("Keys[1] = %+v, want dev/billing/invoice.title", projected[1])
	}

	// The same input projects a different environment independently.
	prod := EnvironmentIdentity{Slug: "prod", DisplayName: "Production", Position: 1}
	prodProjection, err := ProjectStructure(prod, locales, namespaces, keys)
	if err != nil {
		t.Fatalf("ProjectStructure prod: %v", err)
	}
	prodKeys := prodProjection.Keys()
	if len(prodKeys) != 1 || prodKeys[0].EnvironmentSlug != "prod" {
		t.Errorf("prod Keys = %+v, want only the prod input", prodKeys)
	}
}

// TestNamespaceProjectStructureKeysCopyOnRead proves the projection's key
// slice cannot be mutated through the accessor: Keys returns a copy on every
// call, so caller mutation cannot change the projection (UX m8).
func TestNamespaceProjectStructureKeysCopyOnRead(t *testing.T) {
	t.Parallel()
	locales := syntheticLocales(t)
	namespaces, err := NewNamespaceSlugs([]string{"app"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
	projection, err := ProjectStructure(dev, locales, namespaces, keys)
	if err != nil {
		t.Fatalf("ProjectStructure: %v", err)
	}

	first := projection.Keys()
	first[0].Key = "mutated"
	first = append(first, EnvironmentLocalKeyInput{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "injected"})
	second := projection.Keys()
	if len(second) != 1 || second[0].Key != "hello" {
		t.Errorf("Keys() after caller mutation = %+v, want the original single input", second)
	}
}

// TestNamespaceProjectStructureEmptyKeyInput covers empty-key input handling:
// an empty key input set is valid, projects zero keys, and key inputs supplied
// for other environments never leak into the projection (DOM-006: a new
// environment has zero keys).
func TestNamespaceProjectStructureEmptyKeyInput(t *testing.T) {
	t.Parallel()
	locales := syntheticLocales(t)
	namespaces, err := NewNamespaceSlugs([]string{"app"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	emptyKeys, err := NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(nil): %v", err)
	}
	dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}

	projection, err := ProjectStructure(dev, locales, namespaces, emptyKeys)
	if err != nil {
		t.Fatalf("ProjectStructure with empty keys: %v", err)
	}
	if got := projection.Keys(); len(got) != 0 {
		t.Errorf("Keys = %+v, want zero keys for empty input", got)
	}
	// The namespaces and locales still project: an empty shell is virtual,
	// with no key rows created for it.
	if projection.Namespaces.Len() != 1 || projection.Locales.Len() != 3 {
		t.Errorf("projection = %+v, want namespaces and locales intact", projection)
	}

	// Key inputs supplied only for other environments project zero keys.
	otherKeys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "prod", NamespaceSlug: "app", Key: "hello"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	projection, err = ProjectStructure(dev, locales, namespaces, otherKeys)
	if err != nil {
		t.Fatalf("ProjectStructure with other-environment keys: %v", err)
	}
	if got := projection.Keys(); len(got) != 0 {
		t.Errorf("Keys = %+v, want zero keys (inputs belong to prod)", got)
	}
}

// TestNamespaceProjectStructureValidation covers projector input validation:
// every one of the four inputs is validated, not just the environment
// identity, so a zero-value or bypassed descriptor cannot silently project an
// invalid structure when P1-009 wires real ports into the function. Key-input
// grammar is validated once at construction (NewEnvironmentKeyInputs); per
// call only the projected environment's inputs are re-checked with cheap
// checks (P1-009 review round 1, F2) — see the case comments below.
func TestNamespaceProjectStructureValidation(t *testing.T) {
	t.Parallel()
	locales := syntheticLocales(t)
	namespaces, err := NewNamespaceSlugs([]string{"app"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	keys, err := NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}

	// Environment identity validation.
	if _, err := ProjectStructure(EnvironmentIdentity{Slug: "Dev", DisplayName: "Development", Position: 0}, locales, namespaces, keys); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid environment slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := ProjectStructure(EnvironmentIdentity{Slug: "dev", DisplayName: "", Position: 0}, locales, namespaces, keys); !errors.Is(err, ErrInvalidDisplayName) {
		t.Errorf("empty display name error = %v, want ErrInvalidDisplayName", err)
	}
	if _, err := ProjectStructure(EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: -1}, locales, namespaces, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("negative position error = %v, want ErrInvalidDescriptor", err)
	}

	// OrderedLocales validation: a zero-value descriptor (which
	// NewOrderedLocales explicitly rejects) must not pass through with
	// err=nil and yield a projection with zero locales (DOM-003).
	if _, err := ProjectStructure(dev, OrderedLocales{}, namespaces, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("zero-value locales error = %v, want ErrInvalidDescriptor (at least one locale required)", err)
	}
	// A default source outside the list is rejected even when the list
	// itself is non-empty. OrderedLocales fields are unexported, so this
	// bypass case is constructed inside the package.
	bypassed := OrderedLocales{locales: []string{"en", "de"}, defaultSource: "fr"}
	if _, err := ProjectStructure(dev, bypassed, namespaces, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("default source outside list error = %v, want ErrInvalidDescriptor", err)
	}
	// Duplicate locales are rejected on a bypassed descriptor.
	duplicated := OrderedLocales{locales: []string{"en", "en"}, defaultSource: "en"}
	if _, err := ProjectStructure(dev, duplicated, namespaces, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate locale error = %v, want ErrInvalidDescriptor", err)
	}
	// An invalid locale tag inside a bypassed descriptor is rejected with
	// the grammar sentinel.
	invalidTag := OrderedLocales{locales: []string{"en", "EN"}, defaultSource: "en"}
	if _, err := ProjectStructure(dev, invalidTag, namespaces, keys); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("invalid locale tag error = %v, want ErrInvalidLocale", err)
	}

	// NamespaceSlugs validation: invalid slug, duplicate slug, and unsorted
	// slugs are rejected on bypassed descriptors; the empty set stays valid.
	invalidSlugSet := NamespaceSlugs{slugs: []string{"App"}}
	if _, err := ProjectStructure(dev, locales, invalidSlugSet, keys); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid namespace slug error = %v, want ErrInvalidSlug", err)
	}
	duplicateSlugSet := NamespaceSlugs{slugs: []string{"app", "app"}}
	if _, err := ProjectStructure(dev, locales, duplicateSlugSet, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate namespace slug error = %v, want ErrInvalidDescriptor", err)
	}
	unsortedSet := NamespaceSlugs{slugs: []string{"billing", "app"}}
	if _, err := ProjectStructure(dev, locales, unsortedSet, keys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("unsorted namespace set error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := ProjectStructure(dev, locales, NamespaceSlugs{}, keys); err != nil {
		t.Errorf("empty namespace set error = %v, want nil (zero namespaces unless explicitly defined)", err)
	}

	// EnvironmentKeyInputs validation on bypassed descriptors. Per the P1-009
	// review-round-1 F2 contract, slug grammar and duplicate identities are
	// validated ONCE at construction (NewEnvironmentKeyInputs is the single
	// grammar-validation point); per call, only the PROJECTED environment's
	// inputs are re-checked, with cheap checks only (no regex). Inputs that
	// do not match the projected environment are excluded from the output
	// without per-call re-validation — they are validated when their own
	// environment is projected.
	invalidEnvKeys := EnvironmentKeyInputs{inputs: []EnvironmentLocalKeyInput{
		{EnvironmentSlug: "Dev", NamespaceSlug: "app", Key: "k"},
	}}
	// "Dev" does not match the projected "dev", so the bypassed input is
	// excluded from the output rather than re-validated per call.
	if projection, err := ProjectStructure(dev, locales, namespaces, invalidEnvKeys); err != nil {
		t.Errorf("non-matching bypassed key input error = %v, want nil (excluded from the projection)", err)
	} else if got := projection.Keys(); len(got) != 0 {
		t.Errorf("Keys = %+v, want zero (input belongs to no projected environment)", got)
	}
	// A bypassed input that DOES match the projected environment is still
	// re-checked per call: an invalid namespace slug cannot be a member of
	// the validated declared set and is rejected as a ghost-namespace key.
	invalidNamespaceKeys := EnvironmentKeyInputs{inputs: []EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "My_App", Key: "k"},
	}}
	if _, err := ProjectStructure(dev, locales, namespaces, invalidNamespaceKeys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("invalid key-input namespace slug error = %v, want ErrInvalidDescriptor (ghost-namespace rejection)", err)
	}
	emptyKeyKeys := EnvironmentKeyInputs{inputs: []EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: ""},
	}}
	if _, err := ProjectStructure(dev, locales, namespaces, emptyKeyKeys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("empty key error = %v, want ErrInvalidDescriptor", err)
	}
	duplicateKeys := EnvironmentKeyInputs{inputs: []EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "k"},
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "k"},
	}}
	if _, err := ProjectStructure(dev, locales, namespaces, duplicateKeys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate key input error = %v, want ErrInvalidDescriptor", err)
	}

	// Ghost-namespace keys are rejected for the projected environment: a key
	// input referencing a namespace outside the declared set fails even when
	// the namespace slug itself is grammatically valid.
	ghostKeys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "ghost", Key: "k"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(ghost): %v", err)
	}
	if _, err := ProjectStructure(dev, locales, namespaces, ghostKeys); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("ghost-namespace key error = %v, want ErrInvalidDescriptor", err)
	}
	// A ghost key belonging to ANOTHER environment is excluded from this
	// projection (it cannot appear in the output) and is rejected when its
	// own environment is projected — the output-safety invariant holds
	// without re-validating the whole cross-environment input set per call.
	ghostOtherEnv, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "prod", NamespaceSlug: "ghost", Key: "k"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(ghost other env): %v", err)
	}
	if projection, err := ProjectStructure(dev, locales, namespaces, ghostOtherEnv); err != nil {
		t.Errorf("other-environment ghost key error = %v, want nil (excluded from the dev projection)", err)
	} else if got := projection.Keys(); len(got) != 0 {
		t.Errorf("Keys = %+v, want zero (input belongs to prod)", got)
	}
	prod := EnvironmentIdentity{Slug: "prod", DisplayName: "Production", Position: 1}
	if _, err := ProjectStructure(prod, locales, namespaces, ghostOtherEnv); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("ghost-namespace key in its own environment error = %v, want ErrInvalidDescriptor", err)
	}

	// A zero-value key input set remains valid: a new environment has zero
	// keys.
	if _, err := ProjectStructure(dev, locales, namespaces, EnvironmentKeyInputs{}); err != nil {
		t.Errorf("zero-value key inputs error = %v, want nil", err)
	}
}

// TestNamespaceProjectStructureExportHashScope proves the DOM-011 export-structure
// scope of the virtual projector: the export-structure hash computed from
// the projection's declared ordered locale list and namespace set changes
// only when the declared namespace set (or locale list) changes. Environment
// identity, display metadata, and key input do not affect it, so a namespace
// addition changes only the exports whose declared namespace set changed.
func TestNamespaceProjectStructureExportHashScope(t *testing.T) {
	t.Parallel()
	locales := syntheticLocales(t)
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	emptyKeys, err := NewEnvironmentKeyInputs(nil)
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(nil): %v", err)
	}
	dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
	prod := EnvironmentIdentity{Slug: "prod", DisplayName: "Production", Position: 1}

	hashOf := func(t *testing.T, projection StructureProjection) string {
		t.Helper()
		hash, err := canonical.ExportStructureHash(projection.Locales.Locales(), projection.Namespaces.Slugs())
		if err != nil {
			t.Fatalf("ExportStructureHash: %v", err)
		}
		return hash
	}

	before, err := NewNamespaceSlugs([]string{"app", "billing"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	devProjection, err := ProjectStructure(dev, locales, before, keys)
	if err != nil {
		t.Fatalf("ProjectStructure dev: %v", err)
	}
	prodProjection, err := ProjectStructure(prod, locales, before, emptyKeys)
	if err != nil {
		t.Fatalf("ProjectStructure prod: %v", err)
	}

	// Environment identity and key input do not affect the hash: two
	// environments with the same declared sets hash identically.
	devHash := hashOf(t, devProjection)
	if prodHash := hashOf(t, prodProjection); prodHash != devHash {
		t.Errorf("prod hash = %q, want the same declared-set hash %q", prodHash, devHash)
	}

	// Namespace addition changes the hash of every export whose declared
	// namespace set changed.
	after, err := NewNamespaceSlugs([]string{"app", "billing", "help"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	afterProjection, err := ProjectStructure(dev, locales, after, keys)
	if err != nil {
		t.Fatalf("ProjectStructure after add: %v", err)
	}
	if afterHash := hashOf(t, afterProjection); afterHash == devHash {
		t.Error("hash unchanged after namespace addition, want a changed export-structure hash")
	}

	// Namespace removal restores the original declared set and its hash.
	removedProjection, err := ProjectStructure(dev, locales, before, keys)
	if err != nil {
		t.Fatalf("ProjectStructure after remove: %v", err)
	}
	if removedHash := hashOf(t, removedProjection); removedHash != devHash {
		t.Errorf("hash after removal = %q, want the original %q", removedHash, devHash)
	}

	// The ordered locale list is the other declared input: reordering it
	// changes the hash even with an identical namespace set.
	reordered, err := NewOrderedLocales([]string{"de", "en", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales reordered: %v", err)
	}
	reorderedProjection, err := ProjectStructure(dev, reordered, before, keys)
	if err != nil {
		t.Fatalf("ProjectStructure reordered locales: %v", err)
	}
	if reorderedHash := hashOf(t, reorderedProjection); reorderedHash == devHash {
		t.Error("hash unchanged after locale reorder, want a changed export-structure hash")
	}
}

// TestNamespaceAdditionChangesSubsequentProjections proves on both backends
// that namespace addition changes subsequent projections without
// environment-shell writes: re-reading the port descriptor after Add and
// projecting again yields the new namespace set, while no
// environment_namespaces/environment_languages rows, physical missing-value
// shell rows, or key rows for empty shells are created (DOM-005, DOM-011).
func TestNamespaceAdditionChangesSubsequentProjections(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "projection-app")
		locales := syntheticLocales(t)
		dev := EnvironmentIdentity{Slug: "dev", DisplayName: "Development", Position: 0}
		keys, err := NewEnvironmentKeyInputs(nil)
		if err != nil {
			t.Fatalf("NewEnvironmentKeyInputs: %v", err)
		}

		// Initial projection: zero namespaces (DOM-003), zero keys.
		initialSlugs, err := namespaces.NamespaceSlugs(ctx, application.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs: %v", err)
		}
		initial, err := ProjectStructure(dev, locales, initialSlugs, keys)
		if err != nil {
			t.Fatalf("ProjectStructure initial: %v", err)
		}
		if initial.Namespaces.Len() != 0 || len(initial.Keys()) != 0 {
			t.Errorf("initial projection = %+v, want zero namespaces and zero keys", initial)
		}

		// Namespace addition changes the subsequent projection without any
		// environment-shell write.
		if _, err := namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add: %v", err)
		}
		updatedSlugs, err := namespaces.NamespaceSlugs(ctx, application.ID)
		if err != nil {
			t.Fatalf("NamespaceSlugs after Add: %v", err)
		}
		updated, err := ProjectStructure(dev, locales, updatedSlugs, keys)
		if err != nil {
			t.Fatalf("ProjectStructure after Add: %v", err)
		}
		if got := updated.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"app"}) {
			t.Errorf("projection namespaces after Add = %v, want [app]", got)
		}
		if got := updated.Keys(); len(got) != 0 {
			t.Errorf("projection keys after Add = %+v, want zero (no key rows for empty shells)", got)
		}

		// Only the application-owned row was persisted: exactly one
		// application_namespaces row, and the prohibited per-environment
		// shell tables do not exist at all.
		if got := countRows(t, handle, "application_namespaces"); got != 1 {
			t.Errorf("application_namespaces = %d rows, want exactly 1 application-owned row", got)
		}
		for _, table := range []string{"environment_languages", "environment_namespaces"} {
			var count int
			if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
				t.Errorf("prohibited shell table %q exists", table)
			}
		}
		// The P2-006 translation tables (production migration 0010) exist but
		// hold no rows after pure structure operations: no physical
		// missing-value shell rows or empty-shell key rows can exist, because
		// a missing value is the absence of a row (DOM-009).
		for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
			var count int
			if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
				t.Errorf("translation table %q missing after migration 0010: %v", table, err)
				continue
			}
			if count != 0 {
				t.Errorf("translation table %q holds %d rows after pure structure operations, want 0", table, count)
			}
		}
	})
}

// TestNamespaceNoEnvironmentShellRows proves the P1-008 row catalog on both
// backends: using the namespace primitives persists only application-owned
// namespace rows (plus the structure-revision increment), and the prohibited
// per-environment shell tables never exist.
func TestNamespaceNoEnvironmentShellRows(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "catalog-app")

		for _, slug := range []string{"app", "billing", "help"} {
			if _, err := namespaces.Add(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add(%q): %v", slug, err)
			}
		}
		if _, err := namespaces.NamespaceSlugs(ctx, application.ID); err != nil {
			t.Fatalf("NamespaceSlugs: %v", err)
		}
		if _, err := namespaces.ListForApplication(ctx, application.ID); err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		if err := namespaces.Remove(ctx, application.ID, "help"); err != nil {
			t.Fatalf("Remove: %v", err)
		}

		if got := countRows(t, handle, "application_namespaces"); got != 2 {
			t.Errorf("application_namespaces = %d rows, want 2 application-owned rows", got)
		}
		// Reads and projections create no rows anywhere else.
		if got := countRows(t, handle, "applications"); got != 1 {
			t.Errorf("applications = %d, want 1", got)
		}
		if got := countRows(t, handle, "application_revisions"); got != 1 {
			t.Errorf("application_revisions = %d, want 1", got)
		}
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environments = %d rows, want 0 (P1-009 scope)", got)
		}
		if got := countRows(t, handle, "application_languages"); got != 0 {
			t.Errorf("application_languages = %d rows, want 0 (P1-007 scope)", got)
		}
		for _, table := range []string{"environment_languages", "environment_namespaces"} {
			var count int
			if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
				t.Errorf("prohibited shell table %q exists", table)
			}
		}
	})
}

// TestNamespaceStoreAmbientTransaction proves the ambient-transaction pattern
// P2-013 will use for full aggregate orchestration: a namespace store
// constructed over a caller-owned *sql.Tx joins that transaction, so a
// rollback undoes the add (row and revision increment) and a commit persists
// both.
func TestNamespaceStoreAmbientTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, clock := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "ambient-app")

		rollbackTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin rollback tx: %v", err)
		}
		rollbackStore := NewNamespaceStore(rollbackTx, handle.Backend, WithClock(clock.Now))
		if _, err := rollbackStore.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add inside ambient tx: %v", err)
		}
		if err := rollbackTx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if got := countRows(t, handle, "application_namespaces"); got != 0 {
			t.Errorf("application_namespaces = %d rows after ambient rollback, want 0", got)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision)

		commitTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin commit tx: %v", err)
		}
		commitStore := NewNamespaceStore(commitTx, handle.Backend, WithClock(clock.Now))
		if _, err := commitStore.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add inside ambient tx: %v", err)
		}
		if err := commitTx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		namespaces := NewNamespaceStore(handle.DB, handle.Backend, WithClock(clock.Now))
		if _, err := namespaces.Get(ctx, application.ID, "app"); err != nil {
			t.Errorf("committed ambient add not visible: %v", err)
		}
		assertStructureRevision(t, applications, application.ID, InitialStructureRevision+1)
	})
}

// TestNamespaceRouteAbsence proves the P1-008 boundary absence in `make
// test`: namespaces.go imports no HTTP package, and neither NamespaceStore
// nor the projector exposes an HTTP handler or route-registration surface.
// Public namespace endpoints belong to P2-014 after the Phase 2
// authorization engine.
func TestNamespaceRouteAbsence(t *testing.T) {
	t.Parallel()
	content, err := os.ReadFile("namespaces.go")
	if err != nil {
		t.Fatalf("read namespaces.go: %v", err)
	}
	if strings.Contains(string(content), `"net/http"`) {
		t.Error("namespaces.go imports net/http; no public namespace endpoint may exist before P2-014")
	}

	for name, value := range map[string]any{
		"NamespaceStore": &NamespaceStore{},
	} {
		storeType := reflect.TypeOf(value)
		for index := 0; index < storeType.NumMethod(); index++ {
			method := storeType.Method(index)
			if !method.IsExported() {
				continue
			}
			switch method.Name {
			case "Routes", "Handler", "ServeHTTP", "RegisterRoutes", "Mount":
				t.Errorf("%s.%s looks like route registration; no public namespace endpoint may exist in P1-008", name, method.Name)
			}
		}
	}

	// The projector is a pure function over the shared descriptors; its
	// signature takes no HTTP or database handle.
	projectorType := reflect.TypeOf(ProjectStructure)
	for index := 0; index < projectorType.NumIn(); index++ {
		argumentType := projectorType.In(index)
		if argumentType == reflect.TypeOf((*context.Context)(nil)).Elem() {
			t.Errorf("ProjectStructure argument %d is a context.Context; the projector must stay a pure function", index)
		}
		if argumentType.Kind() == reflect.Interface && argumentType.NumMethod() > 0 {
			t.Errorf("ProjectStructure argument %d is the interface %v; the projector must consume only pure descriptors", index, argumentType)
		}
	}
}

// TestNamespaceP1007Isolation proves the P1-008 isolation constraint in
// `make test`: namespaces.go runs no SQL against the P1-007 language table,
// references no language service or port identifier, and the projector
// consumes the ordered locales as a supplied pure descriptor (synthetic
// locale input) rather than fetching them from a P1-007 service.
func TestNamespaceP1007Isolation(t *testing.T) {
	t.Parallel()
	content, err := os.ReadFile("namespaces.go")
	if err != nil {
		t.Fatalf("read namespaces.go: %v", err)
	}
	lower := strings.ToLower(string(content))
	for _, pattern := range []string{
		"from application_languages", "into application_languages",
		"update application_languages", "join application_languages",
		"table application_languages", `"application_languages"`, "`application_languages`",
	} {
		if strings.Contains(lower, pattern) {
			t.Errorf("namespaces.go references the P1-007 language table (%q); P1-008 consumes only P1-006 descriptors plus synthetic locale input", pattern)
		}
	}
	for _, identifier := range []string{"LanguagePort", "LanguageStore", "OrderedLocales(ctx"} {
		if strings.Contains(string(content), identifier) {
			t.Errorf("namespaces.go references %q; P1-008 must not depend on P1-007 service/files", identifier)
		}
	}

	// The projector receives the ordered locales as a supplied OrderedLocales
	// descriptor value — the synthetic-locale-input contract — not through a
	// port call.
	projectorType := reflect.TypeOf(ProjectStructure)
	wantInputs := []reflect.Type{
		reflect.TypeOf(EnvironmentIdentity{}),
		reflect.TypeOf(OrderedLocales{}),
		reflect.TypeOf(NamespaceSlugs{}),
		reflect.TypeOf(EnvironmentKeyInputs{}),
	}
	if projectorType.NumIn() != len(wantInputs) {
		t.Fatalf("ProjectStructure takes %d inputs, want %d pure descriptors", projectorType.NumIn(), len(wantInputs))
	}
	for index, want := range wantInputs {
		if got := projectorType.In(index); got != want {
			t.Errorf("ProjectStructure input %d = %v, want %v", index, got, want)
		}
	}
}
