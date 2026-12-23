package domain

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestApplicationIdentityDescriptor covers the pure application identity
// descriptor.
func TestApplicationIdentityDescriptor(t *testing.T) {
	t.Parallel()
	identity, err := NewApplicationIdentity("01JZZZ000000000000000000001", "my-app", "My App")
	if err != nil {
		t.Fatalf("NewApplicationIdentity: %v", err)
	}
	if identity.ID != "01JZZZ000000000000000000001" || identity.Slug != "my-app" || identity.DisplayName != "My App" {
		t.Errorf("identity = %+v", identity)
	}
	if _, err := NewApplicationIdentity("", "my-app", "My App"); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("empty ID error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewApplicationIdentity("01JZZZ000000000000000000001", "MyApp", "My App"); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := NewApplicationIdentity("01JZZZ000000000000000000001", "my-app", ""); !errors.Is(err, ErrInvalidDisplayName) {
		t.Errorf("empty display name error = %v, want ErrInvalidDisplayName", err)
	}
}

// TestValidateLocale covers the ADR-0007 grammar: valid examples, invalid
// examples, canonical case, duplicate variants, and private-use forms.
func TestValidateLocale(t *testing.T) {
	t.Parallel()
	valid := []string{
		"en", "fil", "pt-BR", "es-419", "zh-Hant", "sr-Latn", "de-CH-1901",
		"en-x-acme", "x-acme", // ADR-0007 valid examples
		"de", "fr", "ja", "ko", "zh-CN",
		"aa",                   // minimum length 2
		"en-1234",              // digit-led variant subtag (DIGIT 3LOWERALNUM)
		"de-CH-1901-x-private", // core tag plus private-use sequence
		"en-x" + strings.Repeat("-aaaaaaaa", 9) + strings.Repeat("-a", 5), // exactly 95 bytes
	}
	for _, locale := range valid {
		if err := ValidateLocale(locale); err != nil {
			t.Errorf("ValidateLocale(%q) = %v, want nil (len %d)", locale, err, len(locale))
		}
	}

	invalid := []string{
		"EN", "en_us", "und", "en-U-latn", "en-u-ca-gregory", "en-abcde-abcde", "x-", // ADR-0007 invalid examples
		"", "e", "english", "en-", "-en", "en--US", "EN-us", "en-us",
		"x", "en-x-", "en-x", "a-b", "en-YYYY", "en-12",
		"en-abcde-abcde",  // duplicate variant
		"de-CH-1901-1901", // duplicate variant
		"en u", "en\tUS", "café", "日本語",
		strings.Repeat("a", 96),                         // over the 95-byte maximum
		"x-" + strings.Repeat("a", 94),                  // 96 bytes total
		"en-x" + strings.Repeat("-aaaaaaaa", 10) + "-a", // 96 bytes, grammar-valid but over the length cap
	}
	for _, locale := range invalid {
		if err := ValidateLocale(locale); !errors.Is(err, ErrInvalidLocale) {
			t.Errorf("ValidateLocale(%q) = %v, want ErrInvalidLocale", locale, err)
		}
	}
}

// TestValidateLocaleBoundaries pins the ADR-0007 length boundaries 2, 95, 96.
func TestValidateLocaleBoundaries(t *testing.T) {
	t.Parallel()
	// 95 bytes: "en-x" plus private-use subtags of at most 8 characters each.
	at95 := "en-x" + strings.Repeat("-aaaaaaaa", 9) + strings.Repeat("-a", 5)
	if len(at95) != 95 {
		t.Fatalf("test fixture at95 has length %d, want 95", len(at95))
	}
	if err := ValidateLocale(at95); err != nil {
		t.Errorf("ValidateLocale(95 bytes) = %v, want nil", err)
	}
	// 96 bytes: grammar-valid but over the length cap.
	over96 := "en-x" + strings.Repeat("-aaaaaaaa", 10) + "-a"
	if len(over96) != 96 {
		t.Fatalf("test fixture over96 has length %d, want 96", len(over96))
	}
	if err := ValidateLocale(over96); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("ValidateLocale(96 bytes) = %v, want ErrInvalidLocale", err)
	}
	if err := ValidateLocale("en"); err != nil {
		t.Errorf("ValidateLocale(2 bytes) = %v, want nil", err)
	}
	if err := ValidateLocale("e"); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("ValidateLocale(1 byte) = %v, want ErrInvalidLocale", err)
	}
}

