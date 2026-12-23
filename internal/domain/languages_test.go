package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file covers the P1-007 language and source-locale primitives
// (DOM-004, DOM-011, TR-002): catalog loading and Google mapping, custom
// language warnings, add/reorder/remove, default source set/reassign,
// source-language deletion protection, structure-revision increments,
// OrderedLocales descriptor output, route absence, removal-acceptance
// absence, and the absence of environment_languages rows.
//
// The export-structure-hash semantics are asserted through the published
// canonical.ExportStructureHash algorithm over the OrderedLocales descriptor
// the store returns: the hash input is exactly the declared ordered locale
// list plus the namespace set, so ordered-locale-list changes change it and
// default-source-only changes do not (DOM-011).

// normativeCatalogPath is the normative predefined language catalog document
// (ADR-0008), read relative to the package directory like the other contract
// pinning tests in this package.
const normativeCatalogPath = "../../docs/contract/language-catalog-v1.json"

// normativeCatalogSHA256 pins the exact normative catalog document, matching
// the digest the benchmark dataset generator publishes
// (benchmark/dataset.LanguageCatalogSHA256).
const normativeCatalogSHA256 = "94d8f1fa9444f73525341ee36821a7109513dc36632b59cdadc8d785ce4bdf7f"

// loadTestCatalog reads and parses the normative catalog document.
func loadTestCatalog(t *testing.T) *LanguageCatalog {
	t.Helper()
	data, err := os.ReadFile(normativeCatalogPath)
	if err != nil {
		t.Fatalf("read normative language catalog: %v", err)
	}
	catalog, err := ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("parse normative language catalog: %v", err)
	}
	return catalog
}

// newTestLanguageStore builds a LanguageStore over the handle with the
// normative catalog and the shared manual clock.
func newTestLanguageStore(t *testing.T, handle *contract.Handle, clock *testutil.ManualClock) *LanguageStore {
	t.Helper()
	return NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), WithClock(clock.Now))
}

// structureHashOf returns the published export-structure hash for the
// descriptor's declared ordered locale list with an empty namespace set —
// the export whose declared locale list is exactly this descriptor's.
func structureHashOf(t *testing.T, descriptor OrderedLocales) string {
	t.Helper()
	hash, err := canonical.ExportStructureHash(descriptor.Locales(), nil)
	if err != nil {
		t.Fatalf("ExportStructureHash: %v", err)
	}
	return hash
}

// TestParseLanguageCatalogNormativeDocument covers catalog loading and
// Google mapping against the normative ADR-0008 document.
func TestParseLanguageCatalogNormativeDocument(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(normativeCatalogPath)
	if err != nil {
		t.Fatalf("read normative catalog: %v", err)
	}
	digest := sha256.Sum256(data)
	if got := hex.EncodeToString(digest[:]); got != normativeCatalogSHA256 {
		t.Fatalf("normative catalog SHA-256 = %s, want %s (the catalog document changed without a catalog-version review)", got, normativeCatalogSHA256)
	}
	catalog, err := ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("ParseLanguageCatalog: %v", err)
	}
	if catalog.Version() != "2026-12-21" {
		t.Errorf("Version = %q, want 2026-12-21", catalog.Version())
	}
	if catalog.Provider() != "google" || catalog.Model() != "nmt" {
		t.Errorf("Provider/Model = %q/%q, want google/nmt", catalog.Provider(), catalog.Model())
	}
	if catalog.Len() != 84 {
		t.Errorf("Len = %d, want 84 catalog entries", catalog.Len())
	}
	// Every entry satisfies the ADR-0007 grammar and carries a non-empty
	// Google code; locales are unique (the parser rejects duplicates).
	seen := map[string]struct{}{}
	for _, entry := range catalog.Entries() {
		if err := ValidateLocale(entry.Locale); err != nil {
			t.Errorf("catalog locale %q fails the ADR-0007 grammar: %v", entry.Locale, err)
		}
		if entry.GoogleTranslateCode == "" {
			t.Errorf("catalog locale %q has an empty Google code", entry.Locale)
		}
		if _, duplicate := seen[entry.Locale]; duplicate {
			t.Errorf("catalog locale %q appears twice", entry.Locale)
		}
		seen[entry.Locale] = struct{}{}
	}
	// Spot-check the Google mappings, including the explicit nb -> no alias
	// (ADR-0008 point 2: locale and Google code may differ).
	for locale, wantCode := range map[string]string{
		"en": "en", "de": "de", "fil": "fil", "nb": "no", "no": "no",
		"zh-CN": "zh-CN", "zh-TW": "zh-TW", "pt-BR": "pt-BR", "pt-PT": "pt-PT",
		"fr-CA": "fr-CA", "es": "es", "ja": "ja",
	} {
		entry, ok := catalog.Lookup(locale)
		if !ok {
			t.Errorf("Lookup(%q) not found in the normative catalog", locale)
			continue
		}
		if entry.GoogleTranslateCode != wantCode {
			t.Errorf("Lookup(%q).GoogleTranslateCode = %q, want %q", locale, entry.GoogleTranslateCode, wantCode)
		}
	}
	if entry, _ := catalog.Lookup("nb"); entry.DisplayName != "Norwegian Bokmål" {
		t.Errorf("nb display name = %q, want Norwegian Bokmål", entry.DisplayName)
	}
	if _, ok := catalog.Lookup("en-US"); ok {
		t.Error("Lookup(en-US) found; the catalog must not contain en-US")
	}
	if _, ok := catalog.Lookup("x-acme"); ok {
		t.Error("Lookup(x-acme) found; custom tags must not be in the catalog")
	}
}

