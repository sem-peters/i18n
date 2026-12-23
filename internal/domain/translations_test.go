package domain

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file proves the P2-006 translation storage semantics (DOM-007,
// DOM-008, DOM-009, DOM-011, DOM-013) on both backends against the real
// production migrations (including migration 0010), following the same
// fixture pattern as the P1-007/P1-008/P1-009 store tests.

// translationFixture bundles the domain stores for one translation test on
// one backend leg.
type translationFixture struct {
	applications *ApplicationStore
	environments *EnvironmentStore
	languages    *LanguageStore
	namespaces   *NamespaceStore
	translations *TranslationStore
	projector    *StructureProjector
	clock        *testutil.ManualClock
}

func newTranslationFixture(t *testing.T, handle *contract.Handle) *translationFixture {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	options := []StoreOption{WithClock(clock.Now), WithIDGenerator(newID)}
	applications := NewApplicationStore(handle.DB, handle.Backend, options...)
	environments := NewEnvironmentStore(handle.DB, handle.Backend, options...)
	languages := NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), options...)
	namespaces := NewNamespaceStore(handle.DB, handle.Backend, options...)
	translations := NewTranslationStore(handle.DB, handle.Backend, options...)
	return &translationFixture{
		applications: applications,
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		translations: translations,
		projector:    NewStructureProjector(environments, languages, namespaces),
		clock:        clock,
	}
}

// createApplication creates an application through the domain store.
func (f *translationFixture) createApplication(t *testing.T, slug string) Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Translation Test Application")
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

// contentRevision reads the environment content revision through the
// translation store.
func (f *translationFixture) contentRevision(t *testing.T, applicationID, environmentSlug string) int64 {
	t.Helper()
	revision, err := f.translations.EnvironmentContentRevision(context.Background(), applicationID, environmentSlug)
	if err != nil {
		t.Fatalf("ContentRevision(%q): %v", environmentSlug, err)
	}
	return revision
}

// namespaceContentRevision reads the per-(environment, namespace) content
// revision through the translation store.
func (f *translationFixture) namespaceContentRevision(t *testing.T, applicationID, environmentSlug, namespaceSlug string) int64 {
	t.Helper()
	revision, err := f.translations.NamespaceContentRevision(context.Background(), applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		t.Fatalf("NamespaceContentRevision(%q/%q): %v", environmentSlug, namespaceSlug, err)
	}
	return revision
}

// TestTranslationKeyGrammar proves the DOM-007 key grammar boundaries as a
// pure function: lengths 1, 2, 254, 255 accepted; 0 and 256 rejected; case
// sensitivity; every allowed punctuation position; and rejection of leading/
// trailing punctuation, whitespace, and non-ASCII characters.
func TestTranslationKeyGrammar(t *testing.T) {
	t.Parallel()
	valid := []string{
		"a",                                  // 1 char minimum
		"Z",                                  // single uppercase
		"0",                                  // single digit
		"ab",                                 // 2 chars
		"aB",                                 // case-sensitive pair
		"hello",                              // plain word
		"hello.world",                        // dot in the middle
		"hello_world",                        // underscore in the middle
		"hello-world",                        // hyphen in the middle
		"a.b_c-d",                            // mixed punctuation
		"a..b",                               // consecutive dots allowed (unlike slugs)
		"a__b",                               // consecutive underscores allowed
		"a--b",                               // consecutive hyphens allowed
		"A9._-z",                             // mixed case and punctuation
		strings.Repeat("a", 254),             // 254 chars
		strings.Repeat("a", 253) + "Z",       // 254 chars ending alphanumeric
		"a" + strings.Repeat(".", 253) + "b", // 255 chars maximum
		strings.Repeat("K", 255),             // 255 chars maximum
	}
	for _, key := range valid {
		if err := ValidateTranslationKey(key); err != nil {
			t.Errorf("ValidateTranslationKey(%q len=%d) = %v, want nil", key, len(key), err)
		}
	}
	invalid := []string{
		"",                                   // empty
		strings.Repeat("a", 256),             // 256 chars, over the maximum
		"a" + strings.Repeat(".", 254) + "b", // 256 chars
		".a",                                 // leading dot
		"_a",                                 // leading underscore
		"-a",                                 // leading hyphen
		"a.",                                 // trailing dot
		"a_",                                 // trailing underscore
		"a-",                                 // trailing hyphen
		".",                                  // single punctuation
		"_",                                  // single underscore
		"-",                                  // single hyphen
		"a b",                                // inner space (no trimming)
		" a",                                 // leading space (no trimming)
		"a ",                                 // trailing space (no trimming)
		"a\tb",                               // tab
		"a\nb",                               // newline
		"café",                               // non-ASCII
		"中文",                                 // non-ASCII
		"a/b",                                // slash
		"a+b",                                // plus
		"a=b",                                // equals
		"a:b",                                // colon
		"a%b",                                // percent
	}
	for _, key := range invalid {
		if err := ValidateTranslationKey(key); !errors.Is(err, ErrInvalidTranslationKey) {
			t.Errorf("ValidateTranslationKey(%q len=%d) = %v, want ErrInvalidTranslationKey", key, len(key), err)
		}
	}
	// Case sensitivity: "Key" and "key" are distinct valid keys.
	if ValidateTranslationKey("Key") != nil || ValidateTranslationKey("key") != nil {
		t.Error("case-variant keys must both be valid")
	}
	if "Key" == "key" {
		t.Error("case-variant keys must be distinct")
	}
}