// TestOrderedLocalesDescriptor covers the ordered locales descriptor: order
// preservation, default source, duplicate rejection, and copy semantics.
func TestOrderedLocalesDescriptor(t *testing.T) {
	t.Parallel()
	locales, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	if got := locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR"}) {
		t.Errorf("Locales() = %v, want [en de pt-BR] (order preserved)", got)
	}
	if locales.DefaultSource() != "en" {
		t.Errorf("DefaultSource() = %q, want en", locales.DefaultSource())
	}
	if locales.Len() != 3 {
		t.Errorf("Len() = %d, want 3", locales.Len())
	}
	if position, ok := locales.Position("de"); !ok || position != 1 {
		t.Errorf("Position(de) = %d, %t, want 1, true", position, ok)
	}
	if _, ok := locales.Position("fr"); ok {
		t.Error("Position(fr) = true, want false")
	}

	// The descriptor copies its input and its output: mutation on either side
	// cannot change the descriptor.
	input := []string{"en", "de"}
	copied, err := NewOrderedLocales(input, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	input[0] = "fr"
	if got := copied.Locales(); got[0] != "en" {
		t.Errorf("descriptor changed through input slice mutation: %v", got)
	}
	output := copied.Locales()
	output[0] = "fr"
	if got := copied.Locales(); got[0] != "en" {
		t.Errorf("descriptor changed through output slice mutation: %v", got)
	}

	if _, err := NewOrderedLocales(nil, "en"); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("empty list error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewOrderedLocales([]string{"en", "en"}, "en"); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate locale error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewOrderedLocales([]string{"en", "de"}, "fr"); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("default source outside list error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewOrderedLocales([]string{"en", "EN"}, "en"); !errors.Is(err, ErrInvalidLocale) {
		t.Errorf("invalid locale error = %v, want ErrInvalidLocale", err)
	}
}

// TestNamespaceSlugsDescriptor covers the ASCII-sorted namespace slug
// descriptor: sorting, uniqueness, and copy semantics.
func TestNamespaceSlugsDescriptor(t *testing.T) {
	t.Parallel()
	slugs, err := NewNamespaceSlugs([]string{"billing", "app", "a1", "a-1", "aa"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	// ASCII byte order: '-'(0x2d) < '1'(0x31) < 'a'(0x61) < 'b'(0x62).
	want := []string{"a-1", "a1", "aa", "app", "billing"}
	if got := slugs.Slugs(); !reflect.DeepEqual(got, want) {
		t.Errorf("Slugs() = %v, want ASCII-sorted %v", got, want)
	}
	if !slugs.Contains("app") || slugs.Contains("missing") {
		t.Error("Contains returned wrong results")
	}
	if slugs.Len() != 5 {
		t.Errorf("Len() = %d, want 5", slugs.Len())
	}

	// Empty set is valid: zero namespaces unless explicitly defined (DOM-003).
	empty, err := NewNamespaceSlugs(nil)
	if err != nil {
		t.Fatalf("NewNamespaceSlugs(nil): %v", err)
	}
	if empty.Len() != 0 {
		t.Errorf("empty Len() = %d, want 0", empty.Len())
	}

	if _, err := NewNamespaceSlugs([]string{"app", "app"}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate slug error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewNamespaceSlugs([]string{"App"}); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid slug error = %v, want ErrInvalidSlug", err)
	}

	// Copy semantics on the way out.
	output := slugs.Slugs()
	output[0] = "mutated"
	if slugs.Slugs()[0] == "mutated" {
		t.Error("descriptor changed through output slice mutation")
	}
}

// TestEnvironmentLinearOrderDescriptor covers the environment identity and
// linear order descriptor: position sorting, contiguity, uniqueness, and
// predecessor/successor resolution.
func TestEnvironmentLinearOrderDescriptor(t *testing.T) {
	t.Parallel()
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "prod", DisplayName: "Production", Position: 2},
		{Slug: "dev", DisplayName: "Development", Position: 0},
		{Slug: "staging", DisplayName: "Staging", Position: 1},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	environments := order.Environments()
	if len(environments) != 3 || environments[0].Slug != "dev" || environments[1].Slug != "staging" || environments[2].Slug != "prod" {
		t.Errorf("Environments() = %+v, want dev/staging/prod in position order", environments)
	}
	if order.Len() != 3 {
		t.Errorf("Len() = %d, want 3", order.Len())
	}
	if identity, ok := order.BySlug("staging"); !ok || identity.Position != 1 {
		t.Errorf("BySlug(staging) = %+v, %t", identity, ok)
	}
	if _, ok := order.BySlug("qa"); ok {
		t.Error("BySlug(qa) = true, want false")
	}

	// Predecessor resolution: the immediate predecessor at execution time.
	if predecessor, ok := order.Predecessor("staging"); !ok || predecessor.Slug != "dev" {
		t.Errorf("Predecessor(staging) = %+v, %t, want dev", predecessor, ok)
	}
	if predecessor, ok := order.Predecessor("prod"); !ok || predecessor.Slug != "staging" {
		t.Errorf("Predecessor(prod) = %+v, %t, want staging", predecessor, ok)
	}
	if _, ok := order.Predecessor("dev"); ok {
		t.Error("Predecessor(dev) = true, want false (first environment)")
	}
	if _, ok := order.Predecessor("qa"); ok {
		t.Error("Predecessor(qa) = true, want false (unknown slug)")
	}
	if successor, ok := order.Successor("dev"); !ok || successor.Slug != "staging" {
		t.Errorf("Successor(dev) = %+v, %t, want staging", successor, ok)
	}
	if _, ok := order.Successor("prod"); ok {
		t.Error("Successor(prod) = true, want false (last environment)")
	}

	// Empty order is valid: zero environments unless explicitly defined.
	if empty, err := NewEnvironmentLinearOrder(nil); err != nil || empty.Len() != 0 {
		t.Errorf("NewEnvironmentLinearOrder(nil) = %+v, %v, want empty order", empty, err)
	}

	invalid := []struct {
		name         string
		environments []EnvironmentIdentity
		want         error
	}{
		{
			name: "duplicate slug",
			environments: []EnvironmentIdentity{
				{Slug: "dev", DisplayName: "One", Position: 0},
				{Slug: "dev", DisplayName: "Two", Position: 1},
			},
			want: ErrInvalidDescriptor,
		},
		{
			name: "duplicate position",
			environments: []EnvironmentIdentity{
				{Slug: "dev", DisplayName: "One", Position: 0},
				{Slug: "prod", DisplayName: "Two", Position: 0},
			},
			want: ErrInvalidDescriptor,
		},
		{
			name: "non-contiguous positions",
			environments: []EnvironmentIdentity{
				{Slug: "dev", DisplayName: "One", Position: 0},
				{Slug: "prod", DisplayName: "Two", Position: 2},
			},
			want: ErrInvalidDescriptor,
		},
		{
			name: "negative position",
			environments: []EnvironmentIdentity{
				{Slug: "dev", DisplayName: "One", Position: -1},
			},
			want: ErrInvalidDescriptor,
		},
		{
			name: "invalid slug",
			environments: []EnvironmentIdentity{
				{Slug: "Dev", DisplayName: "One", Position: 0},
			},
			want: ErrInvalidSlug,
		},
		{
			name: "invalid display name",
			environments: []EnvironmentIdentity{
				{Slug: "dev", DisplayName: "", Position: 0},
			},
			want: ErrInvalidDisplayName,
		},
	}
	for _, testCase := range invalid {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := NewEnvironmentLinearOrder(testCase.environments); !errors.Is(err, testCase.want) {
				t.Errorf("NewEnvironmentLinearOrder error = %v, want %v", err, testCase.want)
			}
		})
	}
}

