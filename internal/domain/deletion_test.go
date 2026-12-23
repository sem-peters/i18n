package domain

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file covers the P1-010 deletion primitives (DOM-010, OPS-004):
// structure-only / virtual-empty projection impact counting for each deletion
// type, the reusable environment re-linking and source-language protection
// primitives, the internal confirmation hook contract, the audit-hook
// contract, the confirmation-hold fixture contract, and the boundary absences
// (no public DELETE route, no held confirmation token format, no incarnation
// binding, no ABA prevention, no durable audit append, no translation-aware
// cascade).
//
// The impact-count and hook goldens run as pure unit tests over fake ports
// and as real dual-backend tests over the real P1-007/P1-008/P1-009 stores.
// The absence checks are structural: they scan the package's production
// sources (string literals and identifiers, never comments) so the HELD
// concepts may be named in documentation without tripping the checks.

// deletionFixture bundles the domain stores and the impact projector for the
// P1-010 tests over one handle with a shared manual clock and deterministic
// ID generator. The impact projector wires the REAL P1-007/P1-008/P1-009
// stores into the consumer ports, exactly as a later client would.
type deletionFixture struct {
	applications *ApplicationStore
	environments *EnvironmentStore
	languages    *LanguageStore
	namespaces   *NamespaceStore
	impact       *DeletionImpactProjector
	clock        *testutil.ManualClock
}

// newDeletionFixture builds every store over the handle with the shared
// manual clock, the normative catalog, and the deterministic ID generator,
// and wires the impact projector over the real ports with the structure
// revision source adapted from the real application store.
func newDeletionFixture(t *testing.T, handle *contract.Handle) *deletionFixture {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	environments := NewEnvironmentStore(handle.DB, handle.Backend, options...)
	languages := NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	revisionSource := func(ctx context.Context, applicationID string) (int64, error) {
		revisions, err := applications.Revisions(ctx, applicationID)
		if err != nil {
			return 0, err
		}
		return revisions.StructureRevision, nil
	}
	return &deletionFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		impact:       NewDeletionImpactProjector(environments, languages, namespaces, revisionSource),
		clock:        clock,
	}
}

// createApplication creates an application through the domain store.
func (f *deletionFixture) createApplication(t *testing.T, slug string) Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// structureRevision reads the application's current structure revision.
func (f *deletionFixture) structureRevision(t *testing.T, applicationID string) int64 {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	return revisions.StructureRevision
}

// orderSlugs returns the application's environment slugs in ascending linear
// order through the EnvironmentPort descriptor.
func (f *deletionFixture) orderSlugs(t *testing.T, applicationID string) []string {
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

// --- Pure fake ports for the impact-projector unit tests ---

// fakeEnvironmentPort is a pure EnvironmentPort over a fixed order.
type fakeEnvironmentPort struct {
	order EnvironmentLinearOrder
	err   error
}

func (f fakeEnvironmentPort) EnvironmentOrder(_ context.Context, _ string) (EnvironmentLinearOrder, error) {
	return f.order, f.err
}

// fakeLanguagePort is a pure LanguagePort over a fixed descriptor.
type fakeLanguagePort struct {
	locales OrderedLocales
	err     error
}

func (f fakeLanguagePort) OrderedLocales(_ context.Context, _ string) (OrderedLocales, error) {
	return f.locales, f.err
}

// fakeNamespacePort is a pure NamespacePort over a fixed descriptor.
type fakeNamespacePort struct {
	slugs NamespaceSlugs
	err   error
}

func (f fakeNamespacePort) NamespaceSlugs(_ context.Context, _ string) (NamespaceSlugs, error) {
	return f.slugs, f.err
}

// fakeRevisionSource is a pure StructureRevisionSource.
func fakeRevisionSource(revision int64, err error) StructureRevisionSource {
	return func(_ context.Context, _ string) (int64, error) { return revision, err }
}

// mustEnvironmentOrder builds an EnvironmentLinearOrder descriptor or fails
// the test. (mustOrderedLocales and mustNamespaceSlugs are shared helpers
// declared in environments_cache_test.go.)
func mustEnvironmentOrder(t *testing.T, slugs ...string) EnvironmentLinearOrder {
	t.Helper()
	identities := make([]EnvironmentIdentity, 0, len(slugs))
	for index, slug := range slugs {
		identities = append(identities, EnvironmentIdentity{Slug: slug, DisplayName: "Name " + slug, Position: index})
	}
	order, err := NewEnvironmentLinearOrder(identities)
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	return order
}

// --- Deletion target construction and validation ---

func TestDeletionTargetConstructors(t *testing.T) {
	t.Parallel()

	applicationTarget, err := NewApplicationDeletionTarget("01APP")
	if err != nil {
		t.Fatalf("NewApplicationDeletionTarget: %v", err)
	}
	if applicationTarget.Kind != DeletionTargetApplication || applicationTarget.ApplicationID != "01APP" {
		t.Errorf("application target = %+v", applicationTarget)
	}

	environmentTarget, err := NewEnvironmentDeletionTarget("01APP", "dev")
	if err != nil {
		t.Fatalf("NewEnvironmentDeletionTarget: %v", err)
	}
	if environmentTarget.Kind != DeletionTargetEnvironment || environmentTarget.EnvironmentSlug != "dev" {
		t.Errorf("environment target = %+v", environmentTarget)
	}

	namespaceTarget, err := NewNamespaceDeletionTarget("01APP", "app")
	if err != nil {
		t.Fatalf("NewNamespaceDeletionTarget: %v", err)
	}
	if namespaceTarget.Kind != DeletionTargetNamespace || namespaceTarget.NamespaceSlug != "app" {
		t.Errorf("namespace target = %+v", namespaceTarget)
	}

	languageTarget, err := NewLanguageDeletionTarget("01APP", "en")
	if err != nil {
		t.Fatalf("NewLanguageDeletionTarget: %v", err)
	}
	if languageTarget.Kind != DeletionTargetLanguage || languageTarget.Locale != "en" {
		t.Errorf("language target = %+v", languageTarget)
	}

	// Grammar violations are rejected at construction.
	if _, err := NewApplicationDeletionTarget(""); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("empty application ID error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewEnvironmentDeletionTarget("01APP", "Bad Slug"); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid environment slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := NewNamespaceDeletionTarget("01APP", "bad_slug"); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid namespace slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := NewLanguageDeletionTarget("01APP", "not a locale"); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("invalid locale error = %v, want ErrInvalidLocale", err)
	}
}

func TestDeletionTargetValidateShape(t *testing.T) {
	t.Parallel()

	// An unknown kind is rejected.
	if err := (DeletionTarget{Kind: "translation-key", ApplicationID: "01APP"}).Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("unknown kind error = %v, want ErrInvalidDescriptor", err)
	}
	// A translation-key target is deliberately not a supported kind: the
	// kind constant does not exist and the string is rejected.
	for _, kind := range []DeletionTargetKind{DeletionTargetApplication, DeletionTargetEnvironment, DeletionTargetNamespace, DeletionTargetLanguage} {
		if kind == "translation-key" || kind == "translationKey" || kind == "key" {
			t.Errorf("kind %q must not be a supported deletion target kind (P2-006/P2-007 scope)", kind)
		}
	}

	// Selector fields must match the kind exactly: cross-field contamination
	// is rejected so a target can never be ambiguous.
	contaminated := []DeletionTarget{
		{Kind: DeletionTargetApplication, ApplicationID: "01APP", EnvironmentSlug: "dev"},
		{Kind: DeletionTargetApplication, ApplicationID: "01APP", Locale: "en"},
		{Kind: DeletionTargetEnvironment, ApplicationID: "01APP", EnvironmentSlug: "dev", NamespaceSlug: "app"},
		{Kind: DeletionTargetEnvironment, ApplicationID: "01APP"}, // missing its own selector
		{Kind: DeletionTargetNamespace, ApplicationID: "01APP", NamespaceSlug: "app", Locale: "en"},
		{Kind: DeletionTargetLanguage, ApplicationID: "01APP", Locale: "en", EnvironmentSlug: "dev"},
		{Kind: DeletionTargetLanguage, ApplicationID: "01APP"}, // missing its own selector
	}
	for _, target := range contaminated {
		if err := target.Validate(); err == nil {
			t.Errorf("contaminated target %+v validated, want an error", target)
		}
	}
}