// TestTranslationValueValidation proves the DOM-008/DOM-013 value validation
// as a pure function: valid UTF-8 up to exactly 1 MiB accepted; invalid UTF-8
// and 1 MiB+1 rejected; the empty string is valid.
func TestTranslationValueValidation(t *testing.T) {
	t.Parallel()
	valid := []string{
		"",                     // empty string is an intentional value (DOM-009)
		"hello",                // plain ASCII
		"  padded  ",           // whitespace preserved
		"line1\nline2",         // LF
		"line1\r\nline2",       // CRLF preserved distinctly
		"# Markdown\n**bold**", // Markdown
		"<p>HTML</p>",          // HTML
		"Hello {{name}}!",      // placeholders
		"%s and {0} and ${x}",  // other placeholder forms
		"unicode: café 中文 🎉",   // multi-byte UTF-8
		"\x00",                 // NUL byte is valid UTF-8
		strings.Repeat("a", MaxTranslationValueBytes),   // exactly 1 MiB
		strings.Repeat("é", MaxTranslationValueBytes/2), // exactly 1 MiB of 2-byte chars
	}
	for _, value := range valid {
		if err := ValidateTranslationValue(value); err != nil {
			t.Errorf("ValidateTranslationValue(len=%d) = %v, want nil", len(value), err)
		}
	}
	// Over the 1 MiB limit by one byte.
	if err := ValidateTranslationValue(strings.Repeat("a", MaxTranslationValueBytes+1)); !errors.Is(err, ErrTranslationValueTooLarge) {
		t.Errorf("1MiB+1 value error = %v, want ErrTranslationValueTooLarge", err)
	}
	// Invalid UTF-8: a lone continuation byte and a truncated multi-byte sequence.
	for _, value := range []string{"\x80", "\xc3\x28", "abc\xff"} {
		if err := ValidateTranslationValue(value); !errors.Is(err, ErrInvalidTranslationValue) {
			t.Errorf("invalid UTF-8 value %q error = %v, want ErrInvalidTranslationValue", value, err)
		}
	}
}

// TestTranslationBulkUpsertBatchValidation proves the DOM-013 bulk limits as a pure
// function: 10,000 values accepted, 10,001 rejected; 32 MiB decoded accepted,
// over rejected; duplicate (namespace, key, locale) identities rejected.
func TestTranslationBulkUpsertBatchValidation(t *testing.T) {
	t.Parallel()
	// Exactly 10,000 tiny items are accepted.
	items := make([]BulkUpsertItem, 0, MaxBulkUpsertValues)
	for index := 0; index < MaxBulkUpsertValues; index++ {
		items = append(items, BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: "v"})
	}
	if err := ValidateBulkUpsertBatch(items); err != nil {
		t.Errorf("10,000-item batch = %v, want nil", err)
	}
	// 10,001 items exceed the count limit.
	over := append(append([]BulkUpsertItem(nil), items...), BulkUpsertItem{NamespaceSlug: "app", Key: "last", Locale: "en", Value: "v"})
	if err := ValidateBulkUpsertBatch(over); !errors.Is(err, ErrBulkUpsertLimitExceeded) {
		t.Errorf("10,001-item batch error = %v, want ErrBulkUpsertLimitExceeded", err)
	}
	// A single value over 1 MiB is rejected inside a batch.
	big := []BulkUpsertItem{{NamespaceSlug: "app", Key: "k", Locale: "en", Value: strings.Repeat("a", MaxTranslationValueBytes+1)}}
	if err := ValidateBulkUpsertBatch(big); !errors.Is(err, ErrTranslationValueTooLarge) {
		t.Errorf("over-1MiB batch item error = %v, want ErrTranslationValueTooLarge", err)
	}
	// Duplicate (namespace, key, locale) identities are rejected.
	dup := []BulkUpsertItem{
		{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "a"},
		{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "b"},
	}
	if err := ValidateBulkUpsertBatch(dup); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate batch error = %v, want ErrInvalidDescriptor", err)
	}
	// The same key in two locales or two namespaces is NOT a duplicate.
	distinct := []BulkUpsertItem{
		{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "a"},
		{NamespaceSlug: "app", Key: "k", Locale: "de", Value: "b"},
		{NamespaceSlug: "admin", Key: "k", Locale: "en", Value: "c"},
	}
	if err := ValidateBulkUpsertBatch(distinct); err != nil {
		t.Errorf("distinct batch = %v, want nil", err)
	}
	// The 32 MiB decoded limit: a batch whose decoded content exceeds 32 MiB
	// is rejected even when the value count is far below 10,000.
	// 33 items of 1 MiB each = 33 MiB > 32 MiB.
	huge := make([]BulkUpsertItem, 0, 33)
	for index := 0; index < 33; index++ {
		huge = append(huge, BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: strings.Repeat("x", MaxTranslationValueBytes)})
	}
	if err := ValidateBulkUpsertBatch(huge); !errors.Is(err, ErrBulkUpsertLimitExceeded) {
		t.Errorf("33MiB batch error = %v, want ErrBulkUpsertLimitExceeded", err)
	}
	// Exactly 32 MiB of decoded content is accepted, and 32 MiB + 1 byte is
	// rejected. Build a batch whose decoded size (the sum of namespace, key,
	// locale, and value byte lengths) lands exactly on the limit: fill with
	// 1 MiB values and let the final item take the remainder.
	exact := make([]BulkUpsertItem, 0, 33)
	total := 0
	for index := 0; total < MaxBulkUpsertDecodedBytes; index++ {
		key := "k" + strconv.Itoa(index)
		overhead := len("app") + len(key) + len("en")
		remaining := MaxBulkUpsertDecodedBytes - total - overhead
		if remaining < 0 {
			break
		}
		valueBytes := remaining
		if valueBytes > MaxTranslationValueBytes {
			valueBytes = MaxTranslationValueBytes
		}
		exact = append(exact, BulkUpsertItem{NamespaceSlug: "app", Key: key, Locale: "en", Value: strings.Repeat("y", valueBytes)})
		total += overhead + valueBytes
	}
	if total != MaxBulkUpsertDecodedBytes {
		t.Fatalf("could not construct an exact-boundary batch: decoded total = %d, want %d", total, MaxBulkUpsertDecodedBytes)
	}
	if err := ValidateBulkUpsertBatch(exact); err != nil {
		t.Errorf("exactly-32MiB batch = %v, want nil", err)
	}
	// One byte over the decoded limit is rejected (the final value stays
	// under the per-value 1 MiB cap, so the decoded limit is what trips).
	overBytes := append([]BulkUpsertItem(nil), exact...)
	last := &overBytes[len(overBytes)-1]
	last.Value = last.Value + "y"
	if err := ValidateBulkUpsertBatch(overBytes); !errors.Is(err, ErrBulkUpsertLimitExceeded) {
		t.Errorf("32MiB+1 batch error = %v, want ErrBulkUpsertLimitExceeded", err)
	}
}

