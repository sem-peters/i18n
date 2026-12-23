package canonical_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	canonical "github.com/sempeters/i18n/internal/canonical"
)

const (
	independentEmptyObjectSHA256        = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	independentEmptyObjectLFSHA256      = "sha256:ca3d163bab055381827226140568f3bef7eaac187cebd76878e0b63e9e442356"
	independentEmptyObjectPayloadSHA256 = "sha256:fc1212e550a498c567b71fa295f8b53100dc88996d7e38d9cdf86f4d198c4256"
	independentWebStructureSHA256       = "sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91"
	independentReversedStructureSHA256  = "sha256:0801b9f0dd557c4a02aecbb77b3527ab48d7777bcee4de7b722570b430faf2e6"
	independentEmptyStructureSHA256     = "sha256:2ce36913fda16b92be122ff4dcb7420a7b499bf6848bc75336f2ae710406b012"
)

// independentDigest is deliberately direct crypto/sha256. No production hash,
// marshaler, parser, or equality helper participates in this test oracle.
func independentDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func independentWriteArray(builder *strings.Builder, values []string) {
	builder.WriteByte('[')
	for index, value := range values {
		if index != 0 {
			builder.WriteByte(',')
		}
		// Locale and namespace inputs are ASCII by contract, for which Go and
		// JSON string quoting have the same required representation.
		builder.WriteString(strconv.Quote(value))
	}
	builder.WriteByte(']')
}

func independentStructureHash(locales, namespaces []string) string {
	var preimage strings.Builder
	preimage.WriteString(`{"kind":"export-structure","locales":`)
	independentWriteArray(&preimage, locales)
	preimage.WriteString(`,"namespaces":`)
	independentWriteArray(&preimage, namespaces)
	preimage.WriteString(`,"schemaVersion":1}`)
	return independentDigest([]byte(preimage.String()))
}

func independentKey(name string) canonical.Key {
	return canonical.Key{
		Key: name,
		Values: map[string]canonical.Value{
			"en": {Text: "Hello", Present: true},
			"fr": {Present: false},
		},
		Revisions: map[string]string{"en": "1", "fr": "0"},
	}
}

func independentBaseSnapshot() canonical.Snapshot {
	locales := []string{"en", "fr"}
	namespaces := []string{"web"}
	return canonical.Snapshot{
		Target: canonical.Target{Application: "acme", Environment: "prod"},
		RevisionVector: canonical.RevisionVector{
			ContentRevision:     "42",
			StructureRevision:   "7",
			ExportStructureHash: independentStructureHash(locales, namespaces),
		},
		Locales: locales,
		Namespaces: []canonical.Namespace{
			{Slug: "web", Keys: []canonical.Key{independentKey("k")}},
		},
	}
}

func independentNamespacedSnapshot() canonical.Snapshot {
	snapshot := independentBaseSnapshot()
	namespace := "web"
	snapshot.Namespace = &namespace
	return snapshot
}

func independentCloneSnapshot(snapshot canonical.Snapshot) canonical.Snapshot {
	clone := snapshot
	if snapshot.Namespace != nil {
		namespace := *snapshot.Namespace
		clone.Namespace = &namespace
	}
	clone.Locales = append([]string(nil), snapshot.Locales...)
	clone.Namespaces = make([]canonical.Namespace, len(snapshot.Namespaces))
	for namespaceIndex, namespace := range snapshot.Namespaces {
		clone.Namespaces[namespaceIndex].Slug = namespace.Slug
		clone.Namespaces[namespaceIndex].Keys = make([]canonical.Key, len(namespace.Keys))
		for keyIndex, key := range namespace.Keys {
			clonedKey := key
			clonedKey.Values = make(map[string]canonical.Value, len(key.Values))
			for locale, value := range key.Values {
				clonedKey.Values[locale] = value
			}
			clonedKey.Revisions = make(map[string]string, len(key.Revisions))
			for locale, revision := range key.Revisions {
				clonedKey.Revisions[locale] = revision
			}
			clone.Namespaces[namespaceIndex].Keys[keyIndex] = clonedKey
		}
	}
	return clone
}

func independentRefreshStructureHash(snapshot *canonical.Snapshot) {
	namespaces := make([]string, len(snapshot.Namespaces))
	for index, namespace := range snapshot.Namespaces {
		namespaces[index] = namespace.Slug
	}
	snapshot.RevisionVector.ExportStructureHash = independentStructureHash(snapshot.Locales, namespaces)
}

func independentRequireValidSnapshot(t *testing.T, snapshot canonical.Snapshot) {
	t.Helper()
	if err := canonical.ValidateSnapshot(snapshot); err != nil {
		t.Fatalf("independent test fixture is invalid: %v\n%+v", err, snapshot)
	}
}