// --- Source-language protection (pure) ---

func TestCheckSourceLanguageProtection(t *testing.T) {
	t.Parallel()
	locales := mustOrderedLocales(t, []string{"en", "de", "fr"}, "en")

	if err := CheckSourceLanguageProtection(locales, "en"); !errors.Is(err, ErrSourceLanguageProtected) {
		t.Errorf("default source error = %v, want ErrSourceLanguageProtected", err)
	}
	if err := CheckSourceLanguageProtection(locales, "de"); err != nil {
		t.Errorf("non-default locale error = %v, want nil", err)
	}
	if err := CheckSourceLanguageProtection(locales, "fr"); err != nil {
		t.Errorf("non-default locale error = %v, want nil", err)
	}

	// After reassignment the previously protected locale is removable and the
	// new default source is protected instead.
	reassigned := mustOrderedLocales(t, []string{"en", "de", "fr"}, "de")
	if err := CheckSourceLanguageProtection(reassigned, "en"); err != nil {
		t.Errorf("previous default source error = %v, want nil after reassignment", err)
	}
	if err := CheckSourceLanguageProtection(reassigned, "de"); !errors.Is(err, ErrSourceLanguageProtected) {
		t.Errorf("new default source error = %v, want ErrSourceLanguageProtected", err)
	}

	// The last remaining language is necessarily the default source and is
	// protected by the same rule.
	last := mustOrderedLocales(t, []string{"en"}, "en")
	if err := CheckSourceLanguageProtection(last, "en"); !errors.Is(err, ErrSourceLanguageProtected) {
		t.Errorf("last language error = %v, want ErrSourceLanguageProtected", err)
	}
}

// --- Impact projector: pure unit tests over fake ports ---

func TestDeletionImpactProjectorPure(t *testing.T) {
	t.Parallel()
	background := context.Background()

	newProjector := func() *DeletionImpactProjector {
		return NewDeletionImpactProjector(
			fakeEnvironmentPort{order: mustEnvironmentOrder(t, "dev", "staging", "prod")},
			fakeLanguagePort{locales: mustOrderedLocales(t, []string{"en", "de", "fr"}, "en")},
			fakeNamespacePort{slugs: mustNamespaceSlugs(t, []string{"app", "admin", "billing"})},
			fakeRevisionSource(7, nil),
		)
	}

	// Application target counts the application plus its full current
	// structure; the translation counts are virtual-empty zero.
	applicationTarget, err := NewApplicationDeletionTarget("01APP")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	impact, err := newProjector().Impact(background, applicationTarget)
	if err != nil {
		t.Fatalf("Impact(application): %v", err)
	}
	wantCounts := DeletionImpactCounts{Applications: 1, Environments: 3, Namespaces: 3, Languages: 3}
	if impact.Counts != wantCounts {
		t.Errorf("application impact counts = %+v, want %+v", impact.Counts, wantCounts)
	}
	if impact.StructureRevision != 7 {
		t.Errorf("application impact structure revision = %d, want 7", impact.StructureRevision)
	}
	if impact.Counts.Keys != 0 || impact.Counts.PresentValues != 0 || impact.Counts.MissingValues != 0 {
		t.Errorf("application impact translation counts = %+v, want virtual-empty zeros", impact.Counts)
	}

	// Environment target counts exactly one environment row.
	environmentTarget, _ := NewEnvironmentDeletionTarget("01APP", "staging")
	impact, err = newProjector().Impact(background, environmentTarget)
	if err != nil {
		t.Fatalf("Impact(environment): %v", err)
	}
	if impact.Counts != (DeletionImpactCounts{Environments: 1}) {
		t.Errorf("environment impact counts = %+v, want one environment row", impact.Counts)
	}

	// Namespace target counts exactly one namespace row.
	namespaceTarget, _ := NewNamespaceDeletionTarget("01APP", "admin")
	impact, err = newProjector().Impact(background, namespaceTarget)
	if err != nil {
		t.Fatalf("Impact(namespace): %v", err)
	}
	if impact.Counts != (DeletionImpactCounts{Namespaces: 1}) {
		t.Errorf("namespace impact counts = %+v, want one namespace row", impact.Counts)
	}

	// Language target counts exactly one language row for a non-default
	// locale.
	languageTarget, _ := NewLanguageDeletionTarget("01APP", "de")
	impact, err = newProjector().Impact(background, languageTarget)
	if err != nil {
		t.Fatalf("Impact(language): %v", err)
	}
	if impact.Counts != (DeletionImpactCounts{Languages: 1}) {
		t.Errorf("language impact counts = %+v, want one language row", impact.Counts)
	}
}