// TestParseLanguageCatalogRejectsInvalidDocuments covers the catalog
// validation rules from ADR-0008: unique locales, entry shape, grammar,
// nonempty Google codes, and document identity.
func TestParseLanguageCatalogRejectsInvalidDocuments(t *testing.T) {
	t.Parallel()
	valid := `{
	  "schemaVersion": 1,
	  "kind": "language-catalog",
	  "catalogVersion": "2026-12-21",
	  "provider": "google",
	  "model": "nmt",
	  "source": "https://cloud.google.com/translate/docs/languages",
	  "languages": [
	    {"locale": "en", "displayName": "English", "googleTranslateCode": "en"},
	    {"locale": "nb", "displayName": "Norwegian Bokmål", "googleTranslateCode": "no"}
	  ]
	}`
	if _, err := ParseLanguageCatalog([]byte(valid)); err != nil {
		t.Fatalf("valid minimal catalog rejected: %v", err)
	}

	cases := map[string]string{
		"wrong schema version": strings.Replace(valid, `"schemaVersion": 1`, `"schemaVersion": 2`, 1),
		"wrong kind":           strings.Replace(valid, `"kind": "language-catalog"`, `"kind": "other"`, 1),
		"bad catalog version":  strings.Replace(valid, `"catalogVersion": "2026-12-21"`, `"catalogVersion": "v1"`, 1),
		"empty provider":       strings.Replace(valid, `"provider": "google"`, `"provider": ""`, 1),
		"empty languages": strings.Replace(valid, `"languages": [
	    {"locale": "en", "displayName": "English", "googleTranslateCode": "en"},
	    {"locale": "nb", "displayName": "Norwegian Bokmål", "googleTranslateCode": "no"}
	  ]`, `"languages": []`, 1),
		"duplicate locale": strings.Replace(valid, `{"locale": "nb", "displayName": "Norwegian Bokmål", "googleTranslateCode": "no"}`,
			`{"locale": "en", "displayName": "English again", "googleTranslateCode": "en"}`, 1),
		"invalid locale grammar": strings.Replace(valid, `"locale": "en"`, `"locale": "EN"`, 1),
		"empty google code":      strings.Replace(valid, `"googleTranslateCode": "en"`, `"googleTranslateCode": ""`, 1),
		"wrong provider const":   strings.Replace(valid, `"provider": "google"`, `"provider": "deepl"`, 1),
		"wrong model const":      strings.Replace(valid, `"model": "nmt"`, `"model": "llm"`, 1),
		"unknown entry field": strings.Replace(valid, `{"locale": "en", "displayName": "English", "googleTranslateCode": "en"}`,
			`{"locale": "en", "displayName": "English", "googleTranslateCode": "en", "extra": true}`, 1),
		"unknown document field": strings.Replace(valid, `"model": "nmt",`, `"model": "nmt", "extra": 1,`, 1),
		"trailing document":      valid + `{}`,
		"malformed JSON":         `{"schemaVersion": 1,`,
	}
	for name, document := range cases {
		if _, err := ParseLanguageCatalog([]byte(document)); err == nil {
			t.Errorf("%s: ParseLanguageCatalog succeeded, want error", name)
		}
	}
}

