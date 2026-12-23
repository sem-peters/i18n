package dataset

import (
	"reflect"
	"strings"
	"testing"
)

func TestReferenceShapeArithmetic(t *testing.T) {
	want := Shape{Applications: 25, Environments: 4, Namespaces: 50, KeysPerNamespace: 200, Locales: 20}
	if ReferenceShape != want {
		t.Fatalf("ReferenceShape = %+v, want %+v", ReferenceShape, want)
	}
	if err := ReferenceShape.Validate(); err != nil {
		t.Fatal(err)
	}
	if ReferenceShape.KeysPerApplicationEnvironment() != 10000 || ReferenceShape.ValuesPerNamespace() != 4000 ||
		ReferenceShape.ValuesPerApplicationEnvironment() != 200000 || ReferenceShape.TotalValues() != 20000000 ||
		ReferenceShape.TotalLogicalKeys() != 250000 || ReferenceShape.NamespaceFetches() != 5000 {
		t.Fatal("reference shape arithmetic mismatch")
	}
	if SmokeShape.TotalValues() != 72 || SmokeShape.ValuesPerApplicationEnvironment() != 18 || SmokeShape.ValuesPerNamespace() != 9 {
		t.Fatal("smoke shape arithmetic mismatch")
	}
}

func TestShapeValidationRejectsInvalidAndOverflowingShapes(t *testing.T) {
	tests := []Shape{
		{},
		{Applications: -1, Environments: 1, Namespaces: 1, KeysPerNamespace: 1, Locales: 1},
		{Applications: 1, Environments: 0, Namespaces: 1, KeysPerNamespace: 1, Locales: 1},
		{Applications: 1, Environments: 1, Namespaces: -1, KeysPerNamespace: 1, Locales: 1},
		{Applications: 1, Environments: 1, Namespaces: 1, KeysPerNamespace: 0, Locales: 1},
		{Applications: 1, Environments: 1, Namespaces: 1, KeysPerNamespace: 1, Locales: -1},
	}
	for _, shape := range tests {
		if err := shape.Validate(); err == nil {
			t.Errorf("Shape(%+v).Validate unexpectedly succeeded", shape)
		}
	}
	maxInt := int(^uint(0) >> 1)
	overflow := Shape{Applications: maxInt, Environments: maxInt, Namespaces: maxInt, KeysPerNamespace: maxInt, Locales: maxInt}
	if err := overflow.Validate(); err == nil {
		t.Fatal("overflowing Shape.Validate unexpectedly succeeded")
	}
}

func TestDOM007KeyGrammarBoundaries(t *testing.T) {
	valid := []string{"a", "Z", "0", "a-b", "a_b", "a.b", "a--b", "A0._-z9", strings.Repeat("a", 255)}
	for _, key := range valid {
		if !ValidKey(key) || ValidateKey(key) != nil {
			t.Errorf("ValidKey(%q) rejected a valid key", key)
		}
	}
	invalid := []string{"", strings.Repeat("a", 256), "-a", "_a", ".a", "a-", "a_", "a.", "a b", "a/b", "a+b", "é", "a\n", "a\x00b", " a", "a "}
	for _, key := range invalid {
		if ValidKey(key) || ValidateKey(key) == nil {
			t.Errorf("ValidKey(%q) accepted an invalid key", key)
		}
	}
}