// TestTranslationEnvironmentLocalPresence proves DOM-007 environment-local
// presence on both backends: (namespace, key) is the logical identity across
// environments, presence is environment-specific, and the same key text in
// different namespaces is distinct.
func TestTranslationEnvironmentLocalPresence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "presence-app")
		fixture.buildStructure(t, application.ID)

		// Create the key in dev only.
		firstKey, created, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "hello")
		if err != nil {
			t.Fatalf("PutKey dev: %v", err)
		}
		if !created {
			t.Error("PutKey dev created = false, want true")
		}
		// The same (namespace, key) is absent in prod: presence is
		// environment-specific.
		if _, err := fixture.translations.GetKey(ctx, application.ID, "prod", "app", "hello"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("GetKey prod = %v, want ErrTranslationKeyNotFound", err)
		}
		// The same key text in a different namespace is a distinct identity.
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "admin", "hello"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("GetKey admin = %v, want ErrTranslationKeyNotFound", err)
		}
		// Re-putting the same key is an actual-change no-op.
		again, createdAgain, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "hello")
		if err != nil {
			t.Fatalf("PutKey again: %v", err)
		}
		if createdAgain {
			t.Error("PutKey again created = true, want false (no-op)")
		}
		if !again.CreatedAt.Equal(firstKey.CreatedAt) {
			t.Errorf("no-op PutKey changed CreatedAt: %v -> %v", firstKey.CreatedAt, again.CreatedAt)
		}
		// Case-sensitive keys are distinct presences.
		if _, _, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "Hello"); err != nil {
			t.Fatalf("PutKey Hello: %v", err)
		}
		keys, err := fixture.translations.ListKeys(ctx, application.ID, "dev", "app")
		if err != nil {
			t.Fatalf("ListKeys: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("ListKeys = %d keys, want 2 (hello, Hello)", len(keys))
		}
		// ASCII order: uppercase before lowercase.
		if keys[0].Key != "Hello" || keys[1].Key != "hello" {
			t.Errorf("ListKeys order = %q, %q, want Hello, hello (ASCII)", keys[0].Key, keys[1].Key)
		}
	})
}

// TestTranslationExactValues proves DOM-008 byte-exact value round trips on
// both backends: empty text, newlines, CRLF vs LF, Markdown, HTML,
// placeholders, Unicode, and leading/trailing whitespace are preserved
// exactly, with no trimming, case folding, normalization, or line-ending
// conversion.
func TestTranslationExactValues(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "exact-app")
		fixture.buildStructure(t, application.ID)

		values := map[string]string{
			"empty":       "",
			"lf":          "line1\nline2",
			"crlf":        "line1\r\nline2",
			"markdown":    "# Title\n\n**bold** and _italic_",
			"html":        "<p class=\"x\">Hello &amp; goodbye</p>",
			"placeholder": "Hello {{user.name}}, you have {0} messages and %s left",
			"unicode":     "café naïve 中文 🎉 Ελληνικά",
			"padded":      "  leading and trailing  ",
			"case":        "MiXeD CaSe",
			"tabs":        "a\tb\t\tc",
			"trailingNL":  "end\n",
		}
		for key, value := range values {
			if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", key, "en", value); err != nil {
				t.Fatalf("PutValue %q: %v", key, err)
			}
		}
		for key, want := range values {
			got, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", key, "en")
			if err != nil {
				t.Fatalf("GetValue %q: %v", key, err)
			}
			if !present {
				t.Errorf("GetValue %q present = false, want true", key)
				continue
			}
			if got.Value != want {
				t.Errorf("GetValue %q = %q, want exact %q", key, got.Value, want)
			}
		}
		// CRLF and LF are distinct stored values (no line-ending conversion).
		lf, _, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "lf", "en")
		crlf, _, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "crlf", "en")
		if lf.Value == crlf.Value {
			t.Error("LF and CRLF values must remain distinct")
		}
		// Invalid UTF-8 is rejected at the store boundary and writes nothing.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "bad", "en", "\xff\xfe"); !errors.Is(err, ErrInvalidTranslationValue) {
			t.Errorf("PutValue invalid UTF-8 error = %v, want ErrInvalidTranslationValue", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "bad", "en"); err != nil || present {
			t.Errorf("GetValue bad = present %t, err %v; want present=false, nil (rejected write stored nothing)", present, err)
		}
	})
}

