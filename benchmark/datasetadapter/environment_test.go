package datasetadapter

import (
	"context"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

const environmentGoldenExportHash = "sha256:9479a81c9daceff91361cd80eeb95a207c0acf914aed5adfedee30d42188a7a9"

func environmentFixtureValues() []dataset.Value {
	return []dataset.Value{
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "fr", Present: true, Revision: "4", Value: ""},
		{Application: "acme", Environment: "prod", Namespace: "admin", Key: "a.literal", Locale: "fr", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "en", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "en", Present: true, Revision: "3", Value: "Hello 🌍\r\n"},
		{Application: "acme", Environment: "prod", Namespace: "admin", Key: "a.literal", Locale: "en", Present: true, Revision: "1", Value: "Hello"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "fr", Present: false, Revision: "0"},
	}
}

func TestEnvironmentCJSONSnapshotGolden(t *testing.T) {
	snapshot, err := BuildCJSONEnvironmentSnapshot("acme", "prod", []string{"en", "fr"}, []string{"web", "admin"}, environmentFixtureValues(), CJSONSnapshotOptions{ContentRevision: "42", StructureRevision: "7"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Namespace != nil || snapshot.RevisionVector.ExportStructureHash != environmentGoldenExportHash {
		t.Fatalf("environment scope/export hash = %v/%q, want nil/%q", snapshot.Namespace, snapshot.RevisionVector.ExportStructureHash, environmentGoldenExportHash)
	}
	view, validation, err := NewCJSONView(context.Background(), snapshot, CJSONFormatJSON)
	if err != nil || !validation.Valid {
		t.Fatalf("environment canonical view rejected: %+v, %v", validation, err)
	}
	want := `{"kind":"snapshot","locales":["en","fr"],"namespace":null,"namespaces":[{"keys":[{"key":"a.literal","revisions":{"en":"1","fr":"0"},"values":{"en":"Hello","fr":null}}],"slug":"admin"},{"keys":[{"key":"all-null","revisions":{"en":"0","fr":"0"},"values":{"en":null,"fr":null}},{"key":"unicode","revisions":{"en":"3","fr":"4"},"values":{"en":"Hello 🌍\r\n","fr":""}}],"slug":"web"}],"revisionVector":{"contentRevision":"42","exportStructureHash":"` + environmentGoldenExportHash + `","structureRevision":"7"},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	if string(view.Body) != want {
		t.Fatalf("environment golden mismatch\n got: %s\nwant: %s", view.Body, want)
	}
	parsed, err := canonical.ParseSnapshot(view.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Namespaces) != 2 || parsed.Namespaces[0].Slug != "admin" || parsed.Namespaces[1].Slug != "web" {
		t.Fatalf("namespace order changed: %+v", parsed.Namespaces)
	}
	adminValue := parsed.Namespaces[0].Keys[0].Values["fr"]
	unicodeKey := parsed.Namespaces[1].Keys[1]
	if adminValue.Present || unicodeKey.Values["fr"].Present != true || unicodeKey.Values["fr"].Text != "" ||
		unicodeKey.Values["en"].Text != "Hello 🌍\r\n" || unicodeKey.Revisions["en"] != "3" || unicodeKey.Revisions["fr"] != "4" {
		t.Fatalf("null/empty/Unicode/revision semantics changed: %+v", parsed.Namespaces)
	}
	for _, value := range parsed.Namespaces[1].Keys[0].Values {
		if value.Present {
			t.Fatal("all-null key gained a present value")
		}
	}
}

func TestEnvironmentCJSONSnapshotMissingEmptyAndHashCoverage(t *testing.T) {
	values := environmentFixtureValues()
	missingLocale := make([]dataset.Value, 0, len(values)-1)
	for _, value := range values {
		if value.Namespace == "web" && value.Key == "unicode" && value.Locale == "fr" {
			continue
		}
		missingLocale = append(missingLocale, value)
	}
	if _, err := BuildCJSONEnvironmentSnapshot("acme", "prod", []string{"en", "fr"}, []string{"admin", "web"}, missingLocale, CJSONSnapshotOptions{}); err == nil {
		t.Fatal("key with an omitted locale was accepted")
	}
	if _, err := BuildCJSONEnvironmentSnapshot("acme", "prod", []string{"en", "fr"}, []string{"web"}, values, CJSONSnapshotOptions{}); err == nil {
		t.Fatal("value in an undeclared namespace was accepted")
	}
	if _, err := BuildCJSONEnvironmentSnapshot("acme", "prod", []string{"en", "fr"}, []string{"admin", "web"}, values, CJSONSnapshotOptions{ExportStructureHash: canonical.SHA256([]byte("wrong"))}); err == nil {
		t.Fatal("wrong environment export-structure hash was accepted")
	}
	withEmpty, err := BuildCJSONEnvironmentSnapshot("acme", "prod", []string{"en", "fr"}, []string{"web", "empty", "admin"}, values, CJSONSnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(withEmpty.Namespaces) != 3 || withEmpty.Namespaces[0].Slug != "admin" || withEmpty.Namespaces[1].Slug != "empty" || len(withEmpty.Namespaces[1].Keys) != 0 {
		t.Fatalf("declared empty namespace was not preserved: %+v", withEmpty.Namespaces)
	}
	if _, _, err := NewCJSONView(context.Background(), withEmpty, CJSONFormatNDJSON); err != nil {
		t.Fatalf("empty declared namespace did not survive NDJSON encoding: %v", err)
	}
}

func TestEnvironmentCJSONSnapshotGeneratorView(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	view, err := generator.Environment(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	options := CJSONSnapshotOptions{ContentRevision: "9", StructureRevision: "4"}
	actual, err := EnvironmentCJSONSnapshot(ctx, view, options)
	if err != nil {
		t.Fatal(err)
	}
	var values []dataset.Value
	if err := view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		values = append(values, value)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	expected, err := BuildCJSONEnvironmentSnapshot(view.Application(), view.Environment(), []string{"en", "de", "fr"}, []string{"ns000", "ns001"}, values, options)
	if err != nil {
		t.Fatal(err)
	}
	if !canonical.Equal(actual, expected) || actual.Namespace != nil || len(actual.Namespaces) != 2 {
		t.Fatalf("generator environment conversion differs: actual=%+v expected=%+v", actual, expected)
	}
	count := 0
	for _, namespace := range actual.Namespaces {
		for _, key := range namespace.Keys {
			count += len(key.Values)
		}
	}
	if count != 18 {
		t.Fatalf("environment value count = %d, want 18", count)
	}
}
