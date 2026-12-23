package conformance

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
)

// TranslationSemanticsSuite is the executable mapping for `make conformance
// SUITE=translation_semantics` (implementation plan P2-006, REQ DOM-007,
// DOM-008, DOM-009, DOM-011, DOM-013). It runs the real dual-backend
// translation storage behavior of the internal/domain TranslationStore against
// the CURRENT production migrations (including migration 0010) on every
// selected backend leg — not against P1-010 fixtures.
//
// Per the P2-006 plan text, the suite claims real dual-backend key grammar,
// environment-local presence, exact UTF-8 values, the missing/empty
// distinction with no fallback, value versions, scope revisions, the DOM-013
// size limits, and the translation-aware storage deletion/revision effects
// used by later deletion acceptance — all without a P1-010 dependency. It
// claims no public DELETE activation, no cascade orchestration, no
// authorization decision, and no public endpoint (P2-007/P7-006 scope); the
// pure grammar/limit goldens and the concurrency discipline live in `make
// test` (internal/domain tests).
func TranslationSemanticsSuite() Suite {
	return Suite{
		Name: "translation_semantics",
		Cases: []Case{
			{Name: "key_grammar_boundaries", Requirements: []string{"DOM-007"}, Run: translationKeyGrammarBoundaries},
			{Name: "environment_local_presence", Requirements: []string{"DOM-007"}, Run: translationEnvironmentLocalPresence},
			{Name: "exact_utf8_values", Requirements: []string{"DOM-008"}, Run: translationExactUTF8Values},
			{Name: "missing_vs_empty_no_fallback", Requirements: []string{"DOM-009"}, Run: translationMissingVsEmptyNoFallback},
			{Name: "value_versions", Requirements: []string{"DOM-011"}, Run: translationValueVersions},
			{Name: "scope_revisions", Requirements: []string{"DOM-011"}, Run: translationScopeRevisions},
			{Name: "value_size_limit", Requirements: []string{"DOM-013"}, Run: translationValueSizeLimit},
			{Name: "bulk_upsert_limits", Requirements: []string{"DOM-013"}, Run: translationBulkUpsertLimits},
			{Name: "bulk_upsert_atomicity", Requirements: []string{"DOM-013"}, Run: translationBulkUpsertAtomicity},
			{Name: "list_values_semantics", Requirements: []string{"DOM-008", "DOM-009"}, Run: translationListValuesSemantics},
			{Name: "bulk_upsert_update_path", Requirements: []string{"DOM-011", "DOM-013"}, Run: translationBulkUpsertUpdatePath},
			{Name: "key_deletion_storage_effect", Requirements: []string{"DOM-007", "DOM-010"}, Run: translationKeyDeletionStorageEffect},
			{Name: "value_deletion_storage_effect", Requirements: []string{"DOM-009", "DOM-010"}, Run: translationValueDeletionStorageEffect},
			{Name: "scoped_deletion_storage_effects", Requirements: []string{"DOM-010"}, Run: translationScopedDeletionStorageEffects},
			{Name: "structure_cascade_storage_effects", Requirements: []string{"DOM-010"}, Run: translationStructureCascadeStorageEffects},
			{Name: "cross_application_isolation", Requirements: []string{"DOM-007", "DOM-011"}, Run: translationCrossApplicationIsolation},
			{Name: "projection_integration", Requirements: []string{"DOM-007", "DOM-009"}, Run: translationProjectionIntegration},
			{Name: "mutation_atomicity", Requirements: []string{"DOM-011"}, Run: translationMutationAtomicity},
		},
	}
}

// translationFixture bundles the domain stores for one suite case on one
// backend leg, wired over the leg database with the leg's manual clock and
// deterministic ULID generator against the real production migrations.
type translationFixture struct {
	applications *domain.ApplicationStore
	environments *domain.EnvironmentStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	translations *domain.TranslationStore
	projector    *domain.StructureProjector
}

func newTranslationFixture(t *testing.T, ctx *Context) *translationFixture {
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
	translations := domain.NewTranslationStore(ctx.DB, ctx.Backend, options...)
	return &translationFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		translations: translations,
		projector:    domain.NewStructureProjector(environments, languages, namespaces),
	}
}

