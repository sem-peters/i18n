package conformance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
)

// LanguagesSuite is the executable mapping for `make conformance
// SUITE=languages` (implementation plan P1-007, REQ DOM-004, DOM-011,
// TR-002). It runs the real dual-backend application-owned language behavior
// of the internal/domain primitives against the production migrations on
// every selected backend leg.
//
// Per the P1-007 plan text, the suite claims only real dual-backend
// application-owned language behavior: the predefined catalog mapping,
// custom warnings, the ordered locale list with its default source, and the
// basic add/order/source/remove mechanics with their structure-revision
// effects. It claims no integrated current/future environment projection
// acceptance (P1-009), no confirmed cascading removal (P1-010/DOM-010), no
// translation values (P2-006), and no public language endpoint (P2-014);
// the pure catalog/descriptor goldens, language-route absence, and
// removal-acceptance absence checks live in `make test` (internal/domain
// tests).
func LanguagesSuite() Suite {
	return Suite{
		Name: "languages",
		Cases: []Case{
			{Name: "language_catalog_loading", Requirements: []string{"DOM-004", "TR-002"}, Run: languagesCatalogLoading},
			{Name: "language_add_and_ordered_locales", Requirements: []string{"DOM-004"}, Run: languagesAddAndOrderedLocales},
			{Name: "language_validation_and_catalog_rules", Requirements: []string{"DOM-004"}, Run: languagesValidationAndCatalogRules},
			{Name: "language_reorder", Requirements: []string{"DOM-004", "DOM-011"}, Run: languagesReorder},
			{Name: "default_source_reassignment", Requirements: []string{"DOM-004", "DOM-011", "TR-002"}, Run: languagesDefaultSourceReassignment},
			{Name: "source_language_deletion_protection", Requirements: []string{"DOM-004"}, Run: languagesSourceLanguageDeletionProtection},
			{Name: "language_removal", Requirements: []string{"DOM-004", "DOM-011"}, Run: languagesRemoval},
			{Name: "structure_revision_effects", Requirements: []string{"DOM-011"}, Run: languagesStructureRevisionEffects},
			{Name: "language_add_atomicity", Requirements: []string{"DOM-004", "DOM-011"}, Run: languagesAddAtomicity},
			{Name: "virtual_projection_after_add", Requirements: []string{"DOM-004", "DOM-011"}, Run: languagesVirtualProjectionAfterAdd},
			{Name: "no_environment_shell_rows", Requirements: []string{"DOM-004"}, Run: languagesNoEnvironmentShellRows},
		},
	}
}

// languageFixture bundles the domain stores and the parsed normative catalog
// for one suite case on one backend leg.
type languageFixture struct {
	applications *domain.ApplicationStore
	languages    *domain.LanguageStore
	catalog      *domain.LanguageCatalog
}

// languageCatalogPath resolves the normative catalog document independently
// of the working directory: verification legs run from the repository root
// while ordinary unit tests run from the package directory.
func languageCatalogPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve conformance source path")
	}
	root := filepath.Dir(filepath.Dir(file)) // conformance/ -> repository root
	return filepath.Join(root, "docs", "contract", "language-catalog-v1.json")
}

// loadSuiteCatalog reads and parses the normative ADR-0008 catalog document.
func loadSuiteCatalog(t *testing.T) *domain.LanguageCatalog {
	t.Helper()
	data, err := os.ReadFile(languageCatalogPath(t))
	if err != nil {
		t.Fatalf("read normative language catalog: %v", err)
	}
	catalog, err := domain.ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("parse normative language catalog: %v", err)
	}
	return catalog
}

// newLanguageFixture applies the production migrations and builds the
// application and language stores over the leg database with the leg's
// manual clock and deterministic ULID generator.
func newLanguageFixture(t *testing.T, ctx *Context) *languageFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	options := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	catalog := loadSuiteCatalog(t)
	return &languageFixture{
		applications: domain.NewApplicationStore(ctx.DB, ctx.Backend, options...),
		languages:    domain.NewLanguageStore(ctx.DB, ctx.Backend, catalog, options...),
		catalog:      catalog,
	}
}

