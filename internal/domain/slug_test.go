package domain

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// TestValidateSlugValid covers the ADR-0006 valid examples plus boundary and
// punctuation positions.
func TestValidateSlugValid(t *testing.T) {
	t.Parallel()
	valid := []string{
		"a",                                  // ADR-0006 example, minimum length
		"app1",                               // ADR-0006 example
		"my-app",                             // ADR-0006 example
		"env-2026-12",                        // ADR-0006 example
		"0",                                  // single digit
		"z9",                                 // letter+digit
		"a-b-c",                              // multiple single separators
		"a1-b2-c3",                           // alphanumeric segments
		"9-lives",                            // digit-led segment
		strings.Repeat("a", 32),              // maximum length, 32 bytes
		"a" + strings.Repeat("-b", 15) + "c", // 32 bytes with separators: 1+30+1
		"ab" + strings.Repeat("-c", 15),      // 32 bytes with separators: 2+30
	}
	for _, slug := range valid {
		if err := ValidateSlug(slug); err != nil {
			t.Errorf("ValidateSlug(%q) = %v, want nil (len %d)", slug, err, len(slug))
		}
		if !ValidSlug(slug) {
			t.Errorf("ValidSlug(%q) = false, want true", slug)
		}
	}
}

// TestValidateSlugInvalid covers the ADR-0006 invalid examples, boundary
// lengths, case, Unicode, and every prohibited punctuation position.
func TestValidateSlugInvalid(t *testing.T) {
	t.Parallel()
	invalid := []string{
		"",            // ADR-0006 example: empty
		"-app",        // ADR-0006 example: leading hyphen
		"app-",        // ADR-0006 example: trailing hyphen
		"my--app",     // ADR-0006 example: consecutive hyphens
		"MyApp",       // ADR-0006 example: uppercase
		"my_app",      // ADR-0006 example: underscore
		"café",        // ADR-0006 example: non-ASCII
		"a/b",         // ADR-0006 example: slash
		"APP",         // uppercase only
		"App",         // mixed case
		"app.json",    // dot
		"app name",    // space
		"app\tname",   // tab
		"app\nname",   // newline
		"%61pp",       // percent-encoded separator form
		"a%b",         // raw percent
		"a\\b",        // backslash
		"a:b",         // colon
		"-",           // lone hyphen
		"--",          // only hyphens
		"a--",         // trailing double hyphen
		"--a",         // leading double hyphen
		"a-",          // trailing hyphen (single char segment)
		"9-lives-",    // trailing hyphen after digit segment
		" Underscore", // leading space plus uppercase
		"app ",        // trailing space (no trimming permitted)
		" app",        // leading space (no trimming permitted)
		"my app",      // inner space
		"é",           // single non-ASCII char
		"日本語",         // multi-byte non-ASCII
		"a\x00b",      // NUL byte
	}
	for _, slug := range invalid {
		if err := ValidateSlug(slug); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("ValidateSlug(%q) = %v, want ErrInvalidSlug", slug, err)
		}
		if ValidSlug(slug) {
			t.Errorf("ValidSlug(%q) = true, want false", slug)
		}
	}
}

// TestValidateSlugBoundaries pins the ADR-0006 length boundaries 1, 32, and
// 33 exactly, in bytes.
func TestValidateSlugBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		slug  string
		valid bool
	}{
		{name: "length_1", slug: "a", valid: true},
		{name: "length_32", slug: strings.Repeat("a", 32), valid: true},
		{name: "length_33", slug: strings.Repeat("a", 33), valid: false},
		{name: "length_32_with_hyphens", slug: "ab" + strings.Repeat("-c", 15), valid: true},        // 2+30=32
		{name: "length_33_with_hyphens", slug: "ab" + strings.Repeat("-c", 15) + "d", valid: false}, // 33
		{name: "length_0", slug: "", valid: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := ValidateSlug(testCase.slug)
			if testCase.valid && err != nil {
				t.Errorf("ValidateSlug(len %d) = %v, want nil", len(testCase.slug), err)
			}
			if !testCase.valid && !errors.Is(err, ErrInvalidSlug) {
				t.Errorf("ValidateSlug(len %d) = %v, want ErrInvalidSlug", len(testCase.slug), err)
			}
		})
	}
}