func independentFixedETagInput() canonical.ETagInput {
	return canonical.ETagInput{
		ExportSchemaVersion:  1,
		Target:               canonical.ETagTarget{Application: "acme", Environment: "prod"},
		Format:               "canonical-ndjson",
		ContentRevision:      "42",
		ExportStructureHash:  independentWebStructureSHA256,
		RepresentationSHA256: independentEmptyObjectLFSHA256,
	}
}

// independentETag constructs the published preimage in sorted order directly.
func independentETag(input canonical.ETagInput) canonical.ETag {
	namespace := "null"
	if input.Target.Namespace != nil {
		namespace = strconv.Quote(*input.Target.Namespace)
	}
	preimage := `{"contentRevision":` + strconv.Quote(input.ContentRevision) +
		`,"exportSchemaVersion":` + strconv.Itoa(input.ExportSchemaVersion) +
		`,"exportStructureHash":` + strconv.Quote(input.ExportStructureHash) +
		`,"format":` + strconv.Quote(input.Format) +
		`,"kind":"export-etag","representationSha256":` + strconv.Quote(input.RepresentationSHA256) +
		`,"schemaVersion":1,"target":{"application":` + strconv.Quote(input.Target.Application) +
		`,"environment":` + strconv.Quote(input.Target.Environment) +
		`,"namespace":` + namespace + `}}`
	digest := independentDigest([]byte(preimage))
	base := "v1-" + strings.TrimPrefix(digest, "sha256:")
	return canonical.ETag{Base: base, Strong: `"` + base + `"`, Weak: `W/"` + base + `"`}
}

func TestIndependentRFC8785StringGoldenBytes(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "NUL", value: "\x00", want: `"\u0000"`},
		{name: "unit separator", value: "\x1f", want: `"\u001f"`},
		{name: "controls", value: "\x01\x02\x08\x09\x0a\x0b\x0c\x0d\x1f", want: `"\u0001\u0002\b\t\n\u000b\f\r\u001f"`},
		{name: "quote and backslash", value: "\"\\", want: "\"\\\"\\\\\""},
		{name: "literal Unicode", value: "é🌍", want: `"é🌍"`},
		{name: "actual line and paragraph separators", value: "\u2028\u2029", want: "\"\u2028\u2029\""},
		{name: "composed", value: "\u00e9", want: "\"\u00e9\""},
		{name: "decomposed", value: "e\u0301", want: "\"e\u0301\""},
		{name: "BOM rune inside string", value: "\ufeff", want: "\"\ufeff\""},
	}
	encoded := make(map[string][]byte, len(tests))
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := canonical.Marshal(test.value)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, []byte(test.want)) {
				t.Fatalf("Marshal bytes\n got: %q\nwant: %q", got, []byte(test.want))
			}
			parsed, err := canonical.Validate(got)
			if err != nil {
				t.Fatalf("fixed golden does not validate: %v", err)
			}
			if parsed != test.value {
				t.Fatalf("round trip changed string: got %q want %q", parsed, test.value)
			}
			encoded[test.name] = append([]byte(nil), got...)
		})
	}
	if bytes.Equal(encoded["composed"], encoded["decomposed"]) {
		t.Fatal("composed and decomposed forms were normalized together")
	}
	if _, err := canonical.Marshal(string([]byte{0xff})); !errors.Is(err, canonical.ErrInvalidUTF8) {
		t.Fatalf("invalid UTF-8 error = %v", err)
	}
}