// TestTranslationMissingVsEmpty proves DOM-009 on both backends: missing (no
// value supplied) is distinct from an intentional empty string, deleting a
// value transitions it to missing while key presence remains, and no read
// falls back to another locale or environment.
func TestTranslationMissingVsEmpty(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "missing-app")
		fixture.buildStructure(t, application.ID)

		// An intentionally empty value is present.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", ""); err != nil {
			t.Fatalf("PutValue empty: %v", err)
		}
		empty, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present || empty.Value != "" {
			t.Errorf("GetValue empty = %+v, present %t, err %v; want present empty string", empty, present, err)
		}
		// The same key's de value is missing (never supplied): distinct from empty.
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "de"); err != nil || present {
			t.Errorf("GetValue de = present %t, err %v; want missing (present=false)", present, err)
		}
		// No fallback: the missing dev/de value does not read the present
		// dev/en empty value, and a value written in prod does not leak into dev.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "prod", "app", "k", "de", "prod-de"); err != nil {
			t.Fatalf("PutValue prod de: %v", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "de"); err != nil || present {
			t.Errorf("GetValue dev/de after prod write = present %t, err %v; want still missing (no cross-environment fallback)", present, err)
		}
		// A key present with all values missing is still present (DOM-007 /
		// DFF-007 all-null presence): create presence only, read values missing.
		if _, _, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "allmissing"); err != nil {
			t.Fatalf("PutKey allmissing: %v", err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "allmissing"); err != nil {
			t.Errorf("GetKey allmissing = %v, want present", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "allmissing", "en"); err != nil || present {
			t.Errorf("GetValue allmissing/en = present %t, err %v; want missing", present, err)
		}
		// Deleting the empty value transitions it to missing; presence remains.
		removed, err := fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !removed {
			t.Errorf("DeleteValue = removed %t, err %v; want true, nil", removed, err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en"); err != nil || present {
			t.Errorf("GetValue after delete = present %t, err %v; want missing", present, err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Errorf("GetKey after value delete = %v, want presence remains", err)
		}
		// Deleting an already-missing value is an actual-change no-op.
		removedAgain, err := fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || removedAgain {
			t.Errorf("DeleteValue again = removed %t, err %v; want false, nil (no-op)", removedAgain, err)
		}
	})
}

// TestTranslationValueVersions proves DOM-011 per-value versions on both
// backends: a new value starts at version 1, each actual change increments it
// by exactly one, an identical-bytes write is a no-op, and the
// compare-and-swap form detects stale base versions while independent values
// commit independently.
func TestTranslationValueVersions(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "versions-app")
		fixture.buildStructure(t, application.ID)

		first, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1")
		if err != nil {
			t.Fatalf("PutValue v1: %v", err)
		}
		if first.Version != 1 {
			t.Errorf("first Version = %d, want 1", first.Version)
		}
		// An identical-bytes write is an actual-change no-op.
		fixture.clock.Advance(time.Millisecond)
		noop, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1")
		if err != nil {
			t.Fatalf("PutValue noop: %v", err)
		}
		if noop.Version != 1 {
			t.Errorf("no-op Version = %d, want 1 (unchanged)", noop.Version)
		}
		if !noop.UpdatedAt.Equal(first.UpdatedAt) {
			t.Errorf("no-op UpdatedAt moved: %v -> %v", first.UpdatedAt, noop.UpdatedAt)
		}
		// An actual change increments the version by exactly one.
		second, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v2")
		if err != nil {
			t.Fatalf("PutValue v2: %v", err)
		}
		if second.Version != 2 {
			t.Errorf("second Version = %d, want 2", second.Version)
		}
		if second.CreatedAt != first.CreatedAt {
			t.Errorf("update changed CreatedAt: %v -> %v", first.CreatedAt, second.CreatedAt)
		}
		// Compare-and-swap with the current base version succeeds.
		third, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "k", "en", 2, "v3")
		if err != nil {
			t.Fatalf("CompareAndPutValue base=2: %v", err)
		}
		if third.Version != 3 {
			t.Errorf("third Version = %d, want 3", third.Version)
		}
		// A stale base version conflicts and writes nothing.
		if _, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "k", "en", 2, "stale"); !errors.Is(err, ErrValueVersionConflict) {
			t.Errorf("stale CompareAndPutValue error = %v, want ErrValueVersionConflict", err)
		}
		current, _, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if current.Value != "v3" || current.Version != 3 {
			t.Errorf("after conflict value = %+v, want v3 at version 3 (conflict wrote nothing)", current)
		}
		// A non-zero base version against a missing value conflicts.
		if _, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "fresh", "en", 5, "x"); !errors.Is(err, ErrValueVersionConflict) {
			t.Errorf("CompareAndPutValue missing with base=5 error = %v, want ErrValueVersionConflict", err)
		}
		// Base version 0 creates a missing value.
		created, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "fresh", "en", 0, "x")
		if err != nil {
			t.Fatalf("CompareAndPutValue base=0 on missing: %v", err)
		}
		if created.Version != 1 {
			t.Errorf("created Version = %d, want 1", created.Version)
		}
		// Independent values carry independent versions.
		other, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "de", "de1")
		if err != nil {
			t.Fatalf("PutValue de: %v", err)
		}
		if other.Version != 1 {
			t.Errorf("independent de Version = %d, want 1", other.Version)
		}
	})
}