// TestValidateSlugNoNormalization proves ADR-0006's "do not trim, case-fold,
// Unicode-normalize, or silently rewrite" rule: near-miss inputs are rejected
// rather than transformed into valid slugs.
func TestValidateSlugNoNormalization(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{" MyApp ", "myapp ", "MY-APP", "My-App", "café", "cafe\u0301"} {
		if err := ValidateSlug(slug); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("ValidateSlug(%q) = %v, want ErrInvalidSlug (no silent rewrite)", slug, err)
		}
	}
}

// TestValidateDisplayName covers the mutable display-name rule.
func TestValidateDisplayName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"My Application", "Café Fédération", "a", strings.Repeat("x", 200), "123"} {
		if err := ValidateDisplayName(name); err != nil {
			t.Errorf("ValidateDisplayName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", strings.Repeat("x", 201), " padded", "padded ", "\ttab", "line\nbreak "} {
		if err := ValidateDisplayName(name); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("ValidateDisplayName(%q) = %v, want ErrInvalidDisplayName", name, err)
		}
	}
}

// TestSlugPatternMatchesContractSchema pins the domain grammar to the
// published machine-readable contract (docs/contract/schemas/
// common-v1.schema.json $defs.slug), so the ADR-0006 rule, the JSON schema,
// and the domain validator cannot drift apart.
func TestSlugPatternMatchesContractSchema(t *testing.T) {
	t.Parallel()
	schema := loadCommonSchema(t)
	slugDef, ok := schema["$defs"].(map[string]any)["slug"].(map[string]any)
	if !ok {
		t.Fatal("common-v1.schema.json has no $defs.slug object")
	}
	if slugDef["pattern"] != slugPattern.String() {
		t.Errorf("domain slug pattern = %q, contract schema pattern = %q", slugPattern.String(), slugDef["pattern"])
	}
	if slugDef["minLength"] != float64(MinSlugLength) || slugDef["maxLength"] != float64(MaxSlugLength) {
		t.Errorf("domain slug lengths = %d-%d, contract schema = %v-%v",
			MinSlugLength, MaxSlugLength, slugDef["minLength"], slugDef["maxLength"])
	}
}

// TestLocalePatternMatchesContractSchema pins the ADR-0007 locale grammar to
// the published contract schema $defs.locale.
func TestLocalePatternMatchesContractSchema(t *testing.T) {
	t.Parallel()
	schema := loadCommonSchema(t)
	localeDef, ok := schema["$defs"].(map[string]any)["locale"].(map[string]any)
	if !ok {
		t.Fatal("common-v1.schema.json has no $defs.locale object")
	}
	if localeDef["pattern"] != localePattern.String() {
		t.Errorf("domain locale pattern = %q, contract schema pattern = %q", localePattern.String(), localeDef["pattern"])
	}
	if localeDef["minLength"] != float64(MinLocaleLength) || localeDef["maxLength"] != float64(MaxLocaleLength) {
		t.Errorf("domain locale lengths = %d-%d, contract schema = %v-%v",
			MinLocaleLength, MaxLocaleLength, localeDef["minLength"], localeDef["maxLength"])
	}
}

// loadCommonSchema reads the published common contract schema relative to the
// package directory.
func loadCommonSchema(t *testing.T) map[string]any {
	t.Helper()
	content, err := os.ReadFile("../../docs/contract/schemas/common-v1.schema.json")
	if err != nil {
		t.Fatalf("read common-v1.schema.json: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(content, &schema); err != nil {
		t.Fatalf("parse common-v1.schema.json: %v", err)
	}
	return schema
}