func TestIndependentSurrogateBoundaries(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{raw: `{"v":"\uD7FF"}`, want: "\uD7FF"},
		{raw: `{"v":"\uE000"}`, want: "\uE000"},
		{raw: `{"v":"\uD800\uDC00"}`, want: "\U00010000"},
		{raw: `{"v":"\uD800\uDFFF"}`, want: "\U000103ff"},
		{raw: `{"v":"\uDBFF\uDC00"}`, want: "\U0010fc00"},
		{raw: `{"v":"\uDBFF\uDFFF"}`, want: "\U0010ffff"},
	}
	for _, test := range valid {
		parsed, err := canonical.Parse([]byte(test.raw))
		if err != nil {
			t.Errorf("Parse(%s): %v", test.raw, err)
			continue
		}
		object, ok := parsed.(canonical.Object)
		if !ok || object["v"] != test.want {
			t.Errorf("Parse(%s) = %#v, want string %q", test.raw, parsed, test.want)
			continue
		}
		wantJSON := []byte(`{"v":"` + test.want + `"}`)
		encoded, err := canonical.Marshal(parsed)
		if err != nil || !bytes.Equal(encoded, wantJSON) {
			t.Errorf("Marshal(%s) = %q, %v; want %q", test.raw, encoded, err, wantJSON)
		}
		if _, err := canonical.Validate([]byte(test.raw)); !errors.Is(err, canonical.ErrNonCanonical) {
			t.Errorf("escaped non-ASCII Validate(%s) error = %v", test.raw, err)
		}
	}

	invalid := []string{
		`{"v":"\uD800"}`,
		`{"v":"\uDBFF"}`,
		`{"v":"\uDC00"}`,
		`{"v":"\uDFFF"}`,
		`{"v":"\uD800\u0041"}`,
		`{"v":"\uD800\uD800"}`,
		`{"v":"\uDC00\uD800"}`,
		`{"v":"\uD800x"}`,
		`{"v":"\uD800\uDC"}`,
	}
	for _, raw := range invalid {
		if _, err := canonical.Parse([]byte(raw)); err == nil {
			t.Errorf("unpaired or truncated surrogate accepted: %s", raw)
		}
	}
	for _, raw := range [][]byte{
		{'{', '"', 'v', '"', ':', '"', 0xed, 0xa0, 0x80, '"', '}'},
		{'{', '"', 'v', '"', ':', '"', 0xed, 0xbf, 0xbf, '"', '}'},
	} {
		if _, err := canonical.Parse(raw); !errors.Is(err, canonical.ErrInvalidUTF8) {
			t.Errorf("UTF-8-encoded surrogate error = %v", err)
		}
	}
	for _, value := range []string{"\uD7FF", "\uE000"} {
		raw := []byte(`{"v":"` + value + `"}`)
		if _, err := canonical.Parse(raw); err != nil {
			t.Errorf("literal surrogate-boundary neighbor %q rejected: %v", value, err)
		}
	}

	// UTF-16 order places supplementary planes before U+E000, unlike rune order.
	object := canonical.Object{"\uE000": 3, "\U0010ffff": 2, "\U00010000": 1, "\uD7FF": 0}
	want := []byte(`{"` + "\uD7FF" + `":0,"` + "\U00010000" + `":1,"` + "\U0010ffff" + `":2,"` + "\uE000" + `":3}`)
	encoded, err := canonical.Marshal(object)
	if err != nil || !bytes.Equal(encoded, want) {
		t.Fatalf("UTF-16 boundary order = %q, %v; want %q", encoded, err, want)
	}
}