// createApplication creates an application through the domain store.
func (f *translationFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// buildStructure adds a known structure: languages en (default source) and
// de, namespaces app and admin, environments dev and prod.
func (f *translationFixture) buildStructure(t *testing.T, applicationID string) {
	t.Helper()
	background := context.Background()
	for _, locale := range []string{"en", "de"} {
		if _, err := f.languages.Add(background, applicationID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := f.namespaces.Add(background, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := f.environments.Create(background, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
}

// structureRevision reads the application's current structure revision.
func (f *translationFixture) structureRevision(t *testing.T, applicationID string) int64 {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	return revisions.StructureRevision
}

// contentRevision reads the environment content revision.
func (f *translationFixture) contentRevision(t *testing.T, applicationID, environmentSlug string) int64 {
	t.Helper()
	revision, err := f.translations.EnvironmentContentRevision(context.Background(), applicationID, environmentSlug)
	if err != nil {
		t.Fatalf("ContentRevision(%q): %v", environmentSlug, err)
	}
	return revision
}

// namespaceContentRevision reads the per-(environment, namespace) content
// revision.
func (f *translationFixture) namespaceContentRevision(t *testing.T, applicationID, environmentSlug, namespaceSlug string) int64 {
	t.Helper()
	revision, err := f.translations.NamespaceContentRevision(context.Background(), applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		t.Fatalf("NamespaceContentRevision(%q/%q): %v", environmentSlug, namespaceSlug, err)
	}
	return revision
}

// translationKeyGrammarBoundaries proves the DOM-007 key grammar boundaries on
// both backends at the store boundary: boundary lengths, case sensitivity,
// allowed punctuation, and rejection of invalid keys write nothing.
func translationKeyGrammarBoundaries(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "keygrammar-app")
	fixture.buildStructure(t, application.ID)

	valid := []string{
		"a", "Z", "0", "ab", "hello", "hello.world", "hello_world", "hello-world",
		"a.b_c-d", "a..b", "A9._-z",
		strings.Repeat("a", 254),
		"a" + strings.Repeat(".", 253) + "b", // 255 chars maximum
		strings.Repeat("K", 255),
	}
	for _, key := range valid {
		if _, _, err := fixture.translations.PutKey(background, application.ID, "dev", "app", key); err != nil {
			t.Errorf("PutKey(%q len=%d) = %v, want nil", key, len(key), err)
		}
	}
	invalid := []string{
		"", strings.Repeat("a", 256), ".a", "_a", "-a", "a.", "a_", "a-",
		".", "_", "-", "a b", " a", "a ", "a\tb", "a\nb", "café", "中文", "a/b", "a:b",
	}
	for _, key := range invalid {
		if _, _, err := fixture.translations.PutKey(background, application.ID, "dev", "app", key); !errors.Is(err, domain.ErrInvalidTranslationKey) {
			t.Errorf("PutKey(%q len=%d) = %v, want ErrInvalidTranslationKey", key, len(key), err)
		}
	}
	// Exactly the valid keys were persisted; rejected keys wrote nothing.
	keys, err := fixture.translations.ListKeys(background, application.ID, "dev", "app")
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	if len(keys) != len(valid) {
		t.Errorf("ListKeys = %d keys, want %d (only the valid keys)", len(keys), len(valid))
	}
}

// translationEnvironmentLocalPresence proves DOM-007 environment-local
// presence on both backends: (namespace, key) is the logical identity across
// environments, presence is environment-specific, and the same key text in
// different namespaces is distinct.
func translationEnvironmentLocalPresence(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "presence-app")
	fixture.buildStructure(t, application.ID)

	if _, _, err := fixture.translations.PutKey(background, application.ID, "dev", "app", "hello"); err != nil {
		t.Fatalf("PutKey dev: %v", err)
	}
	// Absent in prod (environment-specific presence).
	if _, err := fixture.translations.GetKey(background, application.ID, "prod", "app", "hello"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("GetKey prod = %v, want ErrTranslationKeyNotFound", err)
	}
	// Distinct in another namespace.
	if _, err := fixture.translations.GetKey(background, application.ID, "dev", "admin", "hello"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("GetKey admin = %v, want ErrTranslationKeyNotFound", err)
	}
	// The same key text exists independently in prod and admin.
	if _, _, err := fixture.translations.PutKey(background, application.ID, "prod", "app", "hello"); err != nil {
		t.Fatalf("PutKey prod: %v", err)
	}
	if _, _, err := fixture.translations.PutKey(background, application.ID, "dev", "admin", "hello"); err != nil {
		t.Fatalf("PutKey admin: %v", err)
	}
	for _, scope := range []struct{ env, ns string }{{"dev", "app"}, {"prod", "app"}, {"dev", "admin"}} {
		if _, err := fixture.translations.GetKey(background, application.ID, scope.env, scope.ns, "hello"); err != nil {
			t.Errorf("GetKey %s/%s = %v, want present", scope.env, scope.ns, err)
		}
	}
}

// translationExactUTF8Values proves DOM-008 byte-exact value round trips on
// both backends and rejects invalid UTF-8.
func translationExactUTF8Values(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "exact-app")
	fixture.buildStructure(t, application.ID)

	values := map[string]string{
		"empty":       "",
		"lf":          "line1\nline2",
		"crlf":        "line1\r\nline2",
		"markdown":    "# Title\n\n**bold**",
		"html":        "<p class=\"x\">Hello &amp; goodbye</p>",
		"placeholder": "Hello {{user.name}}, you have {0} messages and %s left",
		"unicode":     "café naïve 中文 🎉 Ελληνικά",
		"padded":      "  leading and trailing  ",
		"case":        "MiXeD CaSe",
	}
	for key, value := range values {
		if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", key, "en", value); err != nil {
			t.Fatalf("PutValue %q: %v", key, err)
		}
	}
	for key, want := range values {
		got, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", key, "en")
		if err != nil || !present {
			t.Fatalf("GetValue %q = present %t, err %v", key, present, err)
		}
		if got.Value != want {
			t.Errorf("GetValue %q = %q, want exact %q", key, got.Value, want)
		}
	}
	// Invalid UTF-8 is rejected and stores nothing.
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "bad", "en", "\xff\xfe"); !errors.Is(err, domain.ErrInvalidTranslationValue) {
		t.Errorf("PutValue invalid UTF-8 = %v, want ErrInvalidTranslationValue", err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "bad", "en"); err != nil || present {
		t.Errorf("GetValue bad = present %t, err %v; want missing", present, err)
	}
}

// translationMissingVsEmptyNoFallback proves DOM-009 on both backends: missing
// is distinct from an intentional empty string, and no read falls back to
// another locale or environment.
func translationMissingVsEmptyNoFallback(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "missing-app")
	fixture.buildStructure(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", ""); err != nil {
		t.Fatalf("PutValue empty: %v", err)
	}
	// Present empty string.
	if got, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "en"); err != nil || !present || got.Value != "" {
		t.Errorf("GetValue empty = %+v, present %t, err %v; want present empty", got, present, err)
	}
	// Missing de value is distinct from the present empty en value.
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "de"); err != nil || present {
		t.Errorf("GetValue de = present %t, err %v; want missing", present, err)
	}
	// No cross-environment fallback: a prod value does not leak into dev.
	if _, err := fixture.translations.PutValue(background, application.ID, "prod", "app", "k", "de", "prod-de"); err != nil {
		t.Fatalf("PutValue prod de: %v", err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "de"); err != nil || present {
		t.Errorf("GetValue dev/de = present %t, err %v; want still missing (no fallback)", present, err)
	}
}