// TestTranslationScopeRevisions proves DOM-011 scope revisions on both
// backends: content changes advance the environment content revision and the
// affected namespace content revision once per operation; value and key
// writes never touch the application structure revision; no-op writes advance
// nothing; independent environments and namespaces are independent.
func TestTranslationScopeRevisions(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "revisions-app")
		fixture.buildStructure(t, application.ID)
		// buildStructure: 2 languages + 2 namespaces + 2 environments = 6
		// structure-revision increments over the initial revision.
		structureBefore := fixture.structureRevision(t, application.ID)
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 0 {
			t.Errorf("fresh dev content revision = %d, want 0", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 0 {
			t.Errorf("fresh dev/app namespace content revision = %d, want 0 (no shell row)", got)
		}

		// First value write advances dev and dev/app once each.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
			t.Errorf("dev content revision = %d, want 1", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 1 {
			t.Errorf("dev/app namespace content revision = %d, want 1", got)
		}
		// prod and dev/admin are untouched (environment- and namespace-local).
		if got := fixture.contentRevision(t, application.ID, "prod"); got != 0 {
			t.Errorf("prod content revision = %d, want 0", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != 0 {
			t.Errorf("dev/admin namespace content revision = %d, want 0", got)
		}
		// Value writes never touch the structure revision (DOM-011).
		if got := fixture.structureRevision(t, application.ID); got != structureBefore {
			t.Errorf("structure revision = %d after value write, want %d (unchanged)", got, structureBefore)
		}

		// A no-op write advances nothing.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
			t.Fatalf("PutValue noop: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
			t.Errorf("dev content revision after no-op = %d, want 1", got)
		}

		// An actual change advances again, once per operation.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v2"); err != nil {
			t.Fatalf("PutValue v2: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 2 {
			t.Errorf("dev content revision = %d, want 2", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 2 {
			t.Errorf("dev/app namespace content revision = %d, want 2", got)
		}

		// A write in another namespace of the same environment advances the
		// environment revision and that namespace's revision only.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "admin", "k", "en", "a1"); err != nil {
			t.Fatalf("PutValue admin: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 3 {
			t.Errorf("dev content revision = %d, want 3", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != 1 {
			t.Errorf("dev/admin namespace content revision = %d, want 1", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 2 {
			t.Errorf("dev/app namespace content revision = %d, want 2 (untouched)", got)
		}

		// Key presence creation is content: it advances the revisions once.
		if _, _, err := fixture.translations.PutKey(ctx, application.ID, "prod", "app", "pk"); err != nil {
			t.Fatalf("PutKey prod: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "prod"); got != 1 {
			t.Errorf("prod content revision after PutKey = %d, want 1", got)
		}
		// A no-op PutKey advances nothing.
		if _, _, err := fixture.translations.PutKey(ctx, application.ID, "prod", "app", "pk"); err != nil {
			t.Fatalf("PutKey noop: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "prod"); got != 1 {
			t.Errorf("prod content revision after no-op PutKey = %d, want 1", got)
		}
		if got := fixture.structureRevision(t, application.ID); got != structureBefore {
			t.Errorf("structure revision = %d after key writes, want %d (unchanged)", got, structureBefore)
		}
	})
}

// TestTranslationKeyDeletion proves the DOM-010 storage effect of
// environment-local key deletion on both backends: presence and all its
// values are removed with their revision effects, and a missing key writes
// nothing.
func TestTranslationKeyDeletion(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "keydelete-app")
		fixture.buildStructure(t, application.ID)

		for _, locale := range []string{"en", "de"} {
			if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", locale, "v-"+locale); err != nil {
				t.Fatalf("PutValue %s: %v", locale, err)
			}
		}
		before := fixture.contentRevision(t, application.ID, "dev")
		if err := fixture.translations.DeleteKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Fatalf("DeleteKey: %v", err)
		}
		// Presence and values are gone.
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("GetKey after DeleteKey = %v, want ErrTranslationKeyNotFound", err)
		}
		for _, locale := range []string{"en", "de"} {
			if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", locale); err != nil || present {
				t.Errorf("GetValue %s after DeleteKey = present %t, err %v; want missing", locale, present, err)
			}
		}
		if got := countRows(t, handle, "translation_values"); got != 0 {
			t.Errorf("translation_values = %d rows after DeleteKey, want 0", got)
		}
		// The removal advanced the revisions exactly once.
		if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
			t.Errorf("dev content revision = %d after DeleteKey, want %d", got, before+1)
		}
		// A missing key writes nothing, including no revision increment.
		if err := fixture.translations.DeleteKey(ctx, application.ID, "dev", "app", "k"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("DeleteKey missing = %v, want ErrTranslationKeyNotFound", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != before+1 {
			t.Errorf("dev content revision after missing DeleteKey = %d, want %d (unchanged)", got, before+1)
		}
		// Deletion is environment-local: the same key in prod is untouched.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "prod", "app", "k", "en", "prod"); err != nil {
			t.Fatalf("PutValue prod: %v", err)
		}
		if err := fixture.translations.DeleteKey(ctx, application.ID, "dev", "app", "other"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("DeleteKey other = %v, want ErrTranslationKeyNotFound", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "prod", "app", "k", "en"); err != nil || !present {
			t.Errorf("prod value after dev deletions = present %t, err %v; want present (environment-local)", present, err)
		}
	})
}

// TestTranslationBulkUpsert proves the DOM-013 atomic bulk upsert on both
// backends: all items commit or none do, per-value versions follow the
// actual-change rule, omitted keys are never deleted, key creation happens
// only in existing namespaces, and the revision effects are per operation.
func TestTranslationBulkUpsert(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "bulk-app")
		fixture.buildStructure(t, application.ID)

		items := []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "1"},
			{NamespaceSlug: "app", Key: "a", Locale: "de", Value: "2"},
			{NamespaceSlug: "app", Key: "b", Locale: "en", Value: ""},
			{NamespaceSlug: "admin", Key: "a", Locale: "en", Value: "3"},
		}
		result, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", items)
		if err != nil {
			t.Fatalf("BulkUpsert: %v", err)
		}
		if result.Items != 4 || result.Changed != 4 || result.Unchanged != 0 || result.KeysCreated != 3 {
			t.Errorf("BulkUpsert result = %+v, want Items=4 Changed=4 Unchanged=0 KeysCreated=3", result)
		}
		// One atomic operation advances the environment revision once and each
		// affected namespace once.
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
			t.Errorf("dev content revision = %d, want 1 (one atomic operation)", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != 1 {
			t.Errorf("dev/app namespace revision = %d, want 1", got)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != 1 {
			t.Errorf("dev/admin namespace revision = %d, want 1", got)
		}
		// Re-running the identical batch is all no-ops and advances nothing.
		result2, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", items)
		if err != nil {
			t.Fatalf("BulkUpsert re-run: %v", err)
		}
		if result2.Changed != 0 || result2.Unchanged != 4 || result2.KeysCreated != 0 {
			t.Errorf("re-run result = %+v, want Changed=0 Unchanged=4 KeysCreated=0", result2)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
			t.Errorf("dev content revision after no-op re-run = %d, want 1", got)
		}
		// Omitted keys are never deleted: a batch that omits "a" keeps it.
		if _, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", []BulkUpsertItem{{NamespaceSlug: "app", Key: "c", Locale: "en", Value: "9"}}); err != nil {
			t.Fatalf("BulkUpsert omission: %v", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "a", "en"); err != nil || !present {
			t.Errorf("omitted key a = present %t, err %v; want present (omission never deletes)", present, err)
		}
		// A batch targeting a missing namespace rolls back entirely.
		before := fixture.contentRevision(t, application.ID, "dev")
		_, err = fixture.translations.BulkUpsert(ctx, application.ID, "dev", []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "new1", Locale: "en", Value: "x"},
			{NamespaceSlug: "ghost", Key: "new2", Locale: "en", Value: "y"},
		})
		if !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("BulkUpsert missing namespace error = %v, want ErrNamespaceNotFound", err)
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "new1", "en"); err != nil || present {
			t.Errorf("rolled-back item new1 = present %t, err %v; want missing (atomic rollback)", present, err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != before {
			t.Errorf("dev content revision after rolled-back batch = %d, want %d", got, before)
		}
		// A batch targeting a missing locale rolls back entirely.
		_, err = fixture.translations.BulkUpsert(ctx, application.ID, "dev", []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "new3", Locale: "fr", Value: "x"},
		})
		if !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("BulkUpsert missing locale error = %v, want ErrLanguageNotFound", err)
		}
		// The count limit is enforced at the store boundary.
		over := make([]BulkUpsertItem, 0, MaxBulkUpsertValues+1)
		for index := 0; index <= MaxBulkUpsertValues; index++ {
			over = append(over, BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: "v"})
		}
		if _, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", over); !errors.Is(err, ErrBulkUpsertLimitExceeded) {
			t.Errorf("BulkUpsert over-limit error = %v, want ErrBulkUpsertLimitExceeded", err)
		}
	})
}