func TestIndependentHashAnchorsAndDomains(t *testing.T) {
	payload, err := canonical.HashJSONPayload([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if payload != independentEmptyObjectSHA256 || payload != independentDigest([]byte("{}")) {
		t.Fatalf("HashJSONPayload({}) = %q", payload)
	}
	if _, err := canonical.HashJSONPayload([]byte("{}\n")); err == nil {
		t.Fatal("HashJSONPayload accepted a JSON document with a trailing LF")
	}
	if _, err := canonical.HashJSONPayload([]byte(`{"b":1,"a":2}`)); err == nil {
		t.Fatal("HashJSONPayload accepted noncanonical property order")
	}

	representation, count, err := canonical.RepresentationHash(bytes.NewReader([]byte("{}\n")))
	if err != nil {
		t.Fatal(err)
	}
	if representation != independentEmptyObjectLFSHA256 || representation != independentDigest([]byte("{}\n")) || count != 3 {
		t.Fatalf("RepresentationHash({}\\n) = %q, %d", representation, count)
	}
	representation, count, err = canonical.RepresentationHash(strings.NewReader("{}"))
	if err != nil || representation != independentEmptyObjectSHA256 || count != 2 {
		t.Fatalf("RepresentationHash({}) = %q, %d, %v", representation, count, err)
	}
}

func TestIndependentComputeETagFixedAnchor(t *testing.T) {
	input := independentFixedETagInput()
	const preimage = `{"contentRevision":"42","exportSchemaVersion":1,"exportStructureHash":"sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91","format":"canonical-ndjson","kind":"export-etag","representationSha256":"sha256:ca3d163bab055381827226140568f3bef7eaac187cebd76878e0b63e9e442356","schemaVersion":1,"target":{"application":"acme","environment":"prod","namespace":null}}`
	const digest = "sha256:3ca7c35a90a36058a6d17cde7322cc3e99e163e08f7f5a5dee17c6fae48a9713"
	const base = "v1-3ca7c35a90a36058a6d17cde7322cc3e99e163e08f7f5a5dee17c6fae48a9713"
	want := canonical.ETag{Base: base, Strong: `"` + base + `"`, Weak: `W/"` + base + `"`}
	if got := independentDigest([]byte(preimage)); got != digest {
		t.Fatalf("independent ETag preimage anchor = %q, want %q", got, digest)
	}
	if got := independentETag(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("independent ETag helper = %+v, want %+v", got, want)
	}
	got, err := canonical.ComputeETag(input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ComputeETag = %+v, want exact %+v", got, want)
	}

	for _, header := range []string{want.Strong, want.Weak, `"v1-old", ` + want.Weak, "*"} {
		if status := canonical.ConditionalStatus(header, want); status != 304 {
			t.Errorf("ConditionalStatus(%q) = %d, want 304", header, status)
		}
	}
	for _, header := range []string{"", `"v1-old"`, `w/` + want.Strong} {
		if status := canonical.ConditionalStatus(header, want); status != 200 {
			t.Errorf("ConditionalStatus(%q) = %d, want 200", header, status)
		}
	}
	if status := canonical.ConditionalStatus("*", canonical.ETag{}); status != 200 {
		t.Fatalf("wildcard matched an empty current validator: %d", status)
	}
}

func TestIndependentExportStructureHashAnchorsAndOrder(t *testing.T) {
	tests := []struct {
		name       string
		locales    []string
		namespaces []string
		want       string
	}{
		{name: "web", locales: []string{"en", "fr"}, namespaces: []string{"web"}, want: independentWebStructureSHA256},
		{name: "locale order", locales: []string{"fr", "en"}, namespaces: []string{"web"}, want: independentReversedStructureSHA256},
		{name: "empty namespace", locales: []string{"en", "fr"}, namespaces: []string{"empty"}, want: independentEmptyStructureSHA256},
		{name: "published fixture", locales: []string{"en", "fr", "de"}, namespaces: []string{"empty", "web"}, want: "sha256:43a67d4edce3aefa5e3703e0e82a4624693ecf7126a717a99ac8ae03420ecc7d"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := independentStructureHash(test.locales, test.namespaces); got != test.want {
				t.Fatalf("independent structure preimage hash = %q, want %q", got, test.want)
			}
			got, err := canonical.ExportStructureHash(test.locales, test.namespaces)
			if err != nil || got != test.want {
				t.Fatalf("ExportStructureHash = %q, %v; want %q", got, err, test.want)
			}
		})
	}
	for _, test := range []struct {
		name       string
		locales    []string
		namespaces []string
	}{
		{name: "duplicate locales", locales: []string{"en", "en"}},
		{name: "empty locales", locales: nil},
		{name: "duplicate namespaces", locales: []string{"en"}, namespaces: []string{"web", "web"}},
		{name: "unsorted namespaces", locales: []string{"en"}, namespaces: []string{"web", "empty"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := canonical.ExportStructureHash(test.locales, test.namespaces); !errors.Is(err, canonical.ErrSchema) {
				t.Fatalf("error = %v, want ErrSchema", err)
			}
		})
	}
}

func TestIndependentEqualNegativeSemantics(t *testing.T) {
	base := independentBaseSnapshot()
	independentRequireValidSnapshot(t, base)
	if !canonical.Equal(base, independentCloneSnapshot(base)) {
		t.Fatal("identical valid snapshots are not equal")
	}
	assertUnequal := func(t *testing.T, left, right canonical.Snapshot) {
		t.Helper()
		independentRequireValidSnapshot(t, left)
		independentRequireValidSnapshot(t, right)
		if canonical.Equal(left, right) {
			t.Fatal("semantically different valid snapshots compare equal")
		}
	}

	t.Run("null versus empty", func(t *testing.T) {
		right := independentCloneSnapshot(base)
		right.Namespaces[0].Keys[0].Values["fr"] = canonical.Value{Text: "", Present: true}
		assertUnequal(t, base, right)
	})
	t.Run("all-null key versus absent key", func(t *testing.T) {
		left := independentCloneSnapshot(base)
		left.Namespaces[0].Keys[0].Values["en"] = canonical.Value{Present: false}
		left.Namespaces[0].Keys[0].Values["fr"] = canonical.Value{Present: false}
		right := independentCloneSnapshot(left)
		right.Namespaces[0].Keys = nil
		assertUnequal(t, left, right)
	})
	t.Run("locale order", func(t *testing.T) {
		right := independentCloneSnapshot(base)
		right.Locales = []string{"fr", "en"}
		independentRefreshStructureHash(&right)
		if right.RevisionVector.ExportStructureHash != independentReversedStructureSHA256 {
			t.Fatalf("reordered structure hash = %q", right.RevisionVector.ExportStructureHash)
		}
		assertUnequal(t, base, right)
	})
	for _, test := range []struct {
		name   string
		mutate func(*canonical.Snapshot)
	}{
		{name: "content revision", mutate: func(snapshot *canonical.Snapshot) { snapshot.RevisionVector.ContentRevision = "43" }},
		{name: "structure revision", mutate: func(snapshot *canonical.Snapshot) { snapshot.RevisionVector.StructureRevision = "8" }},
		{name: "present value revision", mutate: func(snapshot *canonical.Snapshot) { snapshot.Namespaces[0].Keys[0].Revisions["en"] = "2" }},
		{name: "null value revision", mutate: func(snapshot *canonical.Snapshot) { snapshot.Namespaces[0].Keys[0].Revisions["fr"] = "1" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			right := independentCloneSnapshot(base)
			test.mutate(&right)
			assertUnequal(t, base, right)
		})
	}
}

func TestIndependentADR0007LocaleMatrix(t *testing.T) {
	const valid95 = "en-x-aaaaaaa0-aaaaaaa1-aaaaaaa2-aaaaaaa3-aaaaaaa4-aaaaaaa5-aaaaaaa6-aaaaaaa7-aaaaaaa8-bbbbbbb-c"
	const grammaticallyValid96 = "en-x-aaaaaaa0-aaaaaaa1-aaaaaaa2-aaaaaaa3-aaaaaaa4-aaaaaaa5-aaaaaaa6-aaaaaaa7-aaaaaaa8-aaaaaaa9-c"
	if len(valid95) != 95 || len(grammaticallyValid96) != 96 {
		t.Fatalf("locale length fixtures are %d and %d", len(valid95), len(grammaticallyValid96))
	}
	valid := []string{
		"en", "fil", "pt-BR", "es-419", "es-1234", "zh-Hant", "zh-Hant-TW", "sr-Latn",
		"de-CH-1901", "en-abcde", "en-abcdefgh", "en-1abc", "de-CH-1901-abcde",
		"en-x-acme", "x-acme", "x-a-12345678", "sr-Latn-RS-abcde-x-acme-1",
		// Duplicate text in the private-use sequence is not a duplicate variant.
		"en-x-abcde-abcde", valid95,
	}
	for _, locale := range valid {
		t.Run("valid_"+locale, func(t *testing.T) {
			got, err := canonical.ExportStructureHash([]string{locale}, nil)
			if err != nil {
				t.Fatalf("valid ADR-0007 locale rejected: %v", err)
			}
			if want := independentStructureHash([]string{locale}, nil); got != want {
				t.Fatalf("locale hash = %q, want independent %q", got, want)
			}
		})
	}
	invalid := []string{
		"x", "EN", "pt-br", "ZH-hant", "en_us", "en ", "é", "abcd", "i-klingon",
		"und", "und-Latn", "und-x-acme", "en-U-latn", "en-latn", "en-u-ca-gregory",
		"en-a-abcde", "en-abcde-abcde", "de-1901-1901", "en-abcdefghi", "en-1ab",
		"x-", "en-", "en--x-acme", "en-XYZ", "es-41", grammaticallyValid96,
	}
	for _, locale := range invalid {
		t.Run("invalid_"+locale, func(t *testing.T) {
			if _, err := canonical.ExportStructureHash([]string{locale}, nil); !errors.Is(err, canonical.ErrSchema) {
				t.Fatalf("invalid ADR-0007 locale %q error = %v, want ErrSchema", locale, err)
			}
		})
	}
}

func TestIndependentRevisionBoundaries(t *testing.T) {
	valid := []string{"0", "1", "9", "10", "18446744073709551615"}
	invalid := []string{
		"", "00", "01", "-1", "+1", " 1", "1 ", "1.0", "1e2", "１",
		"18446744073709551616", "99999999999999999999", "123456789012345678901",
	}
	fields := []struct {
		name string
		set  func(*canonical.Snapshot, string)
	}{
		{name: "content", set: func(snapshot *canonical.Snapshot, revision string) {
			snapshot.RevisionVector.ContentRevision = revision
		}},
		{name: "structure", set: func(snapshot *canonical.Snapshot, revision string) {
			snapshot.RevisionVector.StructureRevision = revision
		}},
		{name: "value", set: func(snapshot *canonical.Snapshot, revision string) {
			snapshot.Namespaces[0].Keys[0].Revisions["en"] = revision
		}},
	}
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			for _, revision := range valid {
				snapshot := independentBaseSnapshot()
				field.set(&snapshot, revision)
				if err := canonical.ValidateSnapshot(snapshot); err != nil {
					t.Errorf("valid revision %q rejected: %v", revision, err)
				}
			}
			for _, revision := range invalid {
				snapshot := independentBaseSnapshot()
				field.set(&snapshot, revision)
				if err := canonical.ValidateSnapshot(snapshot); !errors.Is(err, canonical.ErrSchema) {
					t.Errorf("invalid revision %q error = %v, want ErrSchema", revision, err)
				}
			}
		})
	}
	for _, revision := range []string{"0", "18446744073709551615"} {
		input := independentFixedETagInput()
		input.ContentRevision = revision
		if _, err := canonical.ComputeETag(input); err != nil {
			t.Errorf("ComputeETag valid revision %q: %v", revision, err)
		}
	}
	for _, revision := range []string{"01", "18446744073709551616", "123456789012345678901"} {
		input := independentFixedETagInput()
		input.ContentRevision = revision
		if _, err := canonical.ComputeETag(input); !errors.Is(err, canonical.ErrSchema) {
			t.Errorf("ComputeETag invalid revision %q error = %v", revision, err)
		}
	}
}