// TestLanguageCatalogResolve covers the DOM-004/ADR-0007 resolution rules:
// catalog mapping, the nb -> no alias, custom warnings, catalog collision,
// and the prohibition on deriving mappings by stripping subtags.
func TestLanguageCatalogResolve(t *testing.T) {
	t.Parallel()
	catalog := loadTestCatalog(t)

	// A catalog locale added as non-custom resolves with its immutable
	// catalog-versioned mapping snapshot.
	resolution, err := catalog.Resolve("nb", false)
	if err != nil {
		t.Fatalf("Resolve(nb, false): %v", err)
	}
	if resolution.Custom || resolution.GoogleTranslateCode != "no" || resolution.CatalogVersion != "2026-12-21" ||
		!resolution.AutoTranslationSupported || resolution.Warning != "" {
		t.Errorf("Resolve(nb, false) = %+v, want mapped catalog snapshot with alias code no", resolution)
	}

	// A custom tag exactly equal to a catalog locale is rejected
	// (locale_use_catalog_entry).
	if _, err := catalog.Resolve("en", true); !errors.Is(err, ErrLocaleUseCatalogEntry) {
		t.Errorf("Resolve(en, true) error = %v, want ErrLocaleUseCatalogEntry", err)
	}

	// A non-custom tag absent from the catalog is rejected
	// (language_not_in_catalog) — even when stripping subtags would hit a
	// catalog entry: de-CH must not be derived from de.
	if _, err := catalog.Resolve("de-CH", false); !errors.Is(err, ErrLanguageNotInCatalog) {
		t.Errorf("Resolve(de-CH, false) error = %v, want ErrLanguageNotInCatalog", err)
	}
	if _, err := catalog.Resolve("tlh", false); !errors.Is(err, ErrLanguageNotInCatalog) {
		t.Errorf("Resolve(tlh, false) error = %v, want ErrLanguageNotInCatalog", err)
	}

	// Any other custom tag resolves with a null mapping, auto-translation
	// unsupported, and a visible warning — including tags whose base
	// language is in the catalog (no subtag stripping).
	for _, locale := range []string{"x-acme", "en-x-acme", "de-CH", "tlh"} {
		resolution, err := catalog.Resolve(locale, true)
		if err != nil {
			t.Fatalf("Resolve(%q, true): %v", locale, err)
		}
		if !resolution.Custom || resolution.GoogleTranslateCode != "" || resolution.CatalogVersion != "" ||
			resolution.AutoTranslationSupported || resolution.Warning == "" {
			t.Errorf("Resolve(%q, true) = %+v, want custom unmapped with warning", locale, resolution)
		}
		if !strings.Contains(resolution.Warning, locale) {
			t.Errorf("Resolve(%q, true) warning %q does not name the locale", locale, resolution.Warning)
		}
	}

	// Grammar validation happens before catalog rules.
	if _, err := catalog.Resolve("EN", true); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("Resolve(EN, true) error = %v, want ErrInvalidLocale", err)
	}
	if _, err := catalog.Resolve("und", false); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("Resolve(und, false) error = %v, want ErrInvalidLocale", err)
	}
}