// createApplication creates an application through the domain store.
func (f *languageFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// assertStructureRevision reads the application structure revision and
// compares it with the wanted value.
func (f *languageFixture) assertStructureRevision(t *testing.T, applicationID string, want int64) {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if revisions.StructureRevision != want {
		t.Errorf("structure revision = %d, want %d", revisions.StructureRevision, want)
	}
}

// structureHashOf returns the published export-structure hash for the
// descriptor's declared ordered locale list with an empty namespace set.
func structureHashOf(t *testing.T, descriptor domain.OrderedLocales) string {
	t.Helper()
	hash, err := canonical.ExportStructureHash(descriptor.Locales(), nil)
	if err != nil {
		t.Fatalf("ExportStructureHash: %v", err)
	}
	return hash
}

// languagesCatalogLoading proves the predefined catalog loads and maps to
// Google Translate codes on every backend leg: the normative document parses,
// the nb -> no alias resolves, and custom resolution warns without deriving
// mappings (DOM-004, TR-002).
func languagesCatalogLoading(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)

	if fixture.catalog.Version() != "2026-12-21" {
		t.Errorf("catalog version = %q, want 2026-12-21", fixture.catalog.Version())
	}
	if fixture.catalog.Len() != 84 {
		t.Errorf("catalog entries = %d, want 84", fixture.catalog.Len())
	}
	entry, ok := fixture.catalog.Lookup("nb")
	if !ok || entry.GoogleTranslateCode != "no" {
		t.Errorf("Lookup(nb) = %+v, %t, want the explicit alias to Google code no", entry, ok)
	}
	for _, locale := range []string{"en", "de", "fr", "ja", "zh-CN", "pt-BR"} {
		if entry, ok := fixture.catalog.Lookup(locale); !ok || entry.GoogleTranslateCode == "" {
			t.Errorf("Lookup(%q) = %+v, %t, want a mapped catalog entry", locale, entry, ok)
		}
	}

	// Custom resolution: null mapping, unsupported, visible warning; no
	// subtag stripping.
	resolution, err := fixture.catalog.Resolve("de-CH", true)
	if err != nil {
		t.Fatalf("Resolve(de-CH, true): %v", err)
	}
	if !resolution.Custom || resolution.AutoTranslationSupported || resolution.GoogleTranslateCode != "" || resolution.Warning == "" {
		t.Errorf("Resolve(de-CH, true) = %+v, want custom unmapped with warning", resolution)
	}
	if _, err := fixture.catalog.Resolve("de-CH", false); !errors.Is(err, domain.ErrLanguageNotInCatalog) {
		t.Errorf("Resolve(de-CH, false) error = %v, want ErrLanguageNotInCatalog (no derived mapping)", err)
	}
	if _, err := fixture.catalog.Resolve("en", true); !errors.Is(err, domain.ErrLocaleUseCatalogEntry) {
		t.Errorf("Resolve(en, true) error = %v, want ErrLocaleUseCatalogEntry", err)
	}
}

// languagesAddAndOrderedLocales proves real dual-backend language adds and
// the LanguagePort descriptor output: ordered locale list, first-language
// default source, catalog mapping snapshots, and custom warnings (DOM-004).
func languagesAddAndOrderedLocales(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "language-app")

	if _, err := fixture.languages.OrderedLocales(background, application.ID); !errors.Is(err, domain.ErrNoLanguages) {
		t.Errorf("OrderedLocales on fresh application error = %v, want ErrNoLanguages", err)
	}

	first, err := fixture.languages.Add(background, application.ID, "en", false)
	if err != nil {
		t.Fatalf("Add(en): %v", err)
	}
	if !first.IsDefaultSource || first.Position != 0 {
		t.Errorf("first language = %+v, want default source at position 0", first)
	}
	if first.CatalogVersion != "2026-12-21" || first.GoogleTranslateCode != "en" || !first.AutoTranslationSupported() {
		t.Errorf("first language snapshot = %+v, want the catalog mapping snapshot", first)
	}
	if !first.CreatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("CreatedAt = %v, want the leg clock %v", first.CreatedAt, ctx.Clock.Now())
	}

	for _, locale := range []string{"de", "pt-BR"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}
	custom, err := fixture.languages.Add(background, application.ID, "x-acme", true)
	if err != nil {
		t.Fatalf("Add(x-acme): %v", err)
	}
	if !custom.Custom || custom.AutoTranslationSupported() || custom.Warning() == "" {
		t.Errorf("custom language = %+v, want unmapped with a visible warning", custom)
	}

	descriptor, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR", "x-acme"}) {
		t.Errorf("OrderedLocales = %v, want application order [en de pt-BR x-acme]", got)
	}
	if descriptor.DefaultSource() != "en" {
		t.Errorf("DefaultSource = %q, want en", descriptor.DefaultSource())
	}

	list, err := fixture.languages.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("ListForApplication = %d rows, want 4", len(list))
	}
	for index, language := range list {
		if language.Position != index {
			t.Errorf("row %d position = %d, want contiguous %d", index, language.Position, index)
		}
	}
	if list[3].Custom != true || list[3].GoogleTranslateCode != "" || list[3].CatalogVersion != "" {
		t.Errorf("custom row = %+v, want a null mapping snapshot", list[3])
	}
}