func TestDeletionImpactProjectorTargetResolution(t *testing.T) {
	t.Parallel()
	background := context.Background()

	newProjector := func() *DeletionImpactProjector {
		return NewDeletionImpactProjector(
			fakeEnvironmentPort{order: mustEnvironmentOrder(t, "dev", "prod")},
			fakeLanguagePort{locales: mustOrderedLocales(t, []string{"en", "de"}, "en")},
			fakeNamespacePort{slugs: mustNamespaceSlugs(t, []string{"app"})},
			fakeRevisionSource(3, nil),
		)
	}

	// Missing targets are honest sentinels.
	environmentTarget, _ := NewEnvironmentDeletionTarget("01APP", "missing")
	if _, err := newProjector().Impact(background, environmentTarget); !errors.Is(err, ErrEnvironmentNotFound) {
		t.Errorf("missing environment error = %v, want ErrEnvironmentNotFound", err)
	}
	namespaceTarget, _ := NewNamespaceDeletionTarget("01APP", "missing")
	if _, err := newProjector().Impact(background, namespaceTarget); !errors.Is(err, ErrNamespaceNotFound) {
		t.Errorf("missing namespace error = %v, want ErrNamespaceNotFound", err)
	}
	languageTarget, _ := NewLanguageDeletionTarget("01APP", "fr")
	if _, err := newProjector().Impact(background, languageTarget); !errors.Is(err, ErrLanguageNotFound) {
		t.Errorf("missing language error = %v, want ErrLanguageNotFound", err)
	}

	// The default source locale is protected at impact-computation time.
	defaultTarget, _ := NewLanguageDeletionTarget("01APP", "en")
	if _, err := newProjector().Impact(background, defaultTarget); !errors.Is(err, ErrSourceLanguageProtected) {
		t.Errorf("default source impact error = %v, want ErrSourceLanguageProtected", err)
	}

	// An unknown application surfaces ErrApplicationNotFound from the
	// revision source.
	unknownProjector := NewDeletionImpactProjector(
		fakeEnvironmentPort{err: ErrApplicationNotFound},
		fakeLanguagePort{err: ErrApplicationNotFound},
		fakeNamespacePort{err: ErrApplicationNotFound},
		fakeRevisionSource(0, ErrApplicationNotFound),
	)
	applicationTarget, _ := NewApplicationDeletionTarget("01MISSING")
	if _, err := unknownProjector.Impact(background, applicationTarget); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("unknown application error = %v, want ErrApplicationNotFound", err)
	}

	// An invalid target is rejected before any port read.
	if _, err := newProjector().Impact(background, DeletionTarget{Kind: "bogus", ApplicationID: "01APP"}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("invalid target error = %v, want ErrInvalidDescriptor", err)
	}
}

func TestDeletionImpactProjectorNoLanguages(t *testing.T) {
	t.Parallel()
	background := context.Background()

	// An application that owns zero language rows reports a language count of
	// 0 for the application target (the impact count is honest about empty
	// structure), and a language target resolves to ErrLanguageNotFound.
	projector := NewDeletionImpactProjector(
		fakeEnvironmentPort{order: mustEnvironmentOrder(t, "dev")},
		fakeLanguagePort{err: ErrNoLanguages},
		fakeNamespacePort{slugs: mustNamespaceSlugs(t, nil)},
		fakeRevisionSource(2, nil),
	)
	applicationTarget, _ := NewApplicationDeletionTarget("01APP")
	impact, err := projector.Impact(background, applicationTarget)
	if err != nil {
		t.Fatalf("Impact(application, no languages): %v", err)
	}
	if impact.Counts.Languages != 0 || impact.Counts.Applications != 1 || impact.Counts.Environments != 1 {
		t.Errorf("no-language application impact = %+v, want languages 0", impact.Counts)
	}
	languageTarget, _ := NewLanguageDeletionTarget("01APP", "en")
	if _, err := projector.Impact(background, languageTarget); !errors.Is(err, ErrLanguageNotFound) {
		t.Errorf("language target with no languages error = %v, want ErrLanguageNotFound", err)
	}
}