// TestExportStructureHashSemantics pins the DOM-011 export-structure-hash
// semantics of the ordered locale list through the published canonical
// algorithm: order and membership change the hash, the default source does
// not.
func TestExportStructureHashSemantics(t *testing.T) {
	t.Parallel()
	locales, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	// Golden: the published CJSONv1 export-structure hash over the declared
	// ordered locale list with an empty namespace set.
	const wantGolden = "sha256:e51a8374b2b43113978f1423f2151aeb473cd231d42999b379a6fb4aa40c491d"
	if got := structureHashOf(t, locales); got != wantGolden {
		t.Errorf("export-structure hash = %q, want golden %q", got, wantGolden)
	}

	// Reordering changes the hash (ordered-locale-list change).
	reordered, err := NewOrderedLocales([]string{"de", "en", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales reordered: %v", err)
	}
	if structureHashOf(t, reordered) == wantGolden {
		t.Error("reordered locale list produced the same hash; order must change the export-structure hash")
	}

	// Membership change changes the hash.
	added, err := NewOrderedLocales([]string{"en", "de", "pt-BR", "fr"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales added: %v", err)
	}
	if structureHashOf(t, added) == wantGolden {
		t.Error("extended locale list produced the same hash; membership must change the export-structure hash")
	}

	// Default-source-only change leaves the hash unchanged (DOM-011:
	// default-source-only changes increment structureRevision without
	// changing exportStructureHash).
	otherSource, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "de")
	if err != nil {
		t.Fatalf("NewOrderedLocales other source: %v", err)
	}
	if got := structureHashOf(t, otherSource); got != wantGolden {
		t.Errorf("default-source-only change altered the hash to %q; the default source must not be part of the export-structure hash input", got)
	}
}

// TestLanguageStoreAddAndOrderedLocales covers add mechanics, the catalog
// mapping snapshot, custom warnings, the first-language default source, and
// the OrderedLocales descriptor output on both backends.
func TestLanguageStoreAddAndOrderedLocales(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "lang-app")

		// A fresh application owns zero languages: the descriptor cannot be
		// built (DOM-003 requires at least one), and the row listing is empty.
		if _, err := languages.OrderedLocales(ctx, application.ID); !errors.Is(err, ErrNoLanguages) {
			t.Errorf("OrderedLocales on empty application error = %v, want ErrNoLanguages", err)
		}
		if list, err := languages.ListForApplication(ctx, application.ID); err != nil || len(list) != 0 {
			t.Errorf("ListForApplication on empty application = %v, %v, want empty", list, err)
		}

		// The first language becomes the default source (DOM-003).
		english, err := languages.Add(ctx, application.ID, "en", false)
		if err != nil {
			t.Fatalf("Add(en): %v", err)
		}
		if !english.IsDefaultSource || english.Position != 0 || english.Custom {
			t.Errorf("first language = %+v, want default source at position 0, non-custom", english)
		}
		if english.CatalogVersion != "2026-12-21" || english.GoogleTranslateCode != "en" || !english.AutoTranslationSupported() || english.Warning() != "" {
			t.Errorf("catalog snapshot = %+v, want version 2026-12-21 code en supported without warning", english)
		}
		if !english.CreatedAt.Equal(clock.Now()) {
			t.Errorf("CreatedAt = %v, want the test clock %v", english.CreatedAt, clock.Now())
		}

		clock.Advance(1000)
		if _, err := languages.Add(ctx, application.ID, "de", false); err != nil {
			t.Fatalf("Add(de): %v", err)
		}
		if _, err := languages.Add(ctx, application.ID, "pt-BR", false); err != nil {
			t.Fatalf("Add(pt-BR): %v", err)
		}

		// Custom language with a visible warning and a null mapping snapshot.
		custom, err := languages.Add(ctx, application.ID, "x-acme", true)
		if err != nil {
			t.Fatalf("Add(x-acme custom): %v", err)
		}
		if !custom.Custom || custom.GoogleTranslateCode != "" || custom.CatalogVersion != "" || custom.AutoTranslationSupported() {
			t.Errorf("custom language = %+v, want unmapped custom", custom)
		}
		if custom.Warning() == "" {
			t.Error("custom language has no warning; DOM-004 requires a visible warning")
		}
		if custom.IsDefaultSource {
			t.Error("later addition became the default source; only the first language is")
		}

		// The OrderedLocales descriptor (the LanguagePort exchange) preserves
		// application order and the default source.
		descriptor, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR", "x-acme"}) {
			t.Errorf("OrderedLocales = %v, want [en de pt-BR x-acme]", got)
		}
		if descriptor.DefaultSource() != "en" {
			t.Errorf("DefaultSource = %q, want en", descriptor.DefaultSource())
		}

		// Row-level listing carries positions and mapping snapshots.
		list, err := languages.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		if len(list) != 4 {
			t.Fatalf("ListForApplication returned %d rows, want 4", len(list))
		}
		for index, language := range list {
			if language.Position != index {
				t.Errorf("row %d position = %d, want contiguous %d", index, language.Position, index)
			}
		}
		if list[3].Locale != "x-acme" || !list[3].Custom || list[3].GoogleTranslateCode != "" {
			t.Errorf("custom row = %+v, want null mapping snapshot", list[3])
		}
		if list[0].CatalogVersion != "2026-12-21" || list[0].GoogleTranslateCode != "en" {
			t.Errorf("catalog row = %+v, want the mapping snapshot", list[0])
		}

		// Duplicate and rule-violating adds write nothing, including no
		// revision increment.
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if _, err := languages.Add(ctx, application.ID, "en", false); !errors.Is(err, ErrDuplicateLanguage) {
			t.Errorf("duplicate Add error = %v, want ErrDuplicateLanguage", err)
		}
		if _, err := languages.Add(ctx, application.ID, "en", true); !errors.Is(err, ErrLocaleUseCatalogEntry) {
			t.Errorf("custom catalog-locale Add error = %v, want ErrLocaleUseCatalogEntry", err)
		}
		if _, err := languages.Add(ctx, application.ID, "tlh", false); !errors.Is(err, ErrLanguageNotInCatalog) {
			t.Errorf("unknown non-custom Add error = %v, want ErrLanguageNotInCatalog", err)
		}
		if _, err := languages.Add(ctx, application.ID, "EN", true); !errors.Is(err, ErrInvalidLocale) {
			t.Errorf("invalid grammar Add error = %v, want ErrInvalidLocale", err)
		}
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after rejected adds: %v", err)
		}
		if after.StructureRevision != before.StructureRevision {
			t.Errorf("rejected adds changed structureRevision %d -> %d", before.StructureRevision, after.StructureRevision)
		}
		if got := countRows(t, handle, "application_languages"); got != 4 {
			t.Errorf("application_languages rows = %d, want 4 after rejected adds", got)
		}

		// Unknown applications are domain sentinels on every entry point.
		const missing = "01MISSING000000000000000001"
		if _, err := languages.Add(ctx, missing, "en", false); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := languages.OrderedLocales(ctx, missing); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("OrderedLocales unknown application error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := languages.ListForApplication(ctx, missing); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ListForApplication unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestLanguageStoreReorder covers explicit reordering, its validation rules,
// the actual-change no-op, and the structure-revision/hash effects on both
// backends.
func TestLanguageStoreReorder(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "reorder-app")
		for _, locale := range []string{"en", "de", "fr"} {
			if _, err := languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%s): %v", locale, err)
			}
		}
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		digestBefore, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}

		if err := languages.Reorder(ctx, application.ID, []string{"fr", "en", "de"}); err != nil {
			t.Fatalf("Reorder: %v", err)
		}
		descriptor, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales after reorder: %v", err)
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"fr", "en", "de"}) {
			t.Errorf("order after reorder = %v, want [fr en de]", got)
		}
		if descriptor.DefaultSource() != "en" {
			t.Errorf("default source after reorder = %q, want en (reorder never changes the source)", descriptor.DefaultSource())
		}
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after reorder: %v", err)
		}
		if after.StructureRevision != before.StructureRevision+1 {
			t.Errorf("structureRevision = %d, want %d (reorder increments once)", after.StructureRevision, before.StructureRevision+1)
		}
		if structureHashOf(t, descriptor) == structureHashOf(t, digestBefore) {
			t.Error("reorder left the export-structure hash unchanged; ordered-locale-list changes must change it")
		}
		// Positions were renumbered contiguously in the new order.
		list, err := languages.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		for index, language := range list {
			if language.Position != index {
				t.Errorf("row %d (%s) position = %d, want %d", index, language.Locale, language.Position, index)
			}
		}

		// An identical reorder is an actual-change no-op.
		if err := languages.Reorder(ctx, application.ID, []string{"fr", "en", "de"}); err != nil {
			t.Fatalf("identical Reorder: %v", err)
		}
		afterNoop, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after no-op reorder: %v", err)
		}
		if afterNoop.StructureRevision != after.StructureRevision {
			t.Errorf("identical reorder incremented structureRevision %d -> %d", after.StructureRevision, afterNoop.StructureRevision)
		}

		// Validation rules: duplicates, unknown locales, and incomplete lists
		// write nothing.
		if err := languages.Reorder(ctx, application.ID, []string{"en", "en", "de"}); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("duplicate reorder error = %v, want ErrInvalidDescriptor", err)
		}
		if err := languages.Reorder(ctx, application.ID, []string{"en", "de", "es"}); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("unknown-locale reorder error = %v, want ErrLanguageNotFound", err)
		}
		if err := languages.Reorder(ctx, application.ID, []string{"en", "de"}); !errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("incomplete reorder error = %v, want ErrInvalidDescriptor", err)
		}
		if err := languages.Reorder(ctx, application.ID, []string{"en", "de", "EN"}); !errors.Is(err, ErrInvalidLocale) {
			t.Errorf("invalid-grammar reorder error = %v, want ErrInvalidLocale", err)
		}
		if err := languages.Reorder(ctx, "01MISSING000000000000000001", []string{"en"}); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("unknown-application reorder error = %v, want ErrApplicationNotFound", err)
		}
		final, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after rejected reorders: %v", err)
		}
		if final.StructureRevision != after.StructureRevision {
			t.Errorf("rejected reorders changed structureRevision %d -> %d", after.StructureRevision, final.StructureRevision)
		}
	})
}