// TestTranslationScopedDeletionEffects proves the single-environment scoped
// storage removal primitives that later cascade orchestration composes
// (DOM-010 storage effects): DeleteNamespaceContent and DeleteLocaleValues
// remove exactly their scope with correct revision effects and leave other
// environments and namespaces untouched.
func TestTranslationScopedDeletionEffects(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "scoped-app")
		fixture.buildStructure(t, application.ID)

		// dev/app: k(en,de); dev/admin: k(en); prod/app: k(en).
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "dev-app-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "de", "dev-app-de"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "admin", "k", "en", "dev-admin-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "prod", "app", "k", "en", "prod-app-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}

		// DeleteLocaleValues removes only the locale's values in ONE
		// environment, across namespaces, keeping key presence.
		devBefore := fixture.contentRevision(t, application.ID, "dev")
		removed, err := fixture.translations.DeleteLocaleValues(ctx, application.ID, "dev", "de")
		if err != nil {
			t.Fatalf("DeleteLocaleValues de: %v", err)
		}
		if removed != 1 {
			t.Errorf("DeleteLocaleValues de removed = %d, want 1", removed)
		}
		if _, present, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "de"); present {
			t.Error("dev/app de value still present after DeleteLocaleValues")
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Error("key presence removed by DeleteLocaleValues; want it kept")
		}
		if _, present, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en"); !present {
			t.Error("dev/app en value removed by DeleteLocaleValues de; want kept")
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != devBefore+1 {
			t.Errorf("dev content revision = %d, want %d (one operation)", got, devBefore+1)
		}
		// A locale with no values is a no-op.
		removed, err = fixture.translations.DeleteLocaleValues(ctx, application.ID, "dev", "de")
		if err != nil || removed != 0 {
			t.Errorf("DeleteLocaleValues de again = %d, %v; want 0, nil (no-op)", removed, err)
		}

		// DeleteNamespaceContent removes all keys+values of one namespace in
		// one environment only.
		removed, err = fixture.translations.DeleteNamespaceContent(ctx, application.ID, "dev", "app")
		if err != nil {
			t.Fatalf("DeleteNamespaceContent: %v", err)
		}
		if removed != 1 {
			t.Errorf("DeleteNamespaceContent removed = %d keys, want 1", removed)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("dev/app key after DeleteNamespaceContent = %v, want ErrTranslationKeyNotFound", err)
		}
		// dev/admin and prod/app are untouched.
		if _, present, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "admin", "k", "en"); !present {
			t.Error("dev/admin value removed by DeleteNamespaceContent(app); want kept")
		}
		if _, present, _ := fixture.translations.GetValue(ctx, application.ID, "prod", "app", "k", "en"); !present {
			t.Error("prod/app value removed by DeleteNamespaceContent(dev); want kept (environment-local)")
		}
		// An empty namespace is a no-op.
		removed, err = fixture.translations.DeleteNamespaceContent(ctx, application.ID, "dev", "app")
		if err != nil || removed != 0 {
			t.Errorf("DeleteNamespaceContent again = %d, %v; want 0, nil (no-op)", removed, err)
		}
	})
}