func TestDeletionImpactProjectorConstructorPanics(t *testing.T) {
	t.Parallel()
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic on nil dependency", name)
			}
		}()
		fn()
	}
	environments := fakeEnvironmentPort{order: mustEnvironmentOrder(t, "dev")}
	languages := fakeLanguagePort{locales: mustOrderedLocales(t, []string{"en"}, "en")}
	namespaces := fakeNamespacePort{slugs: mustNamespaceSlugs(t, nil)}
	revisions := fakeRevisionSource(1, nil)
	assertPanics("nil environments", func() { NewDeletionImpactProjector(nil, languages, namespaces, revisions) })
	assertPanics("nil languages", func() { NewDeletionImpactProjector(environments, nil, namespaces, revisions) })
	assertPanics("nil namespaces", func() { NewDeletionImpactProjector(environments, languages, nil, revisions) })
	assertPanics("nil revisions", func() { NewDeletionImpactProjector(environments, languages, namespaces, nil) })
}

// TestDeletionImpactProjectorSkipCheckReadPaths proves on both backends that
// the impact projector uses the stores' internal skip-check read paths for
// the locale and namespace descriptors (P1-010 review round 1, M1): the
// structure-revision read performs the single load-bearing existence check,
// and the locale/namespace reads skip their redundant requireApplication
// round-trips. Foreign port implementations without the internal paths fall
// back to the public methods (covered by the pure fake-port tests).
func TestDeletionImpactProjectorSkipCheckReadPaths(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newDeletionFixture(t, handle)
		application := fixture.createApplication(t, "deletion-skip-check-app")
		if _, err := fixture.languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add en: %v", err)
		}
		if _, err := fixture.languages.Add(ctx, application.ID, "de", false); err != nil {
			t.Fatalf("Add de: %v", err)
		}
		if _, err := fixture.namespaces.Add(ctx, application.ID, "app", "App"); err != nil {
			t.Fatalf("Add app: %v", err)
		}
		if _, err := fixture.environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create dev: %v", err)
		}

		languages := &skipCheckCountingLanguages{inner: fixture.languages}
		namespaces := &skipCheckCountingNamespaces{inner: fixture.namespaces}
		projector := NewDeletionImpactProjector(fixture.environments, languages, namespaces, revisionSourceAdapter(fixture.applications))

		// Application target reads both descriptors through the skip-check
		// paths: zero public (existence-checking) calls.
		applicationTarget, _ := NewApplicationDeletionTarget(application.ID)
		if _, err := projector.Impact(ctx, applicationTarget); err != nil {
			t.Fatalf("Impact(application): %v", err)
		}
		if languages.publicCalls != 0 || languages.skipCalls != 1 {
			t.Errorf("application target language reads: public=%d skip=%d, want public=0 skip=1", languages.publicCalls, languages.skipCalls)
		}
		if namespaces.publicCalls != 0 || namespaces.skipCalls != 1 {
			t.Errorf("application target namespace reads: public=%d skip=%d, want public=0 skip=1", namespaces.publicCalls, namespaces.skipCalls)
		}

		// Namespace target reads only the namespace descriptor, via the
		// skip-check path.
		languages.publicCalls, languages.skipCalls = 0, 0
		namespaces.publicCalls, namespaces.skipCalls = 0, 0
		namespaceTarget, _ := NewNamespaceDeletionTarget(application.ID, "app")
		if _, err := projector.Impact(ctx, namespaceTarget); err != nil {
			t.Fatalf("Impact(namespace): %v", err)
		}
		if namespaces.publicCalls != 0 || namespaces.skipCalls != 1 {
			t.Errorf("namespace target namespace reads: public=%d skip=%d, want public=0 skip=1", namespaces.publicCalls, namespaces.skipCalls)
		}
		if languages.publicCalls != 0 || languages.skipCalls != 0 {
			t.Errorf("namespace target language reads: public=%d skip=%d, want no language read", languages.publicCalls, languages.skipCalls)
		}

		// Language target reads only the locale descriptor, via the
		// skip-check path.
		languages.publicCalls, languages.skipCalls = 0, 0
		namespaces.publicCalls, namespaces.skipCalls = 0, 0
		languageTarget, _ := NewLanguageDeletionTarget(application.ID, "de")
		if _, err := projector.Impact(ctx, languageTarget); err != nil {
			t.Fatalf("Impact(language): %v", err)
		}
		if languages.publicCalls != 0 || languages.skipCalls != 1 {
			t.Errorf("language target language reads: public=%d skip=%d, want public=0 skip=1", languages.publicCalls, languages.skipCalls)
		}
		if namespaces.publicCalls != 0 || namespaces.skipCalls != 0 {
			t.Errorf("language target namespace reads: public=%d skip=%d, want no namespace read", namespaces.publicCalls, namespaces.skipCalls)
		}
	})
}

// --- Impact counting over the real stores on both backends ---