// TestLanguageStoreSetDefaultSource covers default source set/reassign, the
// actual-change no-op, and the DOM-011 rule that default-source-only changes
// increment structureRevision without changing the export-structure hash.
func TestLanguageStoreSetDefaultSource(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "source-app")
		for _, locale := range []string{"en", "de"} {
			if _, err := languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%s): %v", locale, err)
			}
		}
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		digestBefore, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}

		if err := languages.SetDefaultSource(ctx, application.ID, "de"); err != nil {
			t.Fatalf("SetDefaultSource(de): %v", err)
		}
		descriptor, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if descriptor.DefaultSource() != "de" {
			t.Errorf("DefaultSource = %q, want de", descriptor.DefaultSource())
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
			t.Errorf("locales = %v, want unchanged order [en de]", got)
		}
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after reassign: %v", err)
		}
		if after.StructureRevision != before.StructureRevision+1 {
			t.Errorf("structureRevision = %d, want %d (default-source change increments once)", after.StructureRevision, before.StructureRevision+1)
		}
		if structureHashOf(t, descriptor) != structureHashOf(t, digestBefore) {
			t.Error("default-source-only change altered the export-structure hash; exportStructureHash must not change")
		}
		// Exactly one default source row remains.
		list, err := languages.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		defaults := 0
		for _, language := range list {
			if language.IsDefaultSource {
				defaults++
				if language.Locale != "de" {
					t.Errorf("default source row = %q, want de", language.Locale)
				}
			}
		}
		if defaults != 1 {
			t.Errorf("default source rows = %d, want exactly 1", defaults)
		}

		// Reassigning the current default source is an actual-change no-op.
		if err := languages.SetDefaultSource(ctx, application.ID, "de"); err != nil {
			t.Fatalf("no-op SetDefaultSource: %v", err)
		}
		afterNoop, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after no-op: %v", err)
		}
		if afterNoop.StructureRevision != after.StructureRevision {
			t.Errorf("no-op reassign incremented structureRevision %d -> %d", after.StructureRevision, afterNoop.StructureRevision)
		}

		if err := languages.SetDefaultSource(ctx, application.ID, "fr"); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("unknown locale error = %v, want ErrLanguageNotFound", err)
		}
		if err := languages.SetDefaultSource(ctx, application.ID, "EN"); !errors.Is(err, ErrInvalidLocale) {
			t.Errorf("invalid grammar error = %v, want ErrInvalidLocale", err)
		}
		if err := languages.SetDefaultSource(ctx, "01MISSING000000000000000001", "en"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("unknown application error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestLanguageStoreRemove covers basic removal, position renumbering, and
// the source-language deletion protection (must reassign first) on both
// backends.
func TestLanguageStoreRemove(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "remove-app")
		for _, locale := range []string{"en", "de", "fr"} {
			if _, err := languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%s): %v", locale, err)
			}
		}

		// The default source is protected until reassigned (DOM-010 basic
		// mechanic).
		before, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if err := languages.Remove(ctx, application.ID, "en"); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("Remove(default source) error = %v, want ErrSourceLanguageProtected", err)
		}
		after, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after protected removal: %v", err)
		}
		if after.StructureRevision != before.StructureRevision {
			t.Errorf("protected removal changed structureRevision %d -> %d", before.StructureRevision, after.StructureRevision)
		}
		if got := countRows(t, handle, "application_languages"); got != 3 {
			t.Errorf("rows after protected removal = %d, want 3", got)
		}

		// Removing a non-source language renumbers the remaining rows
		// contiguously, preserving relative order.
		digestBefore, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if err := languages.Remove(ctx, application.ID, "de"); err != nil {
			t.Fatalf("Remove(de): %v", err)
		}
		descriptor, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales after remove: %v", err)
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"en", "fr"}) {
			t.Errorf("locales after remove = %v, want [en fr]", got)
		}
		list, err := languages.ListForApplication(ctx, application.ID)
		if err != nil {
			t.Fatalf("ListForApplication: %v", err)
		}
		for index, language := range list {
			if language.Position != index {
				t.Errorf("row %d (%s) position = %d, want contiguous %d", index, language.Locale, language.Position, index)
			}
		}
		afterRemove, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after remove: %v", err)
		}
		if afterRemove.StructureRevision != after.StructureRevision+1 {
			t.Errorf("structureRevision = %d, want %d (remove increments once)", afterRemove.StructureRevision, after.StructureRevision+1)
		}
		if structureHashOf(t, descriptor) == structureHashOf(t, digestBefore) {
			t.Error("remove left the export-structure hash unchanged; membership changes must change it")
		}

		// After reassignment the former source can be removed.
		if err := languages.SetDefaultSource(ctx, application.ID, "fr"); err != nil {
			t.Fatalf("SetDefaultSource(fr): %v", err)
		}
		if err := languages.Remove(ctx, application.ID, "en"); err != nil {
			t.Fatalf("Remove(en) after reassign: %v", err)
		}
		descriptor, err = languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"fr"}) || descriptor.DefaultSource() != "fr" {
			t.Errorf("descriptor = %v/%q, want [fr]/fr", descriptor.Locales(), descriptor.DefaultSource())
		}

		// The last remaining language is the default source and therefore
		// protected by the same rule: an application can never be left
		// without a language.
		if err := languages.Remove(ctx, application.ID, "fr"); !errors.Is(err, ErrSourceLanguageProtected) {
			t.Errorf("Remove(last language) error = %v, want ErrSourceLanguageProtected", err)
		}

		if err := languages.Remove(ctx, application.ID, "es"); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("Remove(unknown) error = %v, want ErrLanguageNotFound", err)
		}
		if err := languages.Remove(ctx, application.ID, "EN"); !errors.Is(err, ErrInvalidLocale) {
			t.Errorf("Remove(invalid grammar) error = %v, want ErrInvalidLocale", err)
		}
		if err := languages.Remove(ctx, "01MISSING000000000000000001", "en"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Remove(unknown application) error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestLanguageStoreRevisionAndProjectionEffects proves the DOM-011 revision
// and virtual-projection semantics on both backends: language addition
// changes subsequent virtual-only projections without environment-shell
// writes, ordered-locale-list changes increment structureRevision and change
// the export-structure hash, default-source-only changes increment the
// revision without changing the hash, and unrelated applications are
// unaffected.
func TestLanguageStoreRevisionAndProjectionEffects(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "projection-app")
		other := createTestApplication(t, applications, "other-app")
		if _, err := languages.Add(ctx, other.ID, "en", false); err != nil {
			t.Fatalf("Add to other application: %v", err)
		}
		otherBefore, err := applications.Revisions(ctx, other.ID)
		if err != nil {
			t.Fatalf("Revisions other: %v", err)
		}

		// The prohibited per-environment shell tables do not exist at all.
		for _, table := range []string{"environment_languages", "environment_namespaces"} {
			var count int
			if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
				t.Errorf("prohibited shell table %q exists", table)
			}
		}

		// Language addition changes the subsequent virtual-only projection
		// input (the OrderedLocales descriptor P1-009 consumes) while writing
		// only application-owned rows.
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}
		projectionBefore, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		revisionBefore, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if _, err := languages.Add(ctx, application.ID, "de", false); err != nil {
			t.Fatalf("Add(de): %v", err)
		}
		projectionAfter, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales after add: %v", err)
		}
		if got := projectionAfter.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
			t.Errorf("projection locales after add = %v, want [en de]", got)
		}
		if structureHashOf(t, projectionAfter) == structureHashOf(t, projectionBefore) {
			t.Error("language addition left the export-structure hash unchanged")
		}
		revisionAfter, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after add: %v", err)
		}
		if revisionAfter.StructureRevision != revisionBefore.StructureRevision+1 {
			t.Errorf("structureRevision = %d, want %d", revisionAfter.StructureRevision, revisionBefore.StructureRevision+1)
		}
		// Only application-owned rows were written: no environment rows exist
		// and the environments table stays empty.
		if got := countRows(t, handle, "environments"); got != 0 {
			t.Errorf("environments rows = %d, want 0 (language addition must not write environment shells)", got)
		}
		if got := countRows(t, handle, "application_languages"); got != 3 {
			t.Errorf("application_languages rows = %d, want 3 (two here, one in the other application)", got)
		}

		// Default-source-only change: revision increments, hash unchanged.
		if err := languages.SetDefaultSource(ctx, application.ID, "de"); err != nil {
			t.Fatalf("SetDefaultSource: %v", err)
		}
		projectionSource, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales after source change: %v", err)
		}
		revisionSource, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after source change: %v", err)
		}
		if revisionSource.StructureRevision != revisionAfter.StructureRevision+1 {
			t.Errorf("default-source change structureRevision = %d, want %d", revisionSource.StructureRevision, revisionAfter.StructureRevision+1)
		}
		if structureHashOf(t, projectionSource) != structureHashOf(t, projectionAfter) {
			t.Error("default-source-only change altered the export-structure hash")
		}

		// Unrelated applications must not invalidate an operation (DOM-011):
		// the other application's revision and descriptor are untouched.
		otherAfter, err := applications.Revisions(ctx, other.ID)
		if err != nil {
			t.Fatalf("Revisions other after: %v", err)
		}
		if otherAfter.StructureRevision != otherBefore.StructureRevision {
			t.Errorf("other application structureRevision = %d, want untouched %d", otherAfter.StructureRevision, otherBefore.StructureRevision)
		}
		otherDescriptor, err := languages.OrderedLocales(ctx, other.ID)
		if err != nil {
			t.Fatalf("OrderedLocales other: %v", err)
		}
		if got := otherDescriptor.Locales(); !reflect.DeepEqual(got, []string{"en"}) {
			t.Errorf("other application locales = %v, want [en]", got)
		}
	})
}