// languagesValidationAndCatalogRules proves the add validation rules and
// sentinels on both backends: grammar, duplicates, catalog collision,
// unknown non-custom locales, and unknown applications write nothing
// (DOM-004).
func languagesValidationAndCatalogRules(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "validation-app")

	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add(en): %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)

	for _, locale := range []string{"", "EN", "en_us", "und", "en-u-ca-gregory", "x-"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, true); !errors.Is(err, domain.ErrInvalidLocale) {
			t.Errorf("Add(%q) error = %v, want ErrInvalidLocale", locale, err)
		}
	}
	if _, err := fixture.languages.Add(background, application.ID, "en", false); !errors.Is(err, domain.ErrDuplicateLanguage) {
		t.Errorf("duplicate Add error = %v, want ErrDuplicateLanguage", err)
	}
	if _, err := fixture.languages.Add(background, application.ID, "en", true); !errors.Is(err, domain.ErrLocaleUseCatalogEntry) {
		t.Errorf("custom catalog-locale Add error = %v, want ErrLocaleUseCatalogEntry", err)
	}
	if _, err := fixture.languages.Add(background, application.ID, "tlh", false); !errors.Is(err, domain.ErrLanguageNotInCatalog) {
		t.Errorf("unknown non-custom Add error = %v, want ErrLanguageNotInCatalog", err)
	}
	if _, err := fixture.languages.Add(background, "01MISSING000000000000000001", "en", false); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
	}

	// Rejected adds write no rows and no revision increments.
	if got := countTable(t, ctx, "application_languages"); got != 1 {
		t.Errorf("application_languages = %d rows after rejected adds, want 1", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
}

// languagesReorder proves explicit reordering on both backends: the ordered
// locale list changes, the structure revision increments exactly once, the
// export-structure hash of the declared locale list changes, and an identical
// reorder is an actual-change no-op (DOM-004, DOM-011).
func languagesReorder(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "reorder-app")
	for _, locale := range []string{"en", "de", "fr"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}
	before, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}

	if err := fixture.languages.Reorder(background, application.ID, []string{"fr", "en", "de"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	after, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales after reorder: %v", err)
	}
	if got := after.Locales(); !reflect.DeepEqual(got, []string{"fr", "en", "de"}) {
		t.Errorf("order after reorder = %v, want [fr en de]", got)
	}
	if after.DefaultSource() != "en" {
		t.Errorf("default source after reorder = %q, want en", after.DefaultSource())
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
	if structureHashOf(t, after) == structureHashOf(t, before) {
		t.Error("reorder left the export-structure hash unchanged")
	}

	// Identical reorder: no revision increment.
	if err := fixture.languages.Reorder(background, application.ID, []string{"fr", "en", "de"}); err != nil {
		t.Fatalf("identical Reorder: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)

	// Invalid reorders write nothing.
	if err := fixture.languages.Reorder(background, application.ID, []string{"en", "en", "de"}); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("duplicate reorder error = %v, want ErrInvalidDescriptor", err)
	}
	if err := fixture.languages.Reorder(background, application.ID, []string{"en", "de", "es"}); !errors.Is(err, domain.ErrLanguageNotFound) {
		t.Errorf("unknown-locale reorder error = %v, want ErrLanguageNotFound", err)
	}
	if err := fixture.languages.Reorder(background, application.ID, []string{"en", "de"}); !errors.Is(err, domain.ErrInvalidDescriptor) {
		t.Errorf("incomplete reorder error = %v, want ErrInvalidDescriptor", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
}

// languagesDefaultSourceReassignment proves default source set/reassign on
// both backends: the structure revision increments while the export-structure
// hash stays unchanged (default-source-only change, DOM-011), and
// reassigning the current source is a no-op (DOM-004, TR-002).
func languagesDefaultSourceReassignment(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "source-app")
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}
	before, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}

	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource(de): %v", err)
	}
	after, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales after reassign: %v", err)
	}
	if after.DefaultSource() != "de" {
		t.Errorf("DefaultSource = %q, want de", after.DefaultSource())
	}
	if got := after.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("locales = %v, want unchanged order [en de]", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)
	if structureHashOf(t, after) != structureHashOf(t, before) {
		t.Error("default-source-only change altered the export-structure hash; it must not change")
	}

	// Reassigning the current default source is an actual-change no-op.
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("no-op SetDefaultSource: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)

	if err := fixture.languages.SetDefaultSource(background, application.ID, "fr"); !errors.Is(err, domain.ErrLanguageNotFound) {
		t.Errorf("unknown locale error = %v, want ErrLanguageNotFound", err)
	}
	if err := fixture.languages.SetDefaultSource(background, "01MISSING000000000000000001", "en"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// languagesSourceLanguageDeletionProtection proves the source-language
// deletion protection on both backends: the default source cannot be removed
// until the source is reassigned, and the last remaining language is
// protected by the same rule (DOM-004, DOM-010 basic mechanic; confirmed
// cascading removal belongs to P1-010).
func languagesSourceLanguageDeletionProtection(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "protection-app")
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}

	if err := fixture.languages.Remove(background, application.ID, "en"); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("Remove(default source) error = %v, want ErrSourceLanguageProtected", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)
	if got := countTable(t, ctx, "application_languages"); got != 2 {
		t.Errorf("rows after protected removal = %d, want 2", got)
	}

	// Reassign first, then the former source can be removed.
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource(de): %v", err)
	}
	if err := fixture.languages.Remove(background, application.ID, "en"); err != nil {
		t.Fatalf("Remove(en) after reassign: %v", err)
	}
	descriptor, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"de"}) || descriptor.DefaultSource() != "de" {
		t.Errorf("descriptor = %v/%q, want [de]/de", descriptor.Locales(), descriptor.DefaultSource())
	}

	// The last remaining language is the default source and protected.
	if err := fixture.languages.Remove(background, application.ID, "de"); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Errorf("Remove(last language) error = %v, want ErrSourceLanguageProtected", err)
	}
}

