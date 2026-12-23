package dataset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestNamespaceJSONDeterministicNonProductMetadataAndCounts(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	view, err := g.Namespace(1, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	first, err := view.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := view.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) || bytes.HasSuffix(first, []byte("\n")) || !json.Valid(first) {
		t.Fatal("namespace JSON is not deterministic compact valid JSON")
	}
	var streamed bytes.Buffer
	if err := view.WriteJSON(context.Background(), &streamed); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, streamed.Bytes()) {
		t.Fatal("JSON and WriteJSON bytes differ")
	}
	var envelope struct {
		SchemaVersion        string          `json:"schema_version"`
		DatasetSchemaVersion string          `json:"dataset_schema_version"`
		Profile              ProfileMetadata `json:"profile"`
		Seed                 string          `json:"seed"`
		Format               string          `json:"format"`
		Compliance           string          `json:"compliance"`
		ProductCanonical     bool            `json:"product_canonical_json"`
		CJSONV1              bool            `json:"cjson_v1_compliant"`
		InitialRevision      string          `json:"initial_value_revision"`
		Application          string          `json:"application"`
		Environment          string          `json:"environment"`
		Namespace            string          `json:"namespace"`
		KeyCount             int64           `json:"key_count"`
		ValueCount           int64           `json:"value_count"`
		Locales              []string        `json:"locales"`
		Translations         []struct {
			Key      string `json:"key"`
			Locale   string `json:"locale"`
			Present  bool   `json:"present"`
			Revision string `json:"revision"`
			Value    string `json:"value"`
		} `json:"translations"`
	}
	if err := json.Unmarshal(first, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.SchemaVersion != NamespaceJSONSchemaVersion || envelope.DatasetSchemaVersion != GeneratorSchemaVersion ||
		envelope.Profile != DefaultProfile() || envelope.Seed != DefaultSeed || envelope.Format != "benchmark-json" ||
		envelope.Compliance != BenchmarkJSONCompliance || envelope.ProductCanonical || envelope.CJSONV1 || envelope.InitialRevision != "1" {
		t.Fatalf("wrong namespace metadata: %+v", envelope)
	}
	if envelope.Application != "app01" || envelope.Environment != "development" || envelope.Namespace != "ns001" ||
		envelope.KeyCount != 3 || envelope.ValueCount != 9 || !reflect.DeepEqual(envelope.Locales, []string{"en", "de", "fr"}) {
		t.Fatalf("wrong namespace scope/locales: %+v", envelope)
	}
	if len(envelope.Translations) != 9 {
		t.Fatalf("translation count = %d", len(envelope.Translations))
	}
	for _, translation := range envelope.Translations {
		if !translation.Present || translation.Revision != "1" || translation.Value == "" {
			t.Errorf("invalid translation: %+v", translation)
		}
	}
	bySlug, err := g.NamespaceBySlug("app01", "development", "ns001")
	if err != nil {
		t.Fatal(err)
	}
	bySlugJSON, err := bySlug.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, bySlugJSON) {
		t.Fatal("index and slug namespace views differ")
	}
}

func TestReferenceNamespaceViewHasFourThousandValues(t *testing.T) {
	g := mustGenerator(t, ReferenceShape, DefaultSeed)
	view, err := g.Namespace(24, 3, 49)
	if err != nil {
		t.Fatal(err)
	}
	if view.Count() != 4000 || view.KeyCount() != 200 || view.Environment() != "production" {
		t.Fatalf("reference view counts/scope = %d/%d/%q", view.Count(), view.KeyCount(), view.Environment())
	}
	values, err := view.Values(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 4000 {
		t.Fatalf("reference view returned %d values", len(values))
	}
}

func TestDeterministicJSONStringEscaping(t *testing.T) {
	input := "<&>\"\\\b\f\n\r\t\x00\x01é\u2028"
	encoded, err := appendJSONString(nil, input)
	if err != nil {
		t.Fatal(err)
	}
	want := `"<&>\"\\\b\f\n\r\t\u0000\u0001é` + "\u2028" + `"`
	if string(encoded) != want || !json.Valid(encoded) {
		t.Fatalf("encoded string = %q, want %q", encoded, want)
	}
	if _, err := appendJSONString(nil, string([]byte{0xff})); err == nil {
		t.Fatal("invalid UTF-8 unexpectedly accepted")
	}
}

type errorWriter struct{ err error }

func (w errorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestNamespaceJSONCancellationAndErrors(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	view, err := g.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var output bytes.Buffer
	if err := view.WriteJSON(ctx, &output); !errors.Is(err, context.Canceled) || output.Len() != 0 {
		t.Fatalf("pre-canceled WriteJSON error = %v, bytes = %d", err, output.Len())
	}
	sentinel := errors.New("write failed")
	if err := view.WriteJSON(context.Background(), errorWriter{err: sentinel}); !errors.Is(err, sentinel) {
		t.Fatalf("writer error = %v", err)
	}
	if _, err := g.NamespaceBySlug("APP-00", "development", "ns000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown slug error = %v", err)
	}
}
