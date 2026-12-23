package dataset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestEnvironmentJSONDeterministicNonProductMetadataAndCounts(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	view, err := g.Environment(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if view.Application() != "app01" || view.Environment() != "development" || view.NamespaceCount() != 2 || view.KeyCount() != 6 || view.Count() != 18 {
		t.Fatalf("wrong environment view: %q/%q %d/%d/%d", view.Application(), view.Environment(), view.NamespaceCount(), view.KeyCount(), view.Count())
	}
	first, err := view.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := view.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) || !json.Valid(first) || bytes.HasSuffix(first, []byte("\n")) {
		t.Fatal("environment JSON is not deterministic valid compact JSON")
	}
	var envelope struct {
		SchemaVersion    string          `json:"schema_version"`
		DatasetVersion   string          `json:"dataset_schema_version"`
		Profile          ProfileMetadata `json:"profile"`
		Seed             string          `json:"seed"`
		Format           string          `json:"format"`
		Compliance       string          `json:"compliance"`
		ProductCanonical bool            `json:"product_canonical_json"`
		CJSONV1          bool            `json:"cjson_v1_compliant"`
		Application      string          `json:"application"`
		Environment      string          `json:"environment"`
		NamespaceCount   int64           `json:"namespace_count"`
		KeyCount         int64           `json:"key_count"`
		ValueCount       int64           `json:"value_count"`
		Locales          []string        `json:"locales"`
		Namespaces       []struct {
			Namespace    string `json:"namespace"`
			Translations []struct {
				Key      string `json:"key"`
				Locale   string `json:"locale"`
				Present  bool   `json:"present"`
				Revision string `json:"revision"`
				Value    string `json:"value"`
			} `json:"translations"`
		} `json:"namespaces"`
	}
	if err := json.Unmarshal(first, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.SchemaVersion != EnvironmentJSONSchemaVersion || envelope.DatasetVersion != GeneratorSchemaVersion ||
		envelope.Profile != DefaultProfile() || envelope.Seed != DefaultSeed || envelope.Format != "benchmark-json" ||
		envelope.Compliance != BenchmarkJSONCompliance || envelope.ProductCanonical || envelope.CJSONV1 ||
		envelope.Application != "app01" || envelope.Environment != "development" || envelope.NamespaceCount != 2 ||
		envelope.KeyCount != 6 || envelope.ValueCount != 18 || !reflect.DeepEqual(envelope.Locales, []string{"en", "de", "fr"}) {
		t.Fatalf("wrong environment metadata: %+v", envelope)
	}
	translationCount := 0
	for _, namespace := range envelope.Namespaces {
		translationCount += len(namespace.Translations)
		for _, translation := range namespace.Translations {
			if !translation.Present || translation.Revision != "1" || translation.Value == "" {
				t.Errorf("invalid translation: %+v", translation)
			}
		}
	}
	if translationCount != 18 {
		t.Fatalf("translation count = %d", translationCount)
	}
	var streamed []Value
	if err := view.Stream(context.Background(), SinkFunc(func(_ context.Context, value Value) error {
		streamed = append(streamed, value)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if len(streamed) != 18 {
		t.Fatalf("Stream count = %d", len(streamed))
	}
}

func TestReferenceEnvironmentViewArithmeticWithoutGeneration(t *testing.T) {
	g := mustGenerator(t, ReferenceShape, DefaultSeed)
	view, err := g.Environment(24, 3)
	if err != nil {
		t.Fatal(err)
	}
	if view.NamespaceCount() != 50 || view.KeyCount() != 10000 || view.Count() != 200000 || view.Environment() != "production" {
		t.Fatalf("reference environment view = %d/%d/%d/%q", view.NamespaceCount(), view.KeyCount(), view.Count(), view.Environment())
	}
}

func TestEnvironmentViewCancellationAndErrors(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	view, err := g.Environment(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err = view.Stream(ctx, SinkFunc(func(context.Context, Value) error { calls++; return nil }))
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-canceled Stream error = %v, calls = %d", err, calls)
	}
	if err := view.WriteJSON(context.Background(), nil); err == nil {
		t.Fatal("nil JSON writer unexpectedly accepted")
	}
	for _, indices := range [][2]int{{-1, 0}, {0, -1}, {SmokeShape.Applications, 0}, {0, SmokeShape.Environments}} {
		if _, err := g.Environment(indices[0], indices[1]); !errors.Is(err, ErrInvalidIndex) {
			t.Errorf("Environment(%d,%d) error = %v", indices[0], indices[1], err)
		}
	}
}