// translationValueVersions proves DOM-011 per-value versions on both backends:
// start at 1, increment on actual change, no-op on identical bytes, and
// compare-and-swap conflict detection.
func translationValueVersions(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "versions-app")
	fixture.buildStructure(t, application.ID)

	first, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v1")
	if err != nil {
		t.Fatalf("PutValue v1: %v", err)
	}
	if first.Version != 1 {
		t.Errorf("first Version = %d, want 1", first.Version)
	}
	noop, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v1")
	if err != nil {
		t.Fatalf("PutValue noop: %v", err)
	}
	if noop.Version != 1 {
		t.Errorf("no-op Version = %d, want 1", noop.Version)
	}
	second, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v2")
	if err != nil {
		t.Fatalf("PutValue v2: %v", err)
	}
	if second.Version != 2 {
		t.Errorf("second Version = %d, want 2", second.Version)
	}
	if _, err := fixture.translations.CompareAndPutValue(background, application.ID, "dev", "app", "k", "en", 1, "stale"); !errors.Is(err, domain.ErrValueVersionConflict) {
		t.Errorf("stale CompareAndPutValue = %v, want ErrValueVersionConflict", err)
	}
	third, err := fixture.translations.CompareAndPutValue(background, application.ID, "dev", "app", "k", "en", 2, "v3")
	if err != nil {
		t.Fatalf("CompareAndPutValue base=2: %v", err)
	}
	if third.Version != 3 {
		t.Errorf("third Version = %d, want 3", third.Version)
	}
}

// translationScopeRevisions proves DOM-011 scope revisions on both backends:
// content changes advance the environment and namespace content revisions once
// per operation, value/key writes never touch the structure revision, and
// no-op writes advance nothing.
func translationScopeRevisions(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "revisions-app")
	fixture.buildStructure(t, application.ID)
	structureBefore := fixture.structureRevision(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
		t.Errorf("dev content revision = %d, want 1", got)
	}
	if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 1 {
		t.Errorf("dev/app namespace revision = %d, want 1", got)
	}
	if got := fixture.contentRevision(t, application.ID, "prod"); got != 0 {
		t.Errorf("prod content revision = %d, want 0 (environment-local)", got)
	}
	if got := fixture.structureRevision(t, application.ID); got != structureBefore {
		t.Errorf("structure revision = %d after value write, want %d (unchanged)", got, structureBefore)
	}
	// No-op write advances nothing.
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
		t.Fatalf("PutValue noop: %v", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
		t.Errorf("dev content revision after no-op = %d, want 1", got)
	}
	// Actual change advances again.
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v2"); err != nil {
		t.Fatalf("PutValue v2: %v", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != 2 {
		t.Errorf("dev content revision = %d, want 2", got)
	}
	if got := fixture.structureRevision(t, application.ID); got != structureBefore {
		t.Errorf("structure revision = %d, want %d (unchanged by content writes)", got, structureBefore)
	}
}