func TestIndependentSnapshotLocaleSetAndOrderingValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*canonical.Snapshot)
	}{
		{name: "header missing locale", mutate: func(snapshot *canonical.Snapshot) { snapshot.Locales = []string{"en"} }},
		{name: "header extra locale", mutate: func(snapshot *canonical.Snapshot) { snapshot.Locales = []string{"en", "fr", "de"} }},
		{name: "header duplicate locale", mutate: func(snapshot *canonical.Snapshot) { snapshot.Locales = []string{"en", "en"} }},
		{name: "header empty locales", mutate: func(snapshot *canonical.Snapshot) { snapshot.Locales = nil }},
		{name: "values missing locale", mutate: func(snapshot *canonical.Snapshot) { delete(snapshot.Namespaces[0].Keys[0].Values, "fr") }},
		{name: "revisions missing locale", mutate: func(snapshot *canonical.Snapshot) { delete(snapshot.Namespaces[0].Keys[0].Revisions, "fr") }},
		{name: "both maps missing locale", mutate: func(snapshot *canonical.Snapshot) {
			delete(snapshot.Namespaces[0].Keys[0].Values, "fr")
			delete(snapshot.Namespaces[0].Keys[0].Revisions, "fr")
		}},
		{name: "both maps extra locale", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys[0].Values["de"] = canonical.Value{Present: false}
			snapshot.Namespaces[0].Keys[0].Revisions["de"] = "0"
		}},
		{name: "values extra locale only", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys[0].Values["de"] = canonical.Value{Present: false}
		}},
		{name: "revisions extra locale only", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys[0].Revisions["de"] = "0"
		}},
		{name: "values wrong locale set", mutate: func(snapshot *canonical.Snapshot) {
			delete(snapshot.Namespaces[0].Keys[0].Values, "fr")
			snapshot.Namespaces[0].Keys[0].Values["de"] = canonical.Value{Present: false}
		}},
		{name: "revisions wrong locale set", mutate: func(snapshot *canonical.Snapshot) {
			delete(snapshot.Namespaces[0].Keys[0].Revisions, "fr")
			snapshot.Namespaces[0].Keys[0].Revisions["de"] = "0"
		}},
		{name: "duplicate namespaces", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces = []canonical.Namespace{{Slug: "web"}, {Slug: "web"}}
		}},
		{name: "unsorted namespaces", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces = []canonical.Namespace{{Slug: "web"}, {Slug: "empty"}}
		}},
		{name: "duplicate keys", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys = []canonical.Key{independentKey("a"), independentKey("a")}
		}},
		{name: "unsorted keys", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys = []canonical.Key{independentKey("b"), independentKey("a")}
		}},
		{name: "JSON key has NDJSON namespace", mutate: func(snapshot *canonical.Snapshot) {
			snapshot.Namespaces[0].Keys[0].Namespace = "web"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := independentBaseSnapshot()
			test.mutate(&snapshot)
			independentRefreshStructureHash(&snapshot)
			if err := canonical.ValidateSnapshot(snapshot); !errors.Is(err, canonical.ErrSchema) {
				t.Fatalf("error = %v, want ErrSchema", err)
			}
		})
	}

	valid := independentBaseSnapshot()
	valid.Namespaces = []canonical.Namespace{
		{Slug: "empty", Keys: []canonical.Key{}},
		{Slug: "web", Keys: []canonical.Key{independentKey("a"), independentKey("b")}},
	}
	independentRefreshStructureHash(&valid)
	independentRequireValidSnapshot(t, valid)
}