// TestEnvironmentKeyInputsDescriptor covers the environment-local key input
// descriptor: input order preservation, identity duplicates, and verbatim key
// carriage (the DOM-007 grammar itself is P2-006 scope).
func TestEnvironmentKeyInputsDescriptor(t *testing.T) {
	t.Parallel()
	inputs, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "prod", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	if inputs.Len() != 3 {
		t.Errorf("Len() = %d, want 3", inputs.Len())
	}
	got := inputs.Inputs()
	if got[0].Key != "invoice.title" || got[1].Key != "hello" || got[2].EnvironmentSlug != "prod" {
		t.Errorf("Inputs() = %+v, want input order preserved", got)
	}
	// The same key text may exist in different namespaces and environments
	// (DOM-007); only exact (environment, namespace, key) duplicates clash.
	if forDev := inputs.ForEnvironment("dev"); len(forDev) != 2 {
		t.Errorf("ForEnvironment(dev) = %d inputs, want 2", len(forDev))
	}
	if forQA := inputs.ForEnvironment("qa"); len(forQA) != 0 {
		t.Errorf("ForEnvironment(qa) = %d inputs, want 0", len(forQA))
	}

	// Keys are carried verbatim: dots are literal characters, and no trimming
	// or normalization happens at this layer (DOM-007 grammar is P2-006).
	verbatim, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "a.b/c d"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs(verbatim key): %v", err)
	}
	if verbatim.Inputs()[0].Key != "a.b/c d" {
		t.Errorf("key = %q, want verbatim %q", verbatim.Inputs()[0].Key, "a.b/c d")
	}

	if _, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "k"},
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "k"},
	}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("duplicate key input error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: ""},
	}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Errorf("empty key error = %v, want ErrInvalidDescriptor", err)
	}
	if _, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "Dev", NamespaceSlug: "app", Key: "k"},
	}); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid environment slug error = %v, want ErrInvalidSlug", err)
	}
	if _, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "my_app", Key: "k"},
	}); !errors.Is(err, ErrInvalidSlug) {
		t.Errorf("invalid namespace slug error = %v, want ErrInvalidSlug", err)
	}
	if empty, err := NewEnvironmentKeyInputs(nil); err != nil || empty.Len() != 0 {
		t.Errorf("NewEnvironmentKeyInputs(nil) = %+v, %v, want empty set", empty, err)
	}
}