// languagesRemoval proves basic application-owned language removal on both
// backends: the row disappears, remaining positions are renumbered
// contiguously preserving order, the structure revision increments once, and
// the export-structure hash changes (DOM-004, DOM-011).
func languagesRemoval(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "removal-app")
	for _, locale := range []string{"en", "de", "fr"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}
	before, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}

	if err := fixture.languages.Remove(background, application.ID, "de"); err != nil {
		t.Fatalf("Remove(de): %v", err)
	}
	after, err := fixture.languages.OrderedLocales(background, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales after remove: %v", err)
	}
	if got := after.Locales(); !reflect.DeepEqual(got, []string{"en", "fr"}) {
		t.Errorf("locales after remove = %v, want [en fr]", got)
	}
	list, err := fixture.languages.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	for index, language := range list {
		if language.Position != index {
			t.Errorf("row %d (%s) position = %d, want contiguous %d", index, language.Locale, language.Position, index)
		}
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
	if structureHashOf(t, after) == structureHashOf(t, before) {
		t.Error("remove left the export-structure hash unchanged")
	}

	if err := fixture.languages.Remove(background, application.ID, "de"); !errors.Is(err, domain.ErrLanguageNotFound) {
		t.Errorf("second Remove error = %v, want ErrLanguageNotFound", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
}

// languagesStructureRevisionEffects proves the DOM-011 revision effects on
// both backends: every committed ordered-locale-list or default-source change
// increments the application structure revision exactly once, rejected
// operations write no increment, and unrelated applications are unaffected.
func languagesStructureRevisionEffects(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "revision-app")
	other := fixture.createApplication(t, "unrelated-app")
	if _, err := fixture.languages.Add(background, other.ID, "en", false); err != nil {
		t.Fatalf("Add to other application: %v", err)
	}

	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)
	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add(en): %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+1)
	if _, err := fixture.languages.Add(background, application.ID, "de", false); err != nil {
		t.Fatalf("Add(de): %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)
	if err := fixture.languages.Reorder(background, application.ID, []string{"de", "en"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+3)
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource: %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+4)
	if err := fixture.languages.Remove(background, application.ID, "en"); err != nil {
		t.Fatalf("Remove(en): %v", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+5)

	// Rejected operations write no increment.
	if _, err := fixture.languages.Add(background, application.ID, "de", false); !errors.Is(err, domain.ErrDuplicateLanguage) {
		t.Fatalf("duplicate Add error = %v, want ErrDuplicateLanguage", err)
	}
	if err := fixture.languages.Remove(background, application.ID, "de"); !errors.Is(err, domain.ErrSourceLanguageProtected) {
		t.Fatalf("protected Remove error = %v, want ErrSourceLanguageProtected", err)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+5)

	// Unrelated applications must not invalidate an operation (DOM-011).
	fixture.assertStructureRevision(t, other.ID, domain.InitialStructureRevision+1)
}

// languagesAddAtomicity proves the language row change and its
// structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both.
func languagesAddAtomicity(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "atomic-app")

	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hooked := domain.NewLanguageStore(ctx.DB, ctx.Backend, fixture.catalog,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))

	if _, err := hooked.Add(background, application.ID, "en", false); err == nil {
		t.Fatal("Add with injected before-commit failure succeeded, want error")
	}
	if got := countTable(t, ctx, "application_languages"); got != 0 {
		t.Errorf("application_languages = %d rows after rolled-back add, want 0", got)
	}
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision)
}