// TestLanguageStoreAtomicRollback proves the language row change and its
// structure-revision increment commit atomically on both backends: an
// injected before-commit failure rolls back both.
func TestLanguageStoreAtomicRollback(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		application := createTestApplication(t, applications, "rollback-app")
		hooks := &failBeforeCommitHooks{err: errors.New("injected before-commit failure")}
		languages := NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t),
			WithClock(clock.Now), WithTxHooks(hooks))

		if _, err := languages.Add(ctx, application.ID, "en", false); err == nil {
			t.Fatal("Add with injected before-commit failure succeeded, want error")
		}
		if got := countRows(t, handle, "application_languages"); got != 0 {
			t.Errorf("application_languages rows = %d after rollback, want 0", got)
		}
		revisions, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if revisions.StructureRevision != InitialStructureRevision {
			t.Errorf("structureRevision = %d after rollback, want the initial %d", revisions.StructureRevision, InitialStructureRevision)
		}
	})
}

// TestLanguageStoreAmbientTransaction proves the ambient-transaction pattern
// P2-013 will use for full aggregate orchestration: a LanguageStore
// constructed over a caller-owned *sql.Tx joins that transaction, so a
// rollback undoes the language row and its structure-revision increment
// together, and a commit persists both.
func TestLanguageStoreAmbientTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		application := createTestApplication(t, applications, "ambient-app")

		// Rolled-back ambient transaction: neither the row nor the revision
		// increment persists.
		rollbackTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin rollback tx: %v", err)
		}
		rollbackStore := NewLanguageStore(rollbackTx, handle.Backend, loadTestCatalog(t), WithClock(clock.Now))
		if _, err := rollbackStore.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add inside ambient tx: %v", err)
		}
		if err := rollbackTx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if got := countRows(t, handle, "application_languages"); got != 0 {
			t.Errorf("language row persisted despite ambient rollback: %d rows", got)
		}
		revisions, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if revisions.StructureRevision != InitialStructureRevision {
			t.Errorf("structureRevision = %d after ambient rollback, want %d", revisions.StructureRevision, InitialStructureRevision)
		}

		// Committed ambient transaction: the row and the increment persist.
		commitTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin commit tx: %v", err)
		}
		commitStore := NewLanguageStore(commitTx, handle.Backend, loadTestCatalog(t), WithClock(clock.Now))
		if _, err := commitStore.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add inside ambient tx: %v", err)
		}
		if err := commitTx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		languages := newTestLanguageStore(t, handle, clock)
		descriptor, err := languages.OrderedLocales(ctx, application.ID)
		if err != nil {
			t.Fatalf("OrderedLocales after ambient commit: %v", err)
		}
		if got := descriptor.Locales(); !reflect.DeepEqual(got, []string{"en"}) {
			t.Errorf("locales after ambient commit = %v, want [en]", got)
		}
		revisions, err = applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after ambient commit: %v", err)
		}
		if revisions.StructureRevision != InitialStructureRevision+1 {
			t.Errorf("structureRevision = %d after ambient commit, want %d", revisions.StructureRevision, InitialStructureRevision+1)
		}
	})
}