func TestDeletionImpactCountingStore(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDeletionFixture(t, handle)
		background := context.Background()
		application := fixture.createApplication(t, "impact-app")

		// Build a known structure: three languages (en default), two
		// namespaces, three environments.
		for _, locale := range []string{"en", "de", "fr"} {
			if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%q): %v", locale, err)
			}
		}
		for _, slug := range []string{"app", "admin"} {
			if _, err := fixture.namespaces.Add(background, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Add namespace %q: %v", slug, err)
			}
		}
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}
		// 1 (initial) + 3 languages + 2 namespaces + 3 environments.
		wantRevision := InitialStructureRevision + 8
		if got := fixture.structureRevision(t, application.ID); got != wantRevision {
			t.Fatalf("structure revision = %d, want %d", got, wantRevision)
		}

		// Application target counts the whole current structure.
		applicationTarget, _ := NewApplicationDeletionTarget(application.ID)
		impact, err := fixture.impact.Impact(background, applicationTarget)
		if err != nil {
			t.Fatalf("Impact(application): %v", err)
		}
		wantCounts := DeletionImpactCounts{Applications: 1, Environments: 3, Namespaces: 2, Languages: 3}
		if impact.Counts != wantCounts {
			t.Errorf("application impact = %+v, want %+v", impact.Counts, wantCounts)
		}
		if impact.StructureRevision != wantRevision {
			t.Errorf("impact structure revision = %d, want %d", impact.StructureRevision, wantRevision)
		}

		// Environment target counts one row; a middle environment resolves.
		environmentTarget, _ := NewEnvironmentDeletionTarget(application.ID, "staging")
		impact, err = fixture.impact.Impact(background, environmentTarget)
		if err != nil {
			t.Fatalf("Impact(environment): %v", err)
		}
		if impact.Counts != (DeletionImpactCounts{Environments: 1}) {
			t.Errorf("environment impact = %+v, want one environment", impact.Counts)
		}

		// Namespace target counts one row.
		namespaceTarget, _ := NewNamespaceDeletionTarget(application.ID, "admin")
		impact, err = fixture.impact.Impact(background, namespaceTarget)
		if err != nil {
			t.Fatalf("Impact(namespace): %v", err)
		}
		if impact.Counts != (DeletionImpactCounts{Namespaces: 1}) {
			t.Errorf("namespace impact = %+v, want one namespace", impact.Counts)
		}

		// Language target counts one row for a non-default locale and is
		// protected for the default source.
		languageTarget, _ := NewLanguageDeletionTarget(application.ID, "de")
		impact, err = fixture.impact.Impact(background, languageTarget)
		if err != nil {
			t.Fatalf("Impact(language de): %v", err)
		}
		if impact.Counts != (DeletionImpactCounts{Languages: 1}) {
			t.Errorf("language impact = %+v, want one language", impact.Counts)
		}
		defaultTarget, _ := NewLanguageDeletionTarget(application.ID, "en")
		if _, err := fixture.impact.Impact(background, defaultTarget); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("default source impact error = %v, want ErrSourceLanguageProtected", err)
		}

		// Missing targets are honest sentinels on the real stores.
		missingEnvironment, _ := NewEnvironmentDeletionTarget(application.ID, "missing")
		if _, err := fixture.impact.Impact(background, missingEnvironment); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("missing environment error = %v, want ErrEnvironmentNotFound", err)
		}
		missingNamespace, _ := NewNamespaceDeletionTarget(application.ID, "missing")
		if _, err := fixture.impact.Impact(background, missingNamespace); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("missing namespace error = %v, want ErrNamespaceNotFound", err)
		}
		missingLanguage, _ := NewLanguageDeletionTarget(application.ID, "es")
		if _, err := fixture.impact.Impact(background, missingLanguage); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("missing language error = %v, want ErrLanguageNotFound", err)
		}

		// Impact computation is read-only: it changes no row count and no
		// revision.
		if got := fixture.structureRevision(t, application.ID); got != wantRevision {
			t.Errorf("structure revision after impact reads = %d, want unchanged %d", got, wantRevision)
		}
		if got := countRows(t, handle, "environments"); got != 3 {
			t.Errorf("environments rows after impact reads = %d, want 3", got)
		}
	})
}

// --- Environment re-linking primitive over the real store ---

func TestEnvironmentRemoverPrimitive(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDeletionFixture(t, handle)
		background := context.Background()
		application := fixture.createApplication(t, "relink-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := fixture.environments.Create(background, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}

		// The reusable port is satisfied by the real P1-009 store and
		// re-links the linear order by closing the position gap.
		var remover EnvironmentRemover = fixture.environments
		if err := remover.Remove(background, application.ID, "staging"); err != nil {
			t.Fatalf("EnvironmentRemover.Remove: %v", err)
		}
		got := fixture.orderSlugs(t, application.ID)
		if !reflect.DeepEqual(got, []string{"dev", "prod"}) {
			t.Errorf("order after re-link = %v, want [dev prod]", got)
		}
		// The removal increments the structure revision exactly once.
		if got := fixture.structureRevision(t, application.ID); got != InitialStructureRevision+4 {
			t.Errorf("structure revision after re-link = %d, want %d", got, InitialStructureRevision+4)
		}
		// A missing environment writes nothing.
		if err := remover.Remove(background, application.ID, "staging"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("second Remove error = %v, want ErrEnvironmentNotFound", err)
		}
		if got := fixture.structureRevision(t, application.ID); got != InitialStructureRevision+4 {
			t.Errorf("structure revision after failed Remove = %d, want unchanged", got)
		}
	})
}

// --- Source-language protection / language removal over the real store ---

func TestLanguageRemoverPrimitive(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDeletionFixture(t, handle)
		background := context.Background()
		application := fixture.createApplication(t, "langremove-app")
		for _, locale := range []string{"en", "de", "fr"} {
			if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%q): %v", locale, err)
			}
		}

		var remover LanguageRemover = fixture.languages

		// The default source is protected until reassigned.
		if err := remover.Remove(background, application.ID, "en"); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("Remove(default source) error = %v, want ErrSourceLanguageProtected", err)
		}
		// A non-default locale removes cleanly and renumbers positions.
		if err := remover.Remove(background, application.ID, "de"); err != nil {
			t.Fatalf("Remove(de): %v", err)
		}
		locales, err := fixture.languages.OrderedLocales(background, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if !reflect.DeepEqual(locales.Locales(), []string{"en", "fr"}) {
			t.Errorf("locales after removal = %v, want [en fr]", locales.Locales())
		}

		// After reassigning the default source, the previously protected
		// locale becomes removable and the new default is protected.
		if err := fixture.languages.SetDefaultSource(background, application.ID, "fr"); err != nil {
			t.Fatalf("SetDefaultSource(fr): %v", err)
		}
		if err := remover.Remove(background, application.ID, "fr"); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("Remove(new default) error = %v, want ErrSourceLanguageProtected", err)
		}
		if err := remover.Remove(background, application.ID, "en"); err != nil {
			t.Fatalf("Remove(en) after reassignment: %v", err)
		}

		// The impact projector agrees with the store about the protection.
		remainingTarget, _ := NewLanguageDeletionTarget(application.ID, "fr")
		if _, err := fixture.impact.Impact(background, remainingTarget); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("impact for remaining default source error = %v, want ErrSourceLanguageProtected", err)
		}
	})
}