// languagesVirtualProjectionAfterAdd proves on both backends that language
// addition changes subsequent virtual-only projections without
// environment-shell writes: re-reading the real LanguagePort descriptor after
// Add yields the new ordered locale list, the export-structure hash computed
// from the declared locale list changes, and no environment_languages rows,
// physical missing-value shell rows, or empty-shell key rows are created
// (DOM-004, DOM-011).
func languagesVirtualProjectionAfterAdd(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "projection-app")

	readProjectionInput := func(t *testing.T) domain.OrderedLocales {
		t.Helper()
		descriptor, err := fixture.languages.OrderedLocales(background, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		return descriptor
	}

	if _, err := fixture.languages.Add(background, application.ID, "en", false); err != nil {
		t.Fatalf("Add(en): %v", err)
	}
	before := readProjectionInput(t)
	beforeHash := structureHashOf(t, before)

	// Language addition changes the subsequent projection input.
	if _, err := fixture.languages.Add(background, application.ID, "de", false); err != nil {
		t.Fatalf("Add(de): %v", err)
	}
	after := readProjectionInput(t)
	if got := after.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("projection locales after add = %v, want [en de]", got)
	}
	if structureHashOf(t, after) == beforeHash {
		t.Error("export-structure hash unchanged after language addition")
	}

	// Only application-owned rows were persisted: no environment shell rows,
	// no physical missing-value shell rows, no empty-shell key rows — the
	// prohibited shell tables do not exist, and the P2-006 translation tables
	// (migration 0010) hold no rows after pure structure operations.
	if got := countTable(t, ctx, "application_languages"); got != 2 {
		t.Errorf("application_languages = %d rows, want exactly 2 application-owned rows", got)
	}
	if got := countTable(t, ctx, "environments"); got != 0 {
		t.Errorf("environments = %d rows, want 0 (P1-009 scope)", got)
	}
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
	fixture.assertStructureRevision(t, application.ID, domain.InitialStructureRevision+2)
}

// languagesNoEnvironmentShellRows proves the P1-007 row catalog on both
// backends: using the language primitives persists only application-owned
// language rows (plus structure-revision increments), and the prohibited
// per-environment shell tables never exist (DOM-004).
func languagesNoEnvironmentShellRows(t *testing.T, ctx *Context) {
	fixture := newLanguageFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "catalog-app")

	for _, locale := range []string{"en", "de", "fr"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add(%s): %v", locale, err)
		}
	}
	if _, err := fixture.languages.OrderedLocales(background, application.ID); err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if _, err := fixture.languages.ListForApplication(background, application.ID); err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if err := fixture.languages.Reorder(background, application.ID, []string{"de", "en", "fr"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	if err := fixture.languages.SetDefaultSource(background, application.ID, "de"); err != nil {
		t.Fatalf("SetDefaultSource: %v", err)
	}
	if err := fixture.languages.Remove(background, application.ID, "fr"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if got := countTable(t, ctx, "application_languages"); got != 2 {
		t.Errorf("application_languages = %d rows, want 2 application-owned rows", got)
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
	if got := countTable(t, ctx, "application_namespaces"); got != 0 {
		t.Errorf("application_namespaces = %d rows, want 0 (P1-008 scope)", got)
	}
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists", table)
		}
	}
}