// translationValueSizeLimit proves the DOM-013 per-value 1 MiB limit on both
// backends: exactly 1 MiB accepted, 1 MiB+1 rejected.
func translationValueSizeLimit(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "sizelimit-app")
	fixture.buildStructure(t, application.ID)

	exact := strings.Repeat("a", domain.MaxTranslationValueBytes)
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "exact", "en", exact); err != nil {
		t.Errorf("PutValue exactly 1 MiB = %v, want nil", err)
	}
	got, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "exact", "en")
	if err != nil || !present || len(got.Value) != domain.MaxTranslationValueBytes {
		t.Errorf("GetValue exact = len %d, present %t, err %v; want %d bytes present", len(got.Value), present, err, domain.MaxTranslationValueBytes)
	}
	over := strings.Repeat("a", domain.MaxTranslationValueBytes+1)
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "over", "en", over); !errors.Is(err, domain.ErrTranslationValueTooLarge) {
		t.Errorf("PutValue 1MiB+1 = %v, want ErrTranslationValueTooLarge", err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "over", "en"); err != nil || present {
		t.Errorf("GetValue over = present %t, err %v; want missing (rejected write stored nothing)", present, err)
	}
}

// translationBulkUpsertLimits proves the DOM-013 bulk limits on both backends:
// 10,000 values accepted, 10,001 rejected, and the 32 MiB decoded limit
// enforced.
func translationBulkUpsertLimits(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "bulklimit-app")
	fixture.buildStructure(t, application.ID)

	// Exactly 10,000 values are accepted.
	items := make([]domain.BulkUpsertItem, 0, domain.MaxBulkUpsertValues)
	for index := 0; index < domain.MaxBulkUpsertValues; index++ {
		items = append(items, domain.BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: "v"})
	}
	if _, err := fixture.translations.BulkUpsert(background, application.ID, "dev", items); err != nil {
		t.Errorf("BulkUpsert 10,000 values = %v, want nil", err)
	}
	// 10,001 values are rejected and write nothing new.
	over := append(append([]domain.BulkUpsertItem(nil), items...), domain.BulkUpsertItem{NamespaceSlug: "app", Key: "last", Locale: "en", Value: "v"})
	if _, err := fixture.translations.BulkUpsert(background, application.ID, "prod", over); !errors.Is(err, domain.ErrBulkUpsertLimitExceeded) {
		t.Errorf("BulkUpsert 10,001 values = %v, want ErrBulkUpsertLimitExceeded", err)
	}
	if got := countTable(t, ctx, "translation_values"); got != domain.MaxBulkUpsertValues {
		t.Errorf("translation_values = %d after rejected over-limit batch, want %d (unchanged)", got, domain.MaxBulkUpsertValues)
	}
	// The 32 MiB decoded limit: 33 items of 1 MiB each exceed it.
	huge := make([]domain.BulkUpsertItem, 0, 33)
	for index := 0; index < 33; index++ {
		huge = append(huge, domain.BulkUpsertItem{NamespaceSlug: "app", Key: "h" + strconv.Itoa(index), Locale: "en", Value: strings.Repeat("x", domain.MaxTranslationValueBytes)})
	}
	if _, err := fixture.translations.BulkUpsert(background, application.ID, "prod", huge); !errors.Is(err, domain.ErrBulkUpsertLimitExceeded) {
		t.Errorf("BulkUpsert 33MiB = %v, want ErrBulkUpsertLimitExceeded", err)
	}
}