func TestIndependentMalformedHashes(t *testing.T) {
	malformed := []string{
		"",
		"sha256:",
		"SHA256:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("A", 64),
		"sha256:" + strings.Repeat("a", 63),
		"sha256:" + strings.Repeat("a", 65),
		"sha256:" + strings.Repeat("g", 64),
		strings.Repeat("a", 64),
		" sha256:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("a", 64) + "\n",
	}
	for _, hash := range malformed {
		snapshot := independentBaseSnapshot()
		snapshot.RevisionVector.ExportStructureHash = hash
		if err := canonical.ValidateSnapshot(snapshot); !errors.Is(err, canonical.ErrSchema) {
			t.Errorf("snapshot malformed hash %q error = %v", hash, err)
		}
		for _, field := range []string{"structure", "representation"} {
			input := independentFixedETagInput()
			if field == "structure" {
				input.ExportStructureHash = hash
			} else {
				input.RepresentationSHA256 = hash
			}
			if _, err := canonical.ComputeETag(input); !errors.Is(err, canonical.ErrSchema) {
				t.Errorf("ComputeETag %s hash %q error = %v", field, hash, err)
			}
		}
	}
	snapshot := independentBaseSnapshot()
	snapshot.RevisionVector.ExportStructureHash = "sha256:" + strings.Repeat("0", 64)
	if err := canonical.ValidateSnapshot(snapshot); !errors.Is(err, canonical.ErrSchema) {
		t.Fatalf("well-formed but wrong structure hash error = %v", err)
	}
}