// --- Internal confirmation hook contract ---

func TestDeletionConfirmationHookContract(t *testing.T) {
	t.Parallel()
	background := context.Background()
	target, err := NewEnvironmentDeletionTarget("01APP", "dev")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	impact := DeletionImpact{
		Target:            target,
		Counts:            DeletionImpactCounts{Environments: 1},
		StructureRevision: 4,
	}
	hook := RequireExplicitDeletionConfirmation()

	// An unconfirmed request is rejected with ErrDeletionNotConfirmed.
	if err := hook.Confirm(background, DeletionConfirmationRequest{Target: target, Impact: impact, Confirmed: false}); !errors.Is(err, ErrDeletionNotConfirmed) {
		t.Errorf("unconfirmed error = %v, want ErrDeletionNotConfirmed", err)
	}
	// A confirmed request for the reviewed impact is accepted.
	if err := hook.Confirm(background, DeletionConfirmationRequest{Target: target, Impact: impact, Confirmed: true}); err != nil {
		t.Errorf("confirmed error = %v, want nil", err)
	}
	// A request whose reviewed impact is for a different target is malformed
	// and rejected, so a confirmation always binds to the reviewed impact.
	otherTarget, _ := NewEnvironmentDeletionTarget("01APP", "prod")
	mismatched := DeletionConfirmationRequest{
		Target:    target,
		Impact:    DeletionImpact{Target: otherTarget, Counts: DeletionImpactCounts{Environments: 1}},
		Confirmed: true,
	}
	if err := hook.Confirm(background, mismatched); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("mismatched impact target error = %v, want ErrInvalidDescriptor", err)
	}

	// The Func adapter satisfies the contract for custom hooks.
	called := false
	custom := DeletionConfirmationHookFunc(func(_ context.Context, request DeletionConfirmationRequest) error {
		called = true
		return nil
	})
	if err := custom.Confirm(background, DeletionConfirmationRequest{Target: target, Impact: impact, Confirmed: true}); err != nil || !called {
		t.Errorf("custom hook called = %t, error = %v", called, err)
	}
}

// --- Audit-hook contract ---

func TestDeletionAuditEventValidation(t *testing.T) {
	t.Parallel()
	target, err := NewNamespaceDeletionTarget("01APP", "app")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	valid := DeletionAuditEvent{
		Action:            DeletionAuditActionPrepared,
		Target:            target,
		Counts:            DeletionImpactCounts{Namespaces: 1},
		StructureRevision: 5,
		ActorID:           "01USER",
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("valid prepared event: %v", err)
	}
	valid.Action = DeletionAuditActionApplied
	if err := valid.Validate(); err != nil {
		t.Errorf("valid applied event: %v", err)
	}
	valid.Action = DeletionAuditActionRejected
	valid.ReasonCode = DeletionRejectReasonSourceLanguageProtected
	if err := valid.Validate(); err != nil {
		t.Errorf("valid rejected event: %v", err)
	}

	// Unknown action.
	bad := valid
	bad.Action = "deletion.unknown"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("unknown action error = %v, want ErrInvalidDescriptor", err)
	}
	// Rejection with a reason code outside the enumerated v1 set.
	bad = valid
	bad.ReasonCode = "confirmation_rejected"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("unknown reason code error = %v, want ErrInvalidDescriptor", err)
	}
	// Negative structure revision.
	bad = valid
	bad.StructureRevision = -1
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("negative structure revision error = %v, want ErrInvalidDescriptor", err)
	}
	// Missing actor.
	bad = valid
	bad.Action = DeletionAuditActionPrepared
	bad.ReasonCode = ""
	bad.ActorID = ""
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("missing actor error = %v, want ErrInvalidDescriptor", err)
	}
	// Rejection without a reason code.
	bad = valid
	bad.ReasonCode = ""
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("rejection without reason error = %v, want ErrInvalidDescriptor", err)
	}
	// Non-rejection carrying a reason code.
	bad = valid
	bad.Action = DeletionAuditActionApplied
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("applied with reason code error = %v, want ErrInvalidDescriptor", err)
	}
	// Negative count.
	bad = valid
	bad.Action = DeletionAuditActionPrepared
	bad.ReasonCode = ""
	bad.Counts = DeletionImpactCounts{Namespaces: -1}
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("negative count error = %v, want ErrInvalidDescriptor", err)
	}
	// Invalid target.
	bad = valid
	bad.Action = DeletionAuditActionPrepared
	bad.ReasonCode = ""
	bad.Target = DeletionTarget{Kind: "bogus", ApplicationID: "01APP"}
	if err := bad.Validate(); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("invalid target error = %v, want ErrInvalidDescriptor", err)
	}
}

func TestDeletionAuditHookContract(t *testing.T) {
	t.Parallel()
	background := context.Background()
	target, err := NewApplicationDeletionTarget("01APP")
	if err != nil {
		t.Fatalf("target: %v", err)
	}

	// A recording hook implemented through the Func adapter receives
	// well-formed events for each action; the contract performs no durable
	// append of its own.
	var recorded []DeletionAuditEvent
	hook := DeletionAuditHookFunc(func(_ context.Context, event DeletionAuditEvent) error {
		if err := event.Validate(); err != nil {
			return err
		}
		recorded = append(recorded, event)
		return nil
	})
	for _, action := range []string{DeletionAuditActionPrepared, DeletionAuditActionApplied, DeletionAuditActionRejected} {
		event := DeletionAuditEvent{
			Action:            action,
			Target:            target,
			Counts:            DeletionImpactCounts{Applications: 1, Environments: 2, Namespaces: 1, Languages: 3},
			StructureRevision: 9,
			ActorID:           "01USER",
			RequestID:         "01REQUEST",
		}
		if action == DeletionAuditActionRejected {
			event.ReasonCode = DeletionRejectReasonNotConfirmed
		}
		if err := hook.RecordDeletionEvent(background, event); err != nil {
			t.Errorf("RecordDeletionEvent(%q): %v", action, err)
		}
	}
	if len(recorded) != 3 {
		t.Fatalf("recorded %d events, want 3", len(recorded))
	}
	for index, action := range []string{DeletionAuditActionPrepared, DeletionAuditActionApplied, DeletionAuditActionRejected} {
		if recorded[index].Action != action {
			t.Errorf("recorded[%d].Action = %q, want %q", index, recorded[index].Action, action)
		}
	}
}