// translationBulkUpsertAtomicity proves the DOM-013 atomic bulk upsert on both
// backends: all items commit or none do, omitted keys are never deleted, and a
// missing namespace rolls the whole batch back.
func translationBulkUpsertAtomicity(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "bulkatomic-app")
	fixture.buildStructure(t, application.ID)

	items := []domain.BulkUpsertItem{
		{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "1"},
		{NamespaceSlug: "app", Key: "b", Locale: "de", Value: "2"},
		{NamespaceSlug: "admin", Key: "a", Locale: "en", Value: "3"},
	}
	result, err := fixture.translations.BulkUpsert(background, application.ID, "dev", items)
	if err != nil {
		t.Fatalf("BulkUpsert: %v", err)
	}
	if result.Changed != 3 || result.KeysCreated != 3 {
		t.Errorf("BulkUpsert result = %+v, want Changed=3 KeysCreated=3 (app/a, app/b, admin/a)", result)
	}
	// One atomic operation advances the environment revision once.
	if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
		t.Errorf("dev content revision = %d, want 1 (one atomic operation)", got)
	}
	// A batch with a missing namespace rolls back entirely.
	before := fixture.contentRevision(t, application.ID, "dev")
	_, err = fixture.translations.BulkUpsert(background, application.ID, "dev", []domain.BulkUpsertItem{
		{NamespaceSlug: "app", Key: "new1", Locale: "en", Value: "x"},
		{NamespaceSlug: "ghost", Key: "new2", Locale: "en", Value: "y"},
	})
	if !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("BulkUpsert missing namespace = %v, want ErrNamespaceNotFound", err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "new1", "en"); err != nil || present {
		t.Errorf("rolled-back item = present %t, err %v; want missing (atomic)", present, err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != before {
		t.Errorf("dev content revision after rollback = %d, want %d", got, before)
	}
	// Omitted keys are never deleted.
	if _, err := fixture.translations.BulkUpsert(background, application.ID, "dev", []domain.BulkUpsertItem{{NamespaceSlug: "app", Key: "c", Locale: "en", Value: "9"}}); err != nil {
		t.Fatalf("BulkUpsert omission: %v", err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "a", "en"); err != nil || !present {
		t.Errorf("omitted key a = present %t, err %v; want present (omission never deletes)", present, err)
	}
}

// translationKeyDeletionStorageEffect proves the DOM-010 storage effect of
// environment-local key deletion on both backends: presence and all values are
// removed with their revision effects, and a missing key writes nothing.
func translationKeyDeletionStorageEffect(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "keydel-app")
	fixture.buildStructure(t, application.ID)

	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", locale, "v-"+locale); err != nil {
			t.Fatalf("PutValue %s: %v", locale, err)
		}
	}
	before := fixture.contentRevision(t, application.ID, "dev")
	if err := fixture.translations.DeleteKey(background, application.ID, "dev", "app", "k"); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if _, err := fixture.translations.GetKey(background, application.ID, "dev", "app", "k"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("GetKey after DeleteKey = %v, want ErrTranslationKeyNotFound", err)
	}
	if got := countTable(t, ctx, "translation_values"); got != 0 {
		t.Errorf("translation_values = %d after DeleteKey, want 0", got)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
		t.Errorf("dev content revision = %d after DeleteKey, want %d", got, before+1)
	}
	// A missing key writes nothing, including no revision increment.
	if err := fixture.translations.DeleteKey(background, application.ID, "dev", "app", "k"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("DeleteKey missing = %v, want ErrTranslationKeyNotFound", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
		t.Errorf("dev content revision after missing DeleteKey = %d, want %d", got, before+1)
	}
}

// translationValueDeletionStorageEffect proves the DOM-009/DOM-010 storage
// effect of value deletion on both backends: the value becomes missing while
// key presence remains, with revision effects.
func translationValueDeletionStorageEffect(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "valdel-app")
	fixture.buildStructure(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "v"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	before := fixture.contentRevision(t, application.ID, "dev")
	removed, err := fixture.translations.DeleteValue(background, application.ID, "dev", "app", "k", "en")
	if err != nil || !removed {
		t.Fatalf("DeleteValue = removed %t, err %v; want true, nil", removed, err)
	}
	if _, present, err := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "en"); err != nil || present {
		t.Errorf("GetValue after DeleteValue = present %t, err %v; want missing", present, err)
	}
	if _, err := fixture.translations.GetKey(background, application.ID, "dev", "app", "k"); err != nil {
		t.Errorf("GetKey after DeleteValue = %v, want presence remains", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
		t.Errorf("dev content revision = %d, want %d", got, before+1)
	}
	// Deleting an already-missing value is a no-op.
	removed, err = fixture.translations.DeleteValue(background, application.ID, "dev", "app", "k", "en")
	if err != nil || removed {
		t.Errorf("DeleteValue again = removed %t, err %v; want false, nil", removed, err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
		t.Errorf("dev content revision after no-op DeleteValue = %d, want %d", got, before+1)
	}
}

// translationScopedDeletionStorageEffects proves the single-environment scoped
// removal primitives (DeleteNamespaceContent, DeleteLocaleValues) that later
// cascade orchestration composes, on both backends.
func translationScopedDeletionStorageEffects(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "scoped-app")
	fixture.buildStructure(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "dev-app-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "de", "dev-app-de"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "admin", "k", "en", "dev-admin-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "prod", "app", "k", "en", "prod-app-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}

	// DeleteLocaleValues removes only that locale's values in one environment.
	removed, err := fixture.translations.DeleteLocaleValues(background, application.ID, "dev", "de")
	if err != nil || removed != 1 {
		t.Errorf("DeleteLocaleValues de = removed %d, err %v; want 1, nil", removed, err)
	}
	if _, present, _ := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "de"); present {
		t.Error("dev/app de still present after DeleteLocaleValues")
	}
	if _, present, _ := fixture.translations.GetValue(background, application.ID, "dev", "app", "k", "en"); !present {
		t.Error("dev/app en removed by DeleteLocaleValues de; want kept")
	}

	// DeleteNamespaceContent removes all keys+values of one namespace in one
	// environment only.
	removed, err = fixture.translations.DeleteNamespaceContent(background, application.ID, "dev", "app")
	if err != nil || removed != 1 {
		t.Errorf("DeleteNamespaceContent = removed %d, err %v; want 1, nil", removed, err)
	}
	if _, err := fixture.translations.GetKey(background, application.ID, "dev", "app", "k"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("dev/app key after DeleteNamespaceContent = %v, want ErrTranslationKeyNotFound", err)
	}
	if _, present, _ := fixture.translations.GetValue(background, application.ID, "dev", "admin", "k", "en"); !present {
		t.Error("dev/admin value removed; want kept")
	}
	if _, present, _ := fixture.translations.GetValue(background, application.ID, "prod", "app", "k", "en"); !present {
		t.Error("prod/app value removed; want kept (environment-local)")
	}
}