func TestExactReferenceNamesAndLocaleMappings(t *testing.T) {
	wantApplications := strings.Fields("app00 app01 app02 app03 app04 app05 app06 app07 app08 app09 app10 app11 app12 app13 app14 app15 app16 app17 app18 app19 app20 app21 app22 app23 app24")
	wantEnvironments := strings.Fields("development staging qa production")
	wantNamespaces := strings.Fields("ns000 ns001 ns002 ns003 ns004 ns005 ns006 ns007 ns008 ns009 ns010 ns011 ns012 ns013 ns014 ns015 ns016 ns017 ns018 ns019 ns020 ns021 ns022 ns023 ns024 ns025 ns026 ns027 ns028 ns029 ns030 ns031 ns032 ns033 ns034 ns035 ns036 ns037 ns038 ns039 ns040 ns041 ns042 ns043 ns044 ns045 ns046 ns047 ns048 ns049")
	wantLocales := strings.Fields("en de fr es it pt-BR nl pl sv da fi nb cs tr ar he hi ja ko zh-CN")
	if got := ReferenceShape.ApplicationSlugs(); !reflect.DeepEqual(got, wantApplications) {
		t.Errorf("applications = %v", got)
	}
	if got := ReferenceShape.EnvironmentSlugs(); !reflect.DeepEqual(got, wantEnvironments) {
		t.Errorf("environments = %v", got)
	}
	if got := ReferenceShape.NamespaceSlugs(); !reflect.DeepEqual(got, wantNamespaces) {
		t.Errorf("namespaces = %v", got)
	}
	if got := LocaleCatalog(); !reflect.DeepEqual(got, wantLocales) {
		t.Errorf("locales = %v", got)
	}
	if got := ReferenceShape.LocaleSlugs(); !reflect.DeepEqual(got, wantLocales) {
		t.Errorf("shape locales = %v", got)
	}
	if got := TargetLocaleCatalog(); len(got) != 19 || !reflect.DeepEqual(got, wantLocales[1:]) {
		t.Errorf("targets = %v", got)
	}

	expected := []struct{ locale, displayName, google string }{
		{"en", "English", "en"}, {"de", "German", "de"}, {"fr", "French", "fr"},
		{"es", "Spanish", "es"}, {"it", "Italian", "it"}, {"pt-BR", "Portuguese (Brazil)", "pt-BR"},
		{"nl", "Dutch", "nl"}, {"pl", "Polish", "pl"}, {"sv", "Swedish", "sv"},
		{"da", "Danish", "da"}, {"fi", "Finnish", "fi"}, {"nb", "Norwegian Bokmål", "no"},
		{"cs", "Czech", "cs"}, {"tr", "Turkish", "tr"}, {"ar", "Arabic", "ar"},
		{"he", "Hebrew", "he"}, {"hi", "Hindi", "hi"}, {"ja", "Japanese", "ja"},
		{"ko", "Korean", "ko"}, {"zh-CN", "Chinese (Simplified)", "zh-CN"},
	}
	mappings := BenchmarkLocaleMappings()
	if len(mappings) != len(expected) {
		t.Fatalf("mapping count = %d", len(mappings))
	}
	for i, want := range expected {
		got := mappings[i]
		if got.Locale != want.locale || got.DisplayName != want.displayName || got.GoogleTranslateCode == nil || *got.GoogleTranslateCode != want.google {
			t.Errorf("mapping %d = %+v, want %+v", i, got, want)
		}
		code, ok := GoogleTranslateCode(want.locale)
		if !ok || code != want.google {
			t.Errorf("GoogleTranslateCode(%q) = %q/%t", want.locale, code, ok)
		}
	}
	if _, ok := GoogleTranslateCode("nb-NO"); ok {
		t.Fatal("custom locale unexpectedly received a derived mapping")
	}
}

func TestCustomShapeUsesCatalogPrefixesAndDeterministicFallbacks(t *testing.T) {
	shape := Shape{Applications: 26, Environments: 5, Namespaces: 51, KeysPerNamespace: 1, Locales: 21}
	if shape.ApplicationSlug(0) != "app00" || shape.ApplicationSlug(25) != "app-custom-025" ||
		shape.EnvironmentSlug(3) != "production" || shape.EnvironmentSlug(4) != "environment-04" ||
		shape.NamespaceSlug(49) != "ns049" || shape.NamespaceSlug(50) != "ns-custom-050" ||
		shape.LocaleSlug(19) != "zh-CN" || shape.LocaleSlug(20) != "locale-20" {
		t.Fatal("custom shape catalog prefix/fallback mismatch")
	}
	mappings := shape.LocaleMappings()
	if mappings[20].GoogleTranslateCode != nil {
		t.Fatal("custom fallback locale must have a null Google mapping")
	}
}