// --- Confirmation-hold fixture contract ---

// confirmationHoldFixturePath is the deletion confirmation hold fixture,
// read relative to the package directory like the other contract pinning
// tests in this package.
const confirmationHoldFixturePath = "../../docs/contract/fixtures/deletion/confirmation-hold-v1.json"

// TestDeletionConfirmationHoldFixture pins the P1-010 internal confirmation
// contract to the published hold fixture: the primitive is internal-only with
// no public activation, the boolean confirm algorithm is not approved, and
// the future public confirmation is HELD for P7-006.
func TestDeletionConfirmationHoldFixture(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(confirmationHoldFixturePath)
	if err != nil {
		t.Fatalf("read confirmation hold fixture: %v", err)
	}
	var fixture struct {
		SchemaVersion            int    `json:"schemaVersion"`
		Kind                     string `json:"kind"`
		BooleanConfirmApproved   bool   `json:"booleanConfirmApproved"`
		FuturePublicConfirmation struct {
			Status        string `json:"status"`
			Owner         string `json:"owner"`
			DeferredUntil string `json:"deferredUntil"`
		} `json:"futurePublicConfirmation"`
		InternalPrimitiveOwner struct {
			Task             string `json:"task"`
			InternalOnly     bool   `json:"internalOnly"`
			PublicActivation bool   `json:"publicActivation"`
		} `json:"internalPrimitiveOwner"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode confirmation hold fixture: %v", err)
	}
	if fixture.SchemaVersion != 1 || fixture.Kind != "deletion-confirmation-hold-v1" {
		t.Errorf("fixture identity = %d/%q, want 1/deletion-confirmation-hold-v1", fixture.SchemaVersion, fixture.Kind)
	}
	if fixture.BooleanConfirmApproved {
		t.Error("fixture presents the boolean confirm algorithm as approved; it must not")
	}
	if fixture.FuturePublicConfirmation.Status != "held" || fixture.FuturePublicConfirmation.Owner != "P7-006" || fixture.FuturePublicConfirmation.DeferredUntil != "P7-006" {
		t.Errorf("future public confirmation = %+v, want held/P7-006", fixture.FuturePublicConfirmation)
	}
	if fixture.InternalPrimitiveOwner.Task != "P1-010" || !fixture.InternalPrimitiveOwner.InternalOnly || fixture.InternalPrimitiveOwner.PublicActivation {
		t.Errorf("internal primitive owner = %+v, want P1-010 internal-only with no public activation", fixture.InternalPrimitiveOwner)
	}
}

// --- Boundary absences (structural, AST-based) ---

// productionCodeTokens returns the string literals and identifier names
// appearing in one production source file, in their original case. Comments
// are deliberately excluded: documentation may name HELD concepts (for
// example the held token format or incarnation binding) to record that they
// are NOT implemented, and only executable code is scanned for their actual
// presence.
func productionCodeTokens(t *testing.T, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var tokens []string
	ast.Inspect(parsed, func(node ast.Node) bool {
		switch value := node.(type) {
		case *ast.BasicLit:
			if value.Kind == token.STRING {
				tokens = append(tokens, value.Value)
			}
		case *ast.Ident:
			tokens = append(tokens, value.Name)
		}
		return true
	})
	return tokens
}

// TestDeletionHeldArtifactsAbsent proves no production source in the package
// implements the HELD deletion-confirmation artifacts: no public confirmation
// token format, no generic prepare/apply deletion routes, no incarnation
// binding, and no ABA prevention. The check scans string literals and
// identifiers (never comments) of every non-test source file.
func TestDeletionHeldArtifactsAbsent(t *testing.T) {
	t.Parallel()
	// Lowercased substring terms. These never appear in legitimate
	// identifiers or literals, so a plain substring match is exact.
	forbiddenSubstrings := []string{
		"c1_",                           // the HELD public confirmation token prefix
		"incarnation",                   // HELD incarnation bindings
		"preparedeletion",               // HELD generic preparation route
		"applydeletion",                 // HELD generic apply route
		"confirmationtoken",             // HELD token machinery
		"confirmation_token",            // HELD token machinery
		"confirmationhash",              // HELD token storage
		"invalid_confirmation",          // HELD error code
		"confirmation_expired",          // HELD error code
		"confirmation_stale",            // HELD error code
		"confirmation_mismatch",         // HELD error code
		"resource_incarnation_conflict", // HELD error code
	}
	// The ABA acronym is matched case-sensitively ("ABA" or "Aba") so the
	// ordinary word "database" (which contains the letters a-b-a) is not
	// flagged; a real ABA-prevention identifier or literal would carry the
	// acronym in one of these casings.
	forbiddenAcronyms := []string{"ABA", "Aba"}
	for _, file := range packageSourceFiles(t) {
		for _, tokenValue := range productionCodeTokens(t, file) {
			lower := strings.ToLower(tokenValue)
			for _, term := range forbiddenSubstrings {
				if strings.Contains(lower, term) {
					t.Errorf("%s code token %q contains HELD artifact %q", filepath.Base(file), tokenValue, term)
				}
			}
			for _, acronym := range forbiddenAcronyms {
				if strings.Contains(tokenValue, acronym) {
					t.Errorf("%s code token %q contains HELD ABA-prevention artifact %q", filepath.Base(file), tokenValue, acronym)
				}
			}
		}
	}
}

// TestDeletionNoDurableAuditAppend proves P1-010 performs no durable audit
// append: the audit hook and the confirmation hook are interface contracts
// (not appenders), and no production source carries a string literal that
// references the durable audit tables.
func TestDeletionNoDurableAuditAppend(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]any{
		"DeletionAuditHook":        (*DeletionAuditHook)(nil),
		"DeletionConfirmationHook": (*DeletionConfirmationHook)(nil),
	} {
		if kind := reflect.TypeOf(value).Elem().Kind(); kind != reflect.Interface {
			t.Errorf("%s is %s, want an interface contract (no durable append implementation)", name, kind)
		}
	}
	for _, file := range packageSourceFiles(t) {
		for _, tokenValue := range productionCodeTokens(t, file) {
			for _, table := range []string{"audit_events", "audit_keys", "audit_checkpoints"} {
				if strings.Contains(strings.ToLower(tokenValue), table) {
					t.Errorf("%s code token %q references durable audit table %q; P1-010 defines the audit-hook contract only", filepath.Base(file), tokenValue, table)
				}
			}
		}
	}
}

// TestDeletionNoTranslationAwareCascade proves P1-010 still implements no
// translation-aware cascade: outside the P2-006 owner file (translations.go,
// which owns the translation table SQL added by production migration 0010),
// no production source references the translation tables, and the deletion
// target kinds are exactly the four structure kinds (no translation-key
// target). Translation-aware cascade ORCHESTRATION remains P7-006 scope; the
// P2-006 store owns only the storage effects (key-presence/value removal and
// revision effects) that orchestration composes.
func TestDeletionNoTranslationAwareCascade(t *testing.T) {
	t.Parallel()
	for _, file := range packageSourceFiles(t) {
		if filepath.Base(file) == "translations.go" {
			// The P2-006 translation store is the single owning file for the
			// translation tables (see TestNoAggregateOrchestration).
			continue
		}
		for _, tokenValue := range productionCodeTokens(t, file) {
			for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
				if strings.Contains(strings.ToLower(tokenValue), table) {
					t.Errorf("%s code token %q references translation table %q outside its P2-006 owner file; no translation-aware cascade exists in P1-010", filepath.Base(file), tokenValue, table)
				}
			}
		}
	}
	kinds := []DeletionTargetKind{
		DeletionTargetApplication,
		DeletionTargetEnvironment,
		DeletionTargetNamespace,
		DeletionTargetLanguage,
	}
	if len(kinds) != 4 {
		t.Errorf("deletion target kinds = %d, want exactly 4 structure kinds", len(kinds))
	}
	for _, kind := range kinds {
		if strings.Contains(string(kind), "key") || strings.Contains(string(kind), "translation") || strings.Contains(string(kind), "value") {
			t.Errorf("deletion target kind %q is translation-aware; P1-010 is structure-only", kind)
		}
	}
}

// TestDeletionNoPublicRoute proves the P1-010 types expose no public DELETE
// route: deletion.go imports no HTTP package, and no exported function or
// method it declares has a route-registration or HTTP-handler name.
func TestDeletionNoPublicRoute(t *testing.T) {
	t.Parallel()
	path := filepath.Join(mustGetwd(t), "deletion.go")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read deletion.go: %v", err)
	}
	if strings.Contains(string(content), `"net/http"`) {
		t.Error("deletion.go imports net/http; P1-010 exposes no public route")
	}
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse deletion.go: %v", err)
	}
	for _, declaration := range parsed.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || !function.Name.IsExported() {
			continue
		}
		name := strings.ToLower(function.Name.Name)
		for _, forbidden := range []string{"route", "handler", "servehttp", "mount", "register"} {
			if strings.Contains(name, forbidden) {
				t.Errorf("deletion.go declares exported function %s; P1-010 exposes no public route", function.Name.Name)
			}
		}
	}
}

// TestDeletionNoDeleteMethodActivation is the explicit DELETE-method
// route-absence check (P1-010 review round 1, Spec minor#4). It proves no
// public DELETE activation exists on two precise axes:
//   - no production source carries a bare "DELETE" HTTP-method string literal
//     of the kind route registration uses (SQL "DELETE FROM ..." literals are
//     distinct, longer literals and are not flagged); and
//   - no exported method on any store or deletion type is named with the
//     DELETE HTTP verb — removal is exposed only as the internal Remove
//     primitive, never as a public Delete handler.
func TestDeletionNoDeleteMethodActivation(t *testing.T) {
	t.Parallel()
	for _, file := range packageSourceFiles(t) {
		for _, tokenValue := range productionCodeTokens(t, file) {
			if tokenValue == `"DELETE"` {
				t.Errorf("%s carries a bare DELETE HTTP-method literal; P1-010 activates no public DELETE route", filepath.Base(file))
			}
		}
	}
	for name, value := range map[string]any{
		"ApplicationStore":        &ApplicationStore{},
		"MembershipStore":         &MembershipStore{},
		"GrantStore":              &GrantStore{},
		"NamespaceStore":          &NamespaceStore{},
		"LanguageStore":           &LanguageStore{},
		"EnvironmentStore":        &EnvironmentStore{},
		"DeletionImpactProjector": &DeletionImpactProjector{},
	} {
		storeType := reflect.TypeOf(value)
		for index := 0; index < storeType.NumMethod(); index++ {
			method := storeType.Method(index)
			if method.IsExported() && strings.HasPrefix(method.Name, "Delete") {
				t.Errorf("%s.%s is named with the DELETE HTTP verb; removal is exposed only as the internal Remove primitive", name, method.Name)
			}
		}
	}
}

// mustGetwd returns the package working directory or fails the test.
func mustGetwd(t *testing.T) string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return directory
}