// TestTranslationStructureCascade proves the production DDL ON DELETE CASCADE
// storage effects (DOM-010) on both backends: deleting an environment,
// namespace, language, or application row removes the dependent translation
// rows. These are the storage effects later deletion acceptance relies on;
// the cascade orchestration itself is P7-006 scope.
func TestTranslationStructureCascade(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "cascade-app")
		fixture.buildStructure(t, application.ID)

		// Seed values across environments, namespaces, and locales.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "dev-app-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "de", "dev-app-de"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "prod", "app", "k", "en", "prod-app-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "admin", "k", "en", "dev-admin-en"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}

		// Language deletion cascades values of that locale across every
		// environment but keeps key presence (presence is locale-independent).
		if err := fixture.languages.Remove(ctx, application.ID, "de"); err != nil {
			t.Fatalf("Remove language de: %v", err)
		}
		if _, present, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en"); !present {
			t.Error("en value removed by language deletion; want kept")
		}
		if got := countRows(t, handle, "translation_values"); got != 3 {
			t.Errorf("translation_values = %d after language deletion, want 3 (only de removed)", got)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Error("key presence removed by language deletion; want kept")
		}

		// Namespace deletion cascades its keys and values across every
		// environment.
		if err := fixture.namespaces.Remove(ctx, application.ID, "admin"); err != nil {
			t.Fatalf("Remove namespace admin: %v", err)
		}
		if got := countRows(t, handle, "translation_keys"); got != 2 {
			t.Errorf("translation_keys = %d after namespace deletion, want 2 (dev/app, prod/app)", got)
		}

		// Environment deletion cascades that environment's keys and values.
		if err := fixture.environments.Remove(ctx, application.ID, "prod"); err != nil {
			t.Fatalf("Remove environment prod: %v", err)
		}
		if got := countRows(t, handle, "translation_keys"); got != 1 {
			t.Errorf("translation_keys = %d after environment deletion, want 1 (dev/app)", got)
		}
		if got := countRows(t, handle, "translation_values"); got != 1 {
			t.Errorf("translation_values = %d after environment deletion, want 1 (dev/app/en)", got)
		}
		if got := countRows(t, handle, "translation_namespace_revisions"); got != 1 {
			t.Errorf("translation_namespace_revisions = %d after environment deletion, want 1 (dev/app)", got)
		}
	})
}

// TestTranslationApplicationCascade proves application deletion cascades to
// every translation row on both backends (DOM-010 storage effect).
func TestTranslationApplicationCascade(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "appcascade-app")
		fixture.buildStructure(t, application.ID)
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if got := countRows(t, handle, "translation_keys"); got != 1 {
			t.Fatalf("translation_keys = %d before application delete, want 1", got)
		}
		// Delete the application row directly; the production DDL cascades.
		// The placeholder is rebound to the backend's native style.
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind("DELETE FROM applications WHERE id = ?"), application.ID); err != nil {
			t.Fatalf("delete application row: %v", err)
		}
		for _, table := range []string{"translation_keys", "translation_values", "translation_namespace_revisions"} {
			if got := countRows(t, handle, table); got != 0 {
				t.Errorf("%s = %d rows after application deletion, want 0 (cascade)", table, got)
			}
		}
	})
}

// TestTranslationCrossApplicationIsolation proves translation rows and
// revision effects are application-scoped on both backends (DOM-007,
// DOM-011): identical slugs and keys in two applications are independent.
func TestTranslationCrossApplicationIsolation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		first := fixture.createApplication(t, "first-app")
		second := fixture.createApplication(t, "second-app")
		fixture.buildStructure(t, first.ID)
		fixture.buildStructure(t, second.ID)

		if _, err := fixture.translations.PutValue(ctx, first.ID, "dev", "app", "k", "en", "first"); err != nil {
			t.Fatalf("PutValue first: %v", err)
		}
		// The same key in the second application is missing (isolation).
		if _, present, err := fixture.translations.GetValue(ctx, second.ID, "dev", "app", "k", "en"); err != nil || present {
			t.Errorf("second app value = present %t, err %v; want missing (cross-application isolation)", present, err)
		}
		if got := fixture.contentRevision(t, second.ID, "dev"); got != 0 {
			t.Errorf("second app dev content revision = %d, want 0 (isolation)", got)
		}
		if got := fixture.contentRevision(t, first.ID, "dev"); got != 1 {
			t.Errorf("first app dev content revision = %d, want 1", got)
		}
	})
}

