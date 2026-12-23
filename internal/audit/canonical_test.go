package audit

import (
	"strings"
	"testing"
	"unicode/utf16"
)

// TestCanonicalStringEscapes pins the RFC 8785/ECMAScript string escaping the
// audit HMAC input depends on (round-1 Tests minor 11): the canonical bytes
// must be stable across implementations, so every escape path is exercised.
func TestCanonicalStringEscapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"plain ASCII", `abc`, `"abc"`},
		{"double quote", `a"b`, `"a\"b"`},
		{"backslash", `a\b`, `"a\\b"`},
		{"backspace", "a\bb", `"a\bb"`},
		{"form feed", "a\fb", `"a\fb"`},
		{"newline", "a\nb", `"a\nb"`},
		{"carriage return", "a\rb", `"a\rb"`},
		{"tab", "a\tb", `"a\tb"`},
		{"NUL control", "a\x00b", `"a\u0000b"`},
		{"low control 0x1f", "a\x1fb", `"a\u001fb"`},
		{"escape 0x1b", "a\x1bb", `"a\u001bb"`},
		{"space is literal", "a b", `"a b"`},
		{"DEL 0x7f is literal", "a\x7fb", "\"a\x7fb\""},
		{"non-ASCII is literal UTF-8", "caf\u00e9", "\"caf\u00e9\""},
		{"emoji is literal UTF-8", "a\U0001F600b", "\"a\U0001F600b\""},
		{"empty", "", `""`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := marshalCanonical(tc.input)
			if err != nil {
				t.Fatalf("marshalCanonical(%q): %v", tc.input, err)
			}
			if string(got) != tc.want {
				t.Errorf("marshalCanonical(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestCanonicalValueEncodings pins the non-string value encodings.
func TestCanonicalValueEncodings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		value canonicalValue
		want  string
	}{
		{"nil", nil, `null`},
		{"true", true, `true`},
		{"false", false, `false`},
		{"int", 42, `42`},
		{"int64", int64(-7), `-7`},
		{"int zero", 0, `0`},
		{"string slice", []string{"a", "b"}, `["a","b"]`},
		{"empty string slice", []string{}, `[]`},
		{"any slice", []any{1, "x", nil}, `[1,"x",null]`},
		{"string map", map[string]string{"b": "2", "a": "1"}, `{"a":"1","b":"2"}`},
		{"any map", map[string]any{"k": true}, `{"k":true}`},
		{"empty map", map[string]any{}, `{}`},
		{"nested", map[string]any{"a": []any{map[string]string{"b": "c"}}}, `{"a":[{"b":"c"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := marshalCanonical(tc.value)
			if err != nil {
				t.Fatalf("marshalCanonical: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("marshalCanonical = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCanonicalMapKeySortingUTF16 proves object names sort by UTF-16 code
// units, not by bytes or code points (RFC 8785): U+10000 encodes as the
// surrogate pair D800 DC00, whose first unit (0xD800) is below 0xFFFF, so
// U+10000 sorts BEFORE U+FFFF in UTF-16 order while code-point order puts it
// after.
func TestCanonicalMapKeySortingUTF16(t *testing.T) {
	t.Parallel()
	got, err := marshalCanonical(map[string]any{
		"\uFFFF":     1,
		"\U00010000": 2,
		"a":          3,
		"Z":          4,
	})
	if err != nil {
		t.Fatalf("marshalCanonical: %v", err)
	}
	// Raw string literals do not process escapes, so the non-ASCII keys are
	// concatenated as interpreted strings.
	want := `{"Z":4,"a":3,"` + "\U00010000" + `":2,"` + "\uFFFF" + `":1}`
	if string(got) != want {
		t.Errorf("UTF-16 key order = %q, want %q", got, want)
	}
}

// TestCanonicalRejectsUnsupportedValues pins the encoder's closed value set.
func TestCanonicalRejectsUnsupportedValues(t *testing.T) {
	t.Parallel()
	if _, err := marshalCanonical(3.14); err == nil {
		t.Error("float64 must be rejected (not in the contract data model)")
	}
	if _, err := marshalCanonical(struct{ X int }{X: 1}); err == nil {
		t.Error("struct must be rejected")
	}
	// An invalid UTF-8 object name is rejected, not silently encoded.
	bad := string([]byte{0xff, 0xfe})
	if _, err := marshalCanonical(map[string]any{bad: 1}); err == nil {
		t.Error("invalid UTF-8 object name must be rejected")
	}
}

// TestUTF16UnitsLess pins the comparator directly: prefix ordering, equality,
// and the surrogate-pair case that differs from code-point ordering.
func TestUTF16UnitsLess(t *testing.T) {
	t.Parallel()
	units := func(s string) []uint16 { return utf16.Encode([]rune(s)) }
	cases := []struct {
		name        string
		left, right string
		want        bool
	}{
		{"ascii ascending", "a", "b", true},
		{"ascii descending", "b", "a", false},
		{"uppercase before lowercase", "Z", "a", true},
		{"prefix is smaller", "ab", "abc", true},
		{"longer with prefix is larger", "abc", "ab", false},
		{"equal", "abc", "abc", false},
		{"empty before non-empty", "", "a", true},
		{"surrogate pair before U+FFFF", "\U00010000", "\uFFFF", true},
		{"U+FFFF after surrogate pair", "\uFFFF", "\U00010000", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := utf16UnitsLess(units(tc.left), units(tc.right)); got != tc.want {
				t.Errorf("utf16UnitsLess(%q, %q) = %v, want %v", tc.left, tc.right, got, tc.want)
			}
		})
	}
}

// TestCanonicalHMACInputEscapesAuthenticatedFields proves escaping applies
// inside the HMAC input too: an action containing a quote or backslash must
// produce escaped canonical bytes (and therefore a different HMAC than the
// unescaped lookalike).
func TestCanonicalHMACInputEscapesAuthenticatedFields(t *testing.T) {
	t.Parallel()
	base := Event{
		ActorType: ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: ScopeTypeInstance,
		Action:    "identity.login.succeeded",
	}
	chain := chainFields{
		Sequence:          1,
		PreviousEventHash: genesisPreviousHash(),
		KeyID:             genesisKeyID,
		Kind:              Kind,
		SchemaVersion:     SchemaVersion,
	}
	plain, err := base.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput: %v", err)
	}
	tricky := base
	tricky.Action = `identity.login."succeeded"\`
	escaped, err := tricky.canonicalHMACInput(chain)
	if err != nil {
		t.Fatalf("canonicalHMACInput with escapes: %v", err)
	}
	if !strings.Contains(string(escaped), `\"succeeded\"\\`) {
		t.Errorf("escaped action not escaped in canonical input: %s", escaped)
	}
	if string(plain) == string(escaped) {
		t.Error("escaped and plain actions produced identical canonical input")
	}
}