// TestOrderedLocalesStorageIntegrityBackstop proves the OrderedLocales read
// path reports corrupted persisted state as a storage-integrity failure
// (ErrStorageUnavailable), never as a domain sentinel: an application whose
// rows flag two default sources — or none — cannot yield a descriptor, and
// the corruption is surfaced loudly (review round 1, minor: backstop test).
// The corrupt rows are seeded directly via SQL, bypassing the store's
// invariants, on both backends.
func TestOrderedLocalesStorageIntegrityBackstop(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)

		seed := func(t *testing.T, applicationID, locale string, position int, isDefault bool) {
			t.Helper()
			if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
				"INSERT INTO application_languages (application_id, locale, position, is_default_source, catalog_entry, google_translate_code, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
				applicationID, locale, position, isDefault, "2026-12-21", locale, formatTimestamp(clock.Now())); err != nil {
				t.Fatalf("seed corrupt row %s: %v", locale, err)
			}
		}

		// Two default sources: the descriptor invariant is violated.
		twoDefaults := createTestApplication(t, applications, "corrupt-two-defaults")
		seed(t, twoDefaults.ID, "en", 0, true)
		seed(t, twoDefaults.ID, "de", 1, true)
		if _, err := languages.OrderedLocales(ctx, twoDefaults.ID); !errors.Is(err, ErrStorageUnavailable) {
			t.Errorf("two defaults: OrderedLocales error = %v, want ErrStorageUnavailable", err)
		} else if errors.Is(err, ErrNoLanguages) || errors.Is(err, ErrInvalidDescriptor) {
			t.Errorf("two defaults: error must not be a domain sentinel: %v", err)
		}

		// Zero default sources: same integrity failure.
		noDefault := createTestApplication(t, applications, "corrupt-no-default")
		seed(t, noDefault.ID, "en", 0, false)
		if _, err := languages.OrderedLocales(ctx, noDefault.ID); !errors.Is(err, ErrStorageUnavailable) {
			t.Errorf("zero defaults: OrderedLocales error = %v, want ErrStorageUnavailable", err)
		}

		// Sanity: a well-formed application still reads cleanly.
		healthy := createTestApplication(t, applications, "corrupt-healthy")
		seed(t, healthy.ID, "en", 0, true)
		seed(t, healthy.ID, "de", 1, false)
		if _, err := languages.OrderedLocales(ctx, healthy.ID); err != nil {
			t.Errorf("healthy application: OrderedLocales error = %v, want nil", err)
		}
	})
}