// translationStructureCascadeStorageEffects proves the production DDL ON DELETE
// CASCADE storage effects (DOM-010) on both backends: deleting an environment,
// namespace, or language row removes the dependent translation rows. These are
// the storage effects later deletion acceptance relies on; the cascade
// orchestration itself is P7-006 scope.
func translationStructureCascadeStorageEffects(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "cascade-app")
	fixture.buildStructure(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "en", "dev-app-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "k", "de", "dev-app-de"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "prod", "app", "k", "en", "prod-app-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "admin", "k", "en", "dev-admin-en"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}

	// Language deletion cascades that locale's values across environments but
	// keeps key presence.
	if err := fixture.languages.Remove(background, application.ID, "de"); err != nil {
		t.Fatalf("Remove language de: %v", err)
	}
	if got := countTable(t, ctx, "translation_values"); got != 3 {
		t.Errorf("translation_values = %d after language deletion, want 3 (only de removed)", got)
	}
	if _, err := fixture.translations.GetKey(background, application.ID, "dev", "app", "k"); err != nil {
		t.Error("key presence removed by language deletion; want kept")
	}

	// Namespace deletion cascades its keys and values across environments.
	if err := fixture.namespaces.Remove(background, application.ID, "admin"); err != nil {
		t.Fatalf("Remove namespace admin: %v", err)
	}
	if got := countTable(t, ctx, "translation_keys"); got != 2 {
		t.Errorf("translation_keys = %d after namespace deletion, want 2", got)
	}

	// Environment deletion cascades that environment's keys, values, and
	// namespace-revision rows.
	if err := fixture.environments.Remove(background, application.ID, "prod"); err != nil {
		t.Fatalf("Remove environment prod: %v", err)
	}
	if got := countTable(t, ctx, "translation_keys"); got != 1 {
		t.Errorf("translation_keys = %d after environment deletion, want 1", got)
	}
	if got := countTable(t, ctx, "translation_values"); got != 1 {
		t.Errorf("translation_values = %d after environment deletion, want 1", got)
	}
	if got := countTable(t, ctx, "translation_namespace_revisions"); got != 1 {
		t.Errorf("translation_namespace_revisions = %d after environment deletion, want 1", got)
	}
}

// translationCrossApplicationIsolation proves translation rows and revision
// effects are application-scoped on both backends (DOM-007, DOM-011).
func translationCrossApplicationIsolation(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	first := fixture.createApplication(t, "first-app")
	second := fixture.createApplication(t, "second-app")
	fixture.buildStructure(t, first.ID)
	fixture.buildStructure(t, second.ID)

	if _, err := fixture.translations.PutValue(background, first.ID, "dev", "app", "k", "en", "first"); err != nil {
		t.Fatalf("PutValue first: %v", err)
	}
	if _, present, err := fixture.translations.GetValue(background, second.ID, "dev", "app", "k", "en"); err != nil || present {
		t.Errorf("second app value = present %t, err %v; want missing (isolation)", present, err)
	}
	if got := fixture.contentRevision(t, second.ID, "dev"); got != 0 {
		t.Errorf("second app dev content revision = %d, want 0 (isolation)", got)
	}
	if got := fixture.contentRevision(t, first.ID, "dev"); got != 1 {
		t.Errorf("first app dev content revision = %d, want 1", got)
	}
}

