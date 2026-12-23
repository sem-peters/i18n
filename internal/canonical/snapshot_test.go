package canonical

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const fixtureExportHash = "sha256:43a67d4edce3aefa5e3703e0e82a4624693ecf7126a717a99ac8ae03420ecc7d"

func contractFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "contract", "fixtures", "canonical", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func referenceSnapshot(t *testing.T) Snapshot {
	t.Helper()
	hash, err := ExportStructureHash([]string{"en", "fr", "de"}, []string{"empty", "web"})
	if err != nil || hash != fixtureExportHash {
		t.Fatalf("export hash = %q, %v", hash, err)
	}
	return Snapshot{
		Target:         Target{Application: "acme", Environment: "prod"},
		RevisionVector: RevisionVector{ContentRevision: "42", StructureRevision: "7", ExportStructureHash: hash},
		Locales:        []string{"en", "fr", "de"},
		Namespaces: []Namespace{
			{Slug: "empty", Keys: []Key{}},
			{Slug: "web", Keys: []Key{
				{Key: "a.literal", Values: map[string]Value{"de": {Text: "", Present: true}, "en": {Text: "Hello", Present: true}, "fr": {Present: false}}, Revisions: map[string]string{"de": "2", "en": "1", "fr": "0"}},
				{Key: "all-missing", Values: map[string]Value{"de": {}, "en": {}, "fr": {}}, Revisions: map[string]string{"de": "0", "en": "0", "fr": "0"}},
				{Key: "unicode", Values: map[string]Value{"de": {}, "en": {Text: "Hello 🌍\r\n", Present: true}, "fr": {Text: "", Present: true}}, Revisions: map[string]string{"de": "0", "en": "3", "fr": "4"}},
			}},
		},
	}
}

func TestSnapshotGoldenMissingEmptyUnicodeAndDottedKey(t *testing.T) {
	raw := contractFixture(t, "snapshot-missing-empty-v1.json")
	snapshot, err := ParseSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := MarshalSnapshot(referenceSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, raw) {
		t.Fatalf("snapshot golden mismatch\n got: %s\nwant: %s", encoded, raw)
	}
	web := snapshot.Namespaces[1]
	if web.Keys[0].Key != "a.literal" || !web.Keys[0].Values["de"].Present || web.Keys[0].Values["de"].Text != "" || web.Keys[0].Values["fr"].Present {
		t.Fatalf("missing/empty/dotted state changed: %+v", web.Keys[0])
	}
	for locale, value := range web.Keys[1].Values {
		if value.Present {
			t.Errorf("all-null key %q is present", locale)
		}
	}
	if got := web.Keys[2].Values["en"]; !got.Present || got.Text != "Hello 🌍\r\n" {
		t.Fatalf("Unicode/CRLF changed: %+v", got)
	}
}

func TestSnapshotRejectsUnknownMissingAndIncompleteLocaleMaps(t *testing.T) {
	valid, err := MarshalSnapshot(referenceSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(valid)
	if err != nil {
		t.Fatal(err)
	}
	original := parsed.(Object)

	unknown := cloneObject(original)
	unknown["unknownField"] = 1
	raw, _ := Marshal(unknown)
	if _, err := ParseSnapshot(raw); !errors.Is(err, ErrUnknownField) {
		t.Fatalf("unknown field error = %v", err)
	}
	missing := cloneObject(original)
	delete(missing, "target")
	raw, _ = Marshal(missing)
	if _, err := ParseSnapshot(raw); !errors.Is(err, ErrMissingField) {
		t.Fatalf("missing field error = %v", err)
	}
	incomplete := cloneObject(original)
	namespaces := incomplete["namespaces"].([]any)
	web := namespaces[1].(Object)
	keys := web["keys"].([]any)
	first := keys[0].(Object)
	values := first["values"].(Object)
	delete(values, "fr")
	raw, _ = Marshal(incomplete)
	if _, err := ParseSnapshot(raw); !errors.Is(err, ErrSchema) {
		t.Fatalf("incomplete locale map error = %v", err)
	}
}

func cloneObject(input Object) Object {
	// Round-trip through the production parser so nested maps are independent.
	raw, err := Marshal(input)
	if err != nil {
		panic(err)
	}
	value, err := Parse(raw)
	if err != nil {
		panic(err)
	}
	return value.(Object)
}

func TestCanonicalInvalidFixtures(t *testing.T) {
	if _, err := Parse(contractFixture(t, "malformed-json-v1.json")); err == nil {
		t.Fatal("malformed JSON accepted")
	}
	if _, err := Parse(contractFixture(t, "duplicate-object-name-v1.json")); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("duplicate fixture error = %v", err)
	}
	if _, err := Parse(contractFixture(t, "noncanonical-number-v1.json")); !errors.Is(err, ErrInvalidNumber) {
		t.Fatalf("number fixture error = %v", err)
	}
	hexText := string(bytes.TrimSpace(contractFixture(t, "invalid-utf8-v1.hex")))
	raw, err := hex.DecodeString(hexText)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(raw); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("UTF-8 fixture error = %v", err)
	}
}

func TestSnapshotNDJSONGoldenAndHashes(t *testing.T) {
	raw := contractFixture(t, "snapshot-missing-empty-v1.ndjson")
	snapshot, hashes, err := ParseSnapshotNDJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if hashes.RecordCount != 4 || hashes.RepresentationSHA256 != SHA256(raw) {
		t.Fatalf("NDJSON hashes = %+v", hashes)
	}
	var output bytes.Buffer
	if err := WriteSnapshotNDJSON(context.Background(), &output, snapshot); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), raw) {
		t.Fatalf("NDJSON golden mismatch\n got: %s\nwant: %s", output.Bytes(), raw)
	}
	jsonRaw := contractFixture(t, "snapshot-missing-empty-v1.json")
	jsonSnapshot, err := ParseSnapshot(jsonRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !Equal(snapshot, jsonSnapshot) {
		t.Fatal("JSON and NDJSON snapshot semantics differ")
	}
}