// TestLanguageRouteAndRemovalAcceptanceAbsence proves the P1-007 boundary
// absences in `make test`: no confirmed-removal acceptance machinery exists
// (P1-010/DOM-010 scope: no impact counts, no confirmation tokens, no
// prepare/apply deletion flow). The structural route-absence checks for
// LanguageStore (no HTTP signatures, no route registration) live in
// absence_test.go; this test pins the removal-acceptance absence.
func TestLanguageRouteAndRemovalAcceptanceAbsence(t *testing.T) {
	t.Parallel()

	// No exported LanguageStore method may look like a confirmed-deletion
	// acceptance flow (impact counts, confirmation, prepare/apply).
	storeType := reflect.TypeOf(&LanguageStore{})
	for index := 0; index < storeType.NumMethod(); index++ {
		method := storeType.Method(index)
		if !method.IsExported() {
			continue
		}
		name := strings.ToLower(method.Name)
		for _, forbidden := range []string{"confirm", "prepare", "apply", "impact", "deletion", "cascade"} {
			if strings.Contains(name, forbidden) {
				t.Errorf("LanguageStore.%s looks like confirmed-removal acceptance machinery; that belongs to P1-010/DOM-010", method.Name)
			}
		}
	}

	// No production source may reference confirmation-token machinery
	// (c1_ tokens) or deletion impact/prepare/apply contracts.
	for _, file := range packageSourceFiles(t) {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(content)
		for _, forbidden := range []string{"c1_", "confirmationToken", "confirmation_token", "impactHash", "impact_hash", "PrepareDeletion", "ApplyDeletion"} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s references %q; confirmed-removal acceptance belongs to P1-010/DOM-010", filepath.Base(file), forbidden)
			}
		}
	}
}