func TestIndependentTypedIntegerLimits(t *testing.T) {
	maxSafe := int64(canonical.MaxSafeInteger)
	minSafe := int64(canonical.MinSafeInteger)
	maxSafeUnsigned := uint64(canonical.MaxSafeInteger)
	valid := []struct {
		name  string
		value any
		want  string
	}{
		{name: "int8 minimum", value: int8(-128), want: "-128"},
		{name: "int8 maximum", value: int8(127), want: "127"},
		{name: "int16 minimum", value: int16(-32768), want: "-32768"},
		{name: "int16 maximum", value: int16(32767), want: "32767"},
		{name: "int32 minimum", value: int32(-2147483648), want: "-2147483648"},
		{name: "int32 maximum", value: int32(2147483647), want: "2147483647"},
		{name: "int64 safe minimum", value: minSafe, want: "-9007199254740991"},
		{name: "int64 safe maximum", value: maxSafe, want: "9007199254740991"},
		{name: "uint8 maximum", value: uint8(255), want: "255"},
		{name: "uint16 maximum", value: uint16(65535), want: "65535"},
		{name: "uint32 maximum", value: uint32(4294967295), want: "4294967295"},
		{name: "uint64 safe maximum", value: maxSafeUnsigned, want: "9007199254740991"},
		{name: "Number safe maximum", value: canonical.Number("9007199254740991"), want: "9007199254740991"},
		{name: "json.Number safe minimum", value: json.Number("-9007199254740991"), want: "-9007199254740991"},
	}
	if strconv.IntSize == 64 {
		valid = append(valid,
			struct {
				name  string
				value any
				want  string
			}{name: "int safe maximum", value: int(maxSafe), want: "9007199254740991"},
			struct {
				name  string
				value any
				want  string
			}{name: "uint safe maximum", value: uint(maxSafeUnsigned), want: "9007199254740991"},
		)
	}
	for _, test := range valid {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := canonical.Marshal(test.value)
			if err != nil || string(encoded) != test.want {
				t.Fatalf("Marshal = %q, %v; want %q", encoded, err, test.want)
			}
		})
	}

	invalidNumbers := []struct {
		name  string
		value any
	}{
		{name: "int64 below minimum", value: minSafe - 1},
		{name: "int64 above maximum", value: maxSafe + 1},
		{name: "uint64 above maximum", value: maxSafeUnsigned + 1},
		{name: "uint64 maximum", value: ^uint64(0)},
		{name: "Number above maximum", value: canonical.Number("9007199254740992")},
		{name: "Number below minimum", value: canonical.Number("-9007199254740992")},
		{name: "json.Number fraction", value: json.Number("1.0")},
	}
	if strconv.IntSize == 64 {
		maxInt := int64(^uint(0) >> 1)
		maxUint := ^uint(0)
		invalidNumbers = append(invalidNumbers,
			struct {
				name  string
				value any
			}{name: "int maximum overflow", value: int(maxInt)},
			struct {
				name  string
				value any
			}{name: "int minimum overflow", value: int(-maxInt - 1)},
			struct {
				name  string
				value any
			}{name: "uint maximum overflow", value: uint(maxUint)},
		)
	}
	for _, test := range invalidNumbers {
		t.Run(test.name, func(t *testing.T) {
			if _, err := canonical.Marshal(test.value); !errors.Is(err, canonical.ErrInvalidNumber) {
				t.Fatalf("error = %v, want ErrInvalidNumber", err)
			}
		})
	}
	for _, value := range []any{float64(1), float32(1), uintptr(1)} {
		if _, err := canonical.Marshal(value); err == nil {
			t.Errorf("unsupported numeric type %T accepted", value)
		}
	}

	for _, text := range []string{"0", "-1", "9007199254740991", "-9007199254740991"} {
		if err := canonical.ValidateNumber(text); err != nil {
			t.Errorf("ValidateNumber(%q): %v", text, err)
		}
		parsed, err := canonical.Parse([]byte(text))
		if err != nil || parsed != canonical.Number(text) {
			t.Errorf("Parse(%q) = %#v, %v", text, parsed, err)
		}
	}
	for _, text := range []string{"", "-0", "00", "01", "-01", "+1", "1.0", "1e0", " 1", "1 ", "9007199254740992", "-9007199254740992", "--1", "-", "0x1"} {
		if err := canonical.ValidateNumber(text); !errors.Is(err, canonical.ErrInvalidNumber) {
			t.Errorf("ValidateNumber(%q) error = %v", text, err)
		}
	}
	for _, text := range []string{"", "-0", "00", "01", "-01", "+1", "1.0", "1e0", "9007199254740992", "-9007199254740992", "--1", "-", "0x1"} {
		if _, err := canonical.Parse([]byte(text)); err == nil {
			t.Errorf("Parse accepted invalid restricted number %q", text)
		}
	}
	for _, raw := range []string{" 1", "1 "} {
		// Parse accepts legal JSON whitespace; the restricted Number lexeme and
		// Validate's exact canonical bytes are separate boundaries.
		if _, err := canonical.Parse([]byte(raw)); err != nil {
			t.Errorf("Parse rejected legal JSON whitespace around number %q: %v", raw, err)
		}
		if _, err := canonical.Validate([]byte(raw)); !errors.Is(err, canonical.ErrNonCanonical) {
			t.Errorf("Validate(%q) error = %v, want ErrNonCanonical", raw, err)
		}
	}
}