// translationProjectionIntegration proves the P2-006 storage wires into the
// P1-009 virtual-only projection on both backends: real stored keys flow
// through ListEnvironmentKeyInputs into StructureProjector.Project, and
// SynthesizeCells synthesizes missing cells at read time.
func translationProjectionIntegration(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "projection-app")
	fixture.buildStructure(t, application.ID)

	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "app", "hello", "en", "Hello"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if _, err := fixture.translations.PutValue(background, application.ID, "dev", "admin", "invoice.title", "de", "Rechnung"); err != nil {
		t.Fatalf("PutValue: %v", err)
	}

	keys, err := fixture.translations.ListEnvironmentKeyInputs(background, application.ID, "dev")
	if err != nil {
		t.Fatalf("ListEnvironmentKeyInputs: %v", err)
	}
	if keys.Len() != 2 {
		t.Fatalf("ListEnvironmentKeyInputs Len = %d, want 2", keys.Len())
	}
	projection, err := fixture.projector.Project(background, application.ID, "dev", keys)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	cells := domain.SynthesizeCells(projection)
	if len(cells) != 4 {
		t.Fatalf("SynthesizeCells = %d cells, want 4 (2 keys x 2 locales)", len(cells))
	}
	for _, cell := range cells {
		if cell.State != domain.CellMissing {
			t.Errorf("cell %+v state = %v, want CellMissing (synthesized at read time)", cell, cell.State)
		}
	}
	if got := projection.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"admin", "app"}) {
		t.Errorf("projection namespaces = %v, want [admin app]", got)
	}
	if got := projection.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("projection locales = %v, want [en de]", got)
	}
}

// translationMutationAtomicity proves the value/key change and its
// content-revision increments commit atomically on both backends: an injected
// before-commit failure rolls back both.
func translationMutationAtomicity(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "atomic-app")
	fixture.buildStructure(t, application.ID)

	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hooked := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now), domain.WithTxHooks(hooks))

	if _, err := hooked.PutValue(background, application.ID, "dev", "app", "k", "en", "v"); err == nil {
		t.Fatal("PutValue with injected before-commit failure succeeded, want error")
	}
	if got := countTable(t, ctx, "translation_values"); got != 0 {
		t.Errorf("translation_values = %d after rolled-back write, want 0", got)
	}
	if got := countTable(t, ctx, "translation_keys"); got != 0 {
		t.Errorf("translation_keys = %d after rolled-back write, want 0", got)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != 0 {
		t.Errorf("dev content revision = %d after rolled-back write, want 0", got)
	}
	if got := countTable(t, ctx, "translation_namespace_revisions"); got != 0 {
		t.Errorf("translation_namespace_revisions = %d after rolled-back write, want 0", got)
	}
}

// translationListValuesSemantics proves the ListValues read semantics that
// review round 2 (F3, tests M1) found completely untested: ascending ASCII
// sort by key then locale, missing values absent from the list, an
// intentional empty string present in the list, an empty namespace returning
// an empty list, and the sentinel classification for unknown scopes.
func translationListValuesSemantics(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "listvalues-app")
	fixture.buildStructure(t, application.ID)

	seed := []struct{ namespace, key, locale, value string }{
		{"app", "b", "en", "b-en"},
		{"app", "a", "de", "a-de"},
		{"app", "a", "en", ""}, // intentional empty string (DOM-009)
		{"app", "A", "en", "upper"},
		{"app", "b", "de", "b-de"},
	}
	for _, item := range seed {
		if _, err := fixture.translations.PutValue(background, application.ID, "dev", item.namespace, item.key, item.locale, item.value); err != nil {
			t.Fatalf("PutValue %s/%s/%s: %v", item.namespace, item.key, item.locale, err)
		}
	}

	values, err := fixture.translations.ListValues(background, application.ID, "dev", "app")
	if err != nil {
		t.Fatalf("ListValues: %v", err)
	}
	wantOrder := []struct{ key, locale, value string }{
		{"A", "en", "upper"},
		{"a", "de", "a-de"},
		{"a", "en", ""},
		{"b", "de", "b-de"},
		{"b", "en", "b-en"},
	}
	if len(values) != len(wantOrder) {
		t.Fatalf("ListValues returned %d values, want %d", len(values), len(wantOrder))
	}
	for index, want := range wantOrder {
		got := values[index]
		if got.Key != want.key || got.Locale != want.locale || got.Value != want.value {
			t.Errorf("ListValues[%d] = %q/%q/%q, want %q/%q/%q (ASCII key-then-locale order)",
				index, got.Key, got.Locale, got.Value, want.key, want.locale, want.value)
		}
	}
	// Missing values are absent: key A has no de row and none is synthesized.
	for _, value := range values {
		if value.Key == "A" && value.Locale == "de" {
			t.Error("ListValues synthesized a missing de value for key A (DOM-009)")
		}
	}
	// An empty namespace returns an empty list.
	empty, err := fixture.translations.ListValues(background, application.ID, "prod", "app")
	if err != nil {
		t.Fatalf("ListValues empty namespace: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ListValues empty namespace = %d values, want 0", len(empty))
	}
	// Sentinel classification for unknown scopes.
	if _, err := fixture.translations.ListValues(background, "01MISSING000000000000000001", "dev", "app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("ListValues unknown app = %v, want ErrApplicationNotFound", err)
	}
	if _, err := fixture.translations.ListValues(background, application.ID, "ghost", "app"); !errors.Is(err, domain.ErrEnvironmentNotFound) {
		t.Errorf("ListValues unknown env = %v, want ErrEnvironmentNotFound", err)
	}
	if _, err := fixture.translations.ListValues(background, application.ID, "dev", "ghost"); !errors.Is(err, domain.ErrNamespaceNotFound) {
		t.Errorf("ListValues unknown namespace = %v, want ErrNamespaceNotFound", err)
	}
}