// TestTranslationProjectionIntegration proves the P2-006 storage wires into
// the P1-009 virtual-only projection on both backends: real stored keys flow
// through ListEnvironmentKeyInputs into StructureProjector.Project, and
// SynthesizeCells still synthesizes missing cells at read time (never stored,
// never as empty strings).
func TestTranslationProjectionIntegration(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "projection-app")
		fixture.buildStructure(t, application.ID)

		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "hello", "en", "Hello"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "admin", "invoice.title", "de", "Rechnung"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}

		keys, err := fixture.translations.ListEnvironmentKeyInputs(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("ListEnvironmentKeyInputs: %v", err)
		}
		if keys.Len() != 2 {
			t.Fatalf("ListEnvironmentKeyInputs Len = %d, want 2", keys.Len())
		}
		projection, err := fixture.projector.Project(ctx, application.ID, "dev", keys)
		if err != nil {
			t.Fatalf("Project: %v", err)
		}
		cells := SynthesizeCells(projection)
		// 2 keys x 2 locales (en, de) = 4 cells, all synthesized missing at
		// read time (the projection carries identity and state, never values).
		if len(cells) != 4 {
			t.Fatalf("SynthesizeCells = %d cells, want 4", len(cells))
		}
		for _, cell := range cells {
			if cell.State != CellMissing {
				t.Errorf("cell %+v state = %v, want CellMissing (synthesized at read time)", cell, cell.State)
			}
		}
		// The projection's declared sets are the application's real structure.
		if got := projection.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"admin", "app"}) {
			t.Errorf("projection namespaces = %v, want [admin app] (ASCII)", got)
		}
		if got := projection.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de"}) {
			t.Errorf("projection locales = %v, want [en de]", got)
		}
		// An empty environment projects zero keys and zero cells.
		emptyKeys, err := fixture.translations.ListEnvironmentKeyInputs(ctx, application.ID, "prod")
		if err != nil {
			t.Fatalf("ListEnvironmentKeyInputs prod: %v", err)
		}
		if emptyKeys.Len() != 0 {
			t.Errorf("prod keys = %d, want 0", emptyKeys.Len())
		}
	})
}

// TestTranslationMutationAtomicity proves the value/key change and its
// content-revision increments commit atomically on both backends: an injected
// before-commit failure rolls back both.
func TestTranslationMutationAtomicity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "atomic-app")
		fixture.buildStructure(t, application.ID)

		hooks := &failBeforeCommitHooks{err: errors.New("injected before-commit failure")}
		hooked := NewTranslationStore(handle.DB, handle.Backend, WithClock(fixture.clock.Now), WithTxHooks(hooks))

		if _, err := hooked.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v"); err == nil {
			t.Fatal("PutValue with injected before-commit failure succeeded, want error")
		}
		if got := countRows(t, handle, "translation_values"); got != 0 {
			t.Errorf("translation_values = %d after rolled-back write, want 0", got)
		}
		if got := countRows(t, handle, "translation_keys"); got != 0 {
			t.Errorf("translation_keys = %d after rolled-back write, want 0", got)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 0 {
			t.Errorf("dev content revision = %d after rolled-back write, want 0", got)
		}
		if got := countRows(t, handle, "translation_namespace_revisions"); got != 0 {
			t.Errorf("translation_namespace_revisions = %d after rolled-back write, want 0", got)
		}

		// BulkUpsert rolls back entirely too.
		if _, err := hooked.BulkUpsert(ctx, application.ID, "dev", []BulkUpsertItem{{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "v"}}); err == nil {
			t.Fatal("BulkUpsert with injected before-commit failure succeeded, want error")
		}
		if got := countRows(t, handle, "translation_values"); got != 0 {
			t.Errorf("translation_values = %d after rolled-back bulk, want 0", got)
		}
	})
}

// TestTranslationUnknownScopeSentinels proves the sentinel classification on
// both backends: unknown application, environment, namespace, and locale are
// distinguished on the write and read paths.
func TestTranslationUnknownScopeSentinels(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "sentinel-app")
		fixture.buildStructure(t, application.ID)
		const missingApp = "01MISSING000000000000000001"

		if _, err := fixture.translations.PutValue(ctx, missingApp, "dev", "app", "k", "en", "v"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("PutValue unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "ghost", "app", "k", "en", "v"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("PutValue unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "ghost", "k", "en", "v"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("PutValue unknown namespace = %v, want ErrNamespaceNotFound", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "fr", "v"); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("PutValue unknown locale = %v, want ErrLanguageNotFound", err)
		}
		if _, _, err := fixture.translations.GetValue(ctx, missingApp, "dev", "app", "k", "en"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("GetValue unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, _, err := fixture.translations.GetValue(ctx, application.ID, "ghost", "app", "k", "en"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("GetValue unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "bad key!", "en", "v"); !errors.Is(err, ErrInvalidTranslationKey) {
			t.Errorf("PutValue invalid key = %v, want ErrInvalidTranslationKey", err)
		}
	})
}