func TestIndependentParseEmptyBOMMultipleTopLevelAndDepth(t *testing.T) {
	for _, raw := range [][]byte{nil, {}, []byte(" "), []byte("\n\t")} {
		if _, err := canonical.Parse(raw); err == nil {
			t.Errorf("empty input %q accepted", raw)
		}
	}
	for _, raw := range []string{"null", "true", "0", `""`, "[]", "{}"} {
		if _, err := canonical.Parse([]byte(raw)); err != nil {
			t.Errorf("top-level scalar/container %q rejected: %v", raw, err)
		}
	}
	bom := append([]byte{0xef, 0xbb, 0xbf}, []byte("{}")...)
	if _, err := canonical.Parse(bom); !errors.Is(err, canonical.ErrNonCanonical) {
		t.Fatalf("BOM error = %v", err)
	}
	if _, err := canonical.Validate(bom); !errors.Is(err, canonical.ErrNonCanonical) {
		t.Fatalf("Validate BOM error = %v", err)
	}
	for _, raw := range []string{"{} {}", "{}[]", "null true", "0 1", `"a""b"`, "{} garbage"} {
		if _, err := canonical.Parse([]byte(raw)); err == nil {
			t.Errorf("multiple/top-level trailing input %q accepted", raw)
		}
		if _, err := canonical.Validate([]byte(raw)); err == nil {
			t.Errorf("Validate accepted multiple/top-level trailing input %q", raw)
		}
	}
	spaced := []byte(" \n{\"a\":1}\t")
	if _, err := canonical.Parse(spaced); err != nil {
		t.Fatalf("Parse rejected legal JSON whitespace: %v", err)
	}
	if _, err := canonical.Validate(spaced); !errors.Is(err, canonical.ErrNonCanonical) {
		t.Fatalf("Validate whitespace error = %v", err)
	}

	atLimit := []byte(strings.Repeat("[", 10000) + "0" + strings.Repeat("]", 10000))
	if _, err := canonical.Parse(atLimit); err != nil {
		t.Fatalf("depth 10000 rejected: %v", err)
	}
	if _, err := canonical.Validate(atLimit); err != nil {
		t.Fatalf("Validate depth 10000 rejected: %v", err)
	}
	overLimit := []byte(strings.Repeat("[", 10001) + "0" + strings.Repeat("]", 10001))
	if _, err := canonical.Parse(overLimit); err == nil {
		t.Fatal("depth 10001 accepted")
	}
	if _, err := canonical.Validate(overLimit); err == nil {
		t.Fatal("Validate depth 10001 accepted")
	}
}