// translationBulkUpsertUpdatePath proves the BulkUpsert update-existing-value
// path that review round 2 (F4, tests M2) found never exercised: an existing
// value overwritten with DIFFERENT bytes increments the per-value version by
// exactly one, counts in Changed, and advances the environment and namespace
// content revisions exactly once per atomic batch — alongside inserts and
// identical-byte no-ops in the same batch.
func translationBulkUpsertUpdatePath(t *testing.T, ctx *Context) {
	fixture := newTranslationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "bulkupdate-app")
	fixture.buildStructure(t, application.ID)

	initial := []domain.BulkUpsertItem{
		{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "a-en-v1"},
		{NamespaceSlug: "app", Key: "a", Locale: "de", Value: "a-de-v1"},
		{NamespaceSlug: "admin", Key: "c", Locale: "en", Value: "c-en-v1"},
	}
	if _, err := fixture.translations.BulkUpsert(background, application.ID, "dev", initial); err != nil {
		t.Fatalf("initial BulkUpsert: %v", err)
	}
	envBefore := fixture.contentRevision(t, application.ID, "dev")
	appNsBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "app")
	adminNsBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "admin")

	mixed := []domain.BulkUpsertItem{
		{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "a-en-v2"},   // update
		{NamespaceSlug: "app", Key: "a", Locale: "de", Value: "a-de-v1"},   // no-op
		{NamespaceSlug: "app", Key: "d", Locale: "en", Value: "d-en-v1"},   // insert
		{NamespaceSlug: "admin", Key: "c", Locale: "en", Value: "c-en-v2"}, // update
	}
	result, err := fixture.translations.BulkUpsert(background, application.ID, "dev", mixed)
	if err != nil {
		t.Fatalf("mixed BulkUpsert: %v", err)
	}
	if result.Items != 4 || result.Changed != 3 || result.Unchanged != 1 || result.KeysCreated != 1 {
		t.Errorf("mixed result = %+v, want Items=4 Changed=3 Unchanged=1 KeysCreated=1", result)
	}
	checks := []struct {
		namespace, key, locale, value string
		version                       int64
	}{
		{"app", "a", "en", "a-en-v2", 2},
		{"app", "a", "de", "a-de-v1", 1},
		{"app", "d", "en", "d-en-v1", 1},
		{"admin", "c", "en", "c-en-v2", 2},
	}
	for _, check := range checks {
		stored, present, err := fixture.translations.GetValue(background, application.ID, "dev", check.namespace, check.key, check.locale)
		if err != nil || !present {
			t.Fatalf("GetValue %s/%s/%s = present %t, err %v", check.namespace, check.key, check.locale, present, err)
		}
		if stored.Value != check.value || stored.Version != check.version {
			t.Errorf("GetValue %s/%s/%s = %q at version %d, want %q at version %d",
				check.namespace, check.key, check.locale, stored.Value, stored.Version, check.value, check.version)
		}
	}
	// One atomic batch advanced the environment revision once and each
	// affected namespace revision once (DOM-011).
	if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
		t.Errorf("dev content revision = %d, want %d", got, envBefore+1)
	}
	if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appNsBefore+1 {
		t.Errorf("dev/app namespace revision = %d, want %d", got, appNsBefore+1)
	}
	if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != adminNsBefore+1 {
		t.Errorf("dev/admin namespace revision = %d, want %d", got, adminNsBefore+1)
	}
	// Re-running the identical batch is all no-ops and advances nothing.
	again, err := fixture.translations.BulkUpsert(background, application.ID, "dev", mixed)
	if err != nil {
		t.Fatalf("re-run BulkUpsert: %v", err)
	}
	if again.Changed != 0 || again.Unchanged != 4 || again.KeysCreated != 0 {
		t.Errorf("re-run result = %+v, want Changed=0 Unchanged=4 KeysCreated=0", again)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
		t.Errorf("dev content revision after no-op re-run = %d, want %d", got, envBefore+1)
	}
}