// TestDescriptorPurity proves the descriptors are virtual-only on both
// backends: constructing every descriptor and assembling projection inputs
// leaves all production tables untouched — no environment_languages or
// environment_namespaces rows, no physical missing-value shell rows, and no
// empty-shell key rows can be created because no SQL runs at all.
func TestDescriptorPurity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		before := map[string]int{}
		for _, table := range []string{
			"applications", "application_memberships", "application_grants",
			"application_revisions", "application_languages", "application_namespaces",
			"environments", "users",
		} {
			before[table] = countRows(t, handle, table)
		}

		// Construct every descriptor and assemble a complete virtual
		// projection input, exactly as P1-008/P1-009 consumers will.
		if _, err := NewApplicationIdentity("01JZZZ000000000000000000001", "my-app", "My App"); err != nil {
			t.Fatalf("NewApplicationIdentity: %v", err)
		}
		locales, err := NewOrderedLocales([]string{"en", "de"}, "en")
		if err != nil {
			t.Fatalf("NewOrderedLocales: %v", err)
		}
		namespaces, err := NewNamespaceSlugs([]string{"billing", "app"})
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
		keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
			{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		})
		if err != nil {
			t.Fatalf("NewEnvironmentKeyInputs: %v", err)
		}
		_ = projectionInput{
			Environment: order.Environments()[0],
			Locales:     locales,
			Namespaces:  namespaces,
			Keys:        keys,
		}

		for table, want := range before {
			if got := countRows(t, handle, table); got != want {
				t.Errorf("table %s rows = %d after descriptor construction, want %d (descriptors must be virtual-only)", table, got, want)
			}
		}
	})
}

// projectionInput mirrors the virtual-only projection input shape that
// P1-008/P1-009 consumers assemble from the shared descriptors: environment
// identity + application ordered locales + application namespaces sorted
// ASCII by slug + only environment-local keys supplied as input.
type projectionInput struct {
	Environment EnvironmentIdentity
	Locales     OrderedLocales
	Namespaces  NamespaceSlugs
	Keys        EnvironmentKeyInputs
}
