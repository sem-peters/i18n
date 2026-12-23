package smoke

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
	"github.com/sempeters/i18n/internal/canonical"
)

const smokeCJSONTestExportHash = "sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91"

func smokeCJSONValues() []dataset.Value {
	return []dataset.Value{
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "en", Present: true, Revision: "3", Value: "Hello 🌍\r\n"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "a.literal", Locale: "fr", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "en", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "fr", Present: true, Revision: "4", Value: ""},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "a.literal", Locale: "en", Present: true, Revision: "1", Value: "Hello"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "fr", Present: false, Revision: "0"},
	}
}

func smokeCJSONSnapshot(t *testing.T, values []dataset.Value) canonical.Snapshot {
	t.Helper()
	snapshot, err := datasetadapter.BuildCJSONNamespaceSnapshot(
		"acme", "prod", "web", []string{"en", "fr"}, values,
		datasetadapter.CJSONSnapshotOptions{ContentRevision: "42", StructureRevision: "7"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.RevisionVector.ExportStructureHash != smokeCJSONTestExportHash {
		t.Fatalf("export structure hash = %q", snapshot.RevisionVector.ExportStructureHash)
	}
	return snapshot
}

func smokeCJSONRead(t *testing.T) (CJSONReadView, canonical.Snapshot) {
	t.Helper()
	snapshot := smokeCJSONSnapshot(t, smokeCJSONValues())
	read, err := EncodeCJSONReadView(context.Background(), snapshot, int64(len(smokeCJSONValues())))
	if err != nil {
		t.Fatal(err)
	}
	return read, snapshot
}

func TestCJSONReadViewGoldenAndValueSemantics(t *testing.T) {
	read, snapshot := smokeCJSONRead(t)
	want := `{"kind":"snapshot","locales":["en","fr"],"namespace":"web","namespaces":[{"keys":[{"key":"a.literal","revisions":{"en":"1","fr":"0"},"values":{"en":"Hello","fr":null}},{"key":"all-null","revisions":{"en":"0","fr":"0"},"values":{"en":null,"fr":null}},{"key":"unicode","revisions":{"en":"3","fr":"4"},"values":{"en":"Hello 🌍\r\n","fr":""}}],"slug":"web"}],"revisionVector":{"contentRevision":"42","exportStructureHash":"` + smokeCJSONTestExportHash + `","structureRevision":"7"},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	if string(read.View.Body) != want {
		t.Fatalf("canonical JSON golden mismatch\n got: %s\nwant: %s", read.View.Body, want)
	}
	if read.View.MediaType != datasetadapter.CJSONViewMediaType || read.View.ContentEncoding != runner.EncodingIdentity {
		t.Fatalf("media type/encoding = %q/%q", read.View.MediaType, read.View.ContentEncoding)
	}
	if read.View.MediaType != runner.CanonicalMediaType {
		t.Fatalf("product/runner media types differ: %q != %q", read.View.MediaType, runner.CanonicalMediaType)
	}
	exactHash := canonical.SHA256(read.View.Body)
	if read.View.PayloadSHA256 != exactHash || read.View.RepresentationSHA256 != exactHash ||
		read.View.ByteCount != int64(len(read.View.Body)) || read.View.RecordCount != 1 {
		t.Fatalf("exact-byte metadata = %+v, want hash %q", read.View, exactHash)
	}
	if read.ObservedValues != 6 || read.PresentValues != 3 || read.NonEmptyValues != 2 ||
		read.InitialRevisionValues != 1 || read.NonInitialRevisionValues != 5 ||
		read.AllPresentNonEmpty || read.AllInitialRevision {
		t.Fatalf("observed value/revision semantics = %+v", read)
	}
	keys := read.Snapshot.Namespaces[0].Keys
	if keys[0].Values["fr"].Present || keys[0].Revisions["fr"] != "0" ||
		!keys[2].Values["fr"].Present || keys[2].Values["fr"].Text != "" ||
		keys[2].Values["en"].Text != "Hello 🌍\r\n" || keys[2].Revisions["en"] != "3" || keys[2].Revisions["fr"] != "4" {
		t.Fatalf("null/empty/Unicode/revision semantics changed: %+v", keys)
	}
	for _, key := range keys[1:2] {
		for _, value := range key.Values {
			if value.Present {
				t.Fatalf("all-null key gained a present value: %+v", key)
			}
		}
	}
	if read.Snapshot.RevisionVector.ContentRevision != "42" || read.Snapshot.RevisionVector.StructureRevision != "7" ||
		!strings.HasPrefix(read.ETag.Strong, `"v1-`) {
		t.Fatalf("revision vector/ETag = %+v/%+v", read.Snapshot.RevisionVector, read.ETag)
	}
	validation, err := datasetadapter.ValidateCJSONView(read.View, snapshot, read.View.Evidence)
	if err != nil || !validation.Valid {
		t.Fatalf("valid read rejected: %+v, %v", validation, err)
	}

	result := newCJSONResult(read, time.Now())
	if result.Format != runner.FormatCanonicalJSON || result.ContentEncoding != runner.EncodingIdentity ||
		result.PayloadSHA256 != exactHash || result.BytesReceived != int64(len(want)) || result.ValueCount != 6 || result.AllPresentNonEmpty {
		t.Fatalf("runner result changed CJSON semantics: %+v", result)
	}
	if result.Evidence["media_type"] != runner.CanonicalMediaType ||
		result.Evidence["representation_sha256"] != exactHash ||
		result.Evidence["content_revision"] != "42" || result.Evidence["structure_revision"] != "7" ||
		result.Evidence["present_values"] != "3" || result.Evidence["non_empty_values"] != "2" ||
		result.Evidence["initial_revision_values"] != "1" || result.Evidence["non_initial_revision_values"] != "5" ||
		result.Evidence["etag"] != read.ETag.Strong {
		t.Fatalf("runner evidence changed CJSON metadata: %+v", result.Evidence)
	}
}

func TestCJSONReadViewRejectsMetadataAndByteTampering(t *testing.T) {
	read, snapshot := smokeCJSONRead(t)
	tests := []struct {
		name   string
		mutate func(*datasetadapter.CJSONView)
	}{
		{name: "exact bytes", mutate: func(view *datasetadapter.CJSONView) {
			view.Body = append(append([]byte(nil), view.Body...), '\n')
		}},
		{name: "media type", mutate: func(view *datasetadapter.CJSONView) { view.MediaType = "application/json" }},
		{name: "identity encoding", mutate: func(view *datasetadapter.CJSONView) { view.ContentEncoding = "gzip" }},
		{name: "payload hash", mutate: func(view *datasetadapter.CJSONView) {
			view.PayloadSHA256 = "sha256:" + strings.Repeat("0", 64)
		}},
		{name: "representation hash", mutate: func(view *datasetadapter.CJSONView) {
			view.RepresentationSHA256 = "sha256:" + strings.Repeat("0", 64)
		}},
		{name: "structured evidence", mutate: func(view *datasetadapter.CJSONView) {
			view.Evidence.CodecConformance = "forged"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tampered := read.View
			test.mutate(&tampered)
			validation, err := datasetadapter.ValidateCJSONView(tampered, snapshot, tampered.Evidence)
			if err == nil && validation.Valid {
				t.Fatalf("tampering accepted: %+v", validation)
			}
		})
	}
	tamperedHash := read.View
	tamperedHash.RepresentationSHA256 = "sha256:" + strings.Repeat("0", 64)
	if _, _, err := datasetadapter.CJSONViewETag(tamperedHash); err == nil {
		t.Fatal("ETag accepted a stale representation hash")
	}
}

func TestCJSONReadViewSemanticTampering(t *testing.T) {
	original, originalSnapshot := smokeCJSONRead(t)
	tests := []struct {
		name           string
		mutate         func(*dataset.Value)
		wantPresent    int64
		wantNonEmpty   int64
		wantInitial    int64
		wantNonInitial int64
	}{
		{name: "value", mutate: func(value *dataset.Value) { value.Value = "tampered" }, wantPresent: 3, wantNonEmpty: 2, wantInitial: 1, wantNonInitial: 5},
		{name: "revision", mutate: func(value *dataset.Value) { value.Revision = "1" }, wantPresent: 3, wantNonEmpty: 2, wantInitial: 2, wantNonInitial: 4},
		{name: "empty", mutate: func(value *dataset.Value) { value.Value = "" }, wantPresent: 3, wantNonEmpty: 1, wantInitial: 1, wantNonInitial: 5},
		{name: "missing", mutate: func(value *dataset.Value) {
			value.Present = false
			value.Value = ""
			value.Revision = "0"
		}, wantPresent: 2, wantNonEmpty: 1, wantInitial: 1, wantNonInitial: 5},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := smokeCJSONValues()
			test.mutate(&values[0])
			changedSnapshot := smokeCJSONSnapshot(t, values)
			changed, err := EncodeCJSONReadView(context.Background(), changedSnapshot, int64(len(values)))
			if err != nil {
				t.Fatalf("valid changed representation rejected: %v", err)
			}
			if bytes.Equal(changed.View.Body, original.View.Body) || changed.View.PayloadSHA256 == original.View.PayloadSHA256 ||
				changed.View.RepresentationSHA256 == original.View.RepresentationSHA256 || changed.ETag.Strong == original.ETag.Strong {
				t.Fatal("semantic tampering did not change exact bytes, hashes, and ETag")
			}
			if changed.PresentValues != test.wantPresent || changed.NonEmptyValues != test.wantNonEmpty ||
				changed.InitialRevisionValues != test.wantInitial || changed.NonInitialRevisionValues != test.wantNonInitial {
				t.Fatalf("changed observations = %+v", changed)
			}
			if !canonical.Equal(changed.Snapshot, changedSnapshot) {
				t.Fatal("fresh parse differs from changed source semantics")
			}
			validation, err := datasetadapter.ValidateCJSONView(changed.View, originalSnapshot, original.View.Evidence)
			if err == nil && validation.Valid {
				t.Fatal("changed values/revisions validated as the original snapshot")
			}
		})
	}
}

func newSmokeTargetWithHasher(t *testing.T, hasher datasetadapter.Hasher, options CJSONSnapshotOptions) (*dataset.Generator, *datasetadapter.Factory, *Target) {
	t.Helper()
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := datasetadapter.NewFactory(datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeSmoke, Hasher: hasher,
		IDs: datasetadapter.SyntheticIDGenerator{Seed: validation.ContentFingerprint},
	})
	if err != nil {
		t.Fatal(err)
	}
	precompute, err := factory.Precompute(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if precompute.ProductAPISchemaEvidence != "" {
		t.Fatalf("synthetic hasher claimed product API schema evidence: %q", precompute.ProductAPISchemaEvidence)
	}
	target, err := NewTargetWithCJSONOptions(generator, "sqlite", factory.DatasetIdentity(), NewHub(), options)
	if err != nil {
		t.Fatal(err)
	}
	return generator, factory, target
}

type smokeCJSONValueCoordinate struct {
	namespace string
	key       string
	locale    string
}

func assertCJSONValuesMatchDataset(t *testing.T, read CJSONReadView, values []dataset.Value) {
	t.Helper()
	actual := make(map[smokeCJSONValueCoordinate]dataset.Value, read.ObservedValues)
	for _, namespace := range read.Snapshot.Namespaces {
		for _, key := range namespace.Keys {
			for locale, value := range key.Values {
				text := value.Text
				if !value.Present {
					text = ""
				}
				actual[smokeCJSONValueCoordinate{namespace: namespace.Slug, key: key.Key, locale: locale}] = dataset.Value{
					Application: read.Snapshot.Target.Application, Environment: read.Snapshot.Target.Environment,
					Namespace: namespace.Slug, Key: key.Key, Locale: locale, Present: value.Present,
					Revision: key.Revisions[locale], Value: text,
				}
			}
		}
	}
	if len(actual) != len(values) {
		t.Fatalf("CJSON value count = %d, want %d", len(actual), len(values))
	}
	for _, expected := range values {
		if !expected.Present {
			expected.Value = ""
		}
		coordinate := smokeCJSONValueCoordinate{namespace: expected.Namespace, key: expected.Key, locale: expected.Locale}
		observed, exists := actual[coordinate]
		if !exists || observed != expected {
			t.Fatalf("CJSON value %+v = %+v (present %t), want %+v", coordinate, observed, exists, expected)
		}
	}
}

func TestTargetCJSONRequestResponseContract(t *testing.T) {
	ctx := context.Background()
	generator, factory, target := newSmokeTargetWithHasher(t, CJSONHasher{}, CJSONSnapshotOptions{})
	adapter := CJSONAdapter{}
	for _, operation := range []runner.Operation{runner.OperationNamespaceRead, runner.OperationFullEnvironmentRead} {
		t.Run(string(operation), func(t *testing.T) {
			request, err := factory.NewRequest(ctx, operation, 0)
			if err != nil {
				t.Fatal(err)
			}
			if request.Format != runner.FormatCanonicalJSON || request.ContentEncoding != runner.EncodingIdentity ||
				!strings.HasPrefix(request.ExpectedPayloadSHA256, "sha256:") {
				t.Fatalf("canonical request = %+v", request)
			}
			var read CJSONReadView
			var benchmarkBody []byte
			var sourceValues []dataset.Value
			switch operation {
			case runner.OperationNamespaceRead:
				view, err := generator.NamespaceBySlug(request.Application, request.Environment, request.Namespace)
				if err != nil {
					t.Fatal(err)
				}
				read, err = adapter.NamespaceCJSONView(ctx, view)
				if err != nil {
					t.Fatal(err)
				}
				sourceValues, err = view.Values(ctx)
				if err != nil {
					t.Fatal(err)
				}
				benchmarkBody, err = view.JSON(ctx)
				if err != nil {
					t.Fatal(err)
				}
			case runner.OperationFullEnvironmentRead:
				view, err := target.environmentBySlug(request.Application, request.Environment)
				if err != nil {
					t.Fatal(err)
				}
				read, err = adapter.EnvironmentCJSONView(ctx, view)
				if err != nil {
					t.Fatal(err)
				}
				err = view.ForEach(ctx, func(value dataset.Value) error {
					sourceValues = append(sourceValues, value)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				benchmarkBody, err = view.JSON(ctx)
				if err != nil {
					t.Fatal(err)
				}
			}
			assertCJSONValuesMatchDataset(t, read, sourceValues)
			if operation == runner.OperationNamespaceRead &&
				(read.Snapshot.Namespace == nil || *read.Snapshot.Namespace != request.Namespace) {
				t.Fatalf("namespace CJSON scope = %v, want %q", read.Snapshot.Namespace, request.Namespace)
			}
			if operation == runner.OperationFullEnvironmentRead && read.Snapshot.Namespace != nil {
				t.Fatalf("whole-environment CJSON has namespace scope %q", *read.Snapshot.Namespace)
			}
			if strings.Join(read.Snapshot.Locales, ",") != strings.Join(generator.Shape().LocaleSlugs(), ",") {
				t.Fatalf("CJSON locales = %q, want normative %q", read.Snapshot.Locales, generator.Shape().LocaleSlugs())
			}
			exactHash := canonical.SHA256(read.View.Body)
			if request.ExpectedPayloadSHA256 != exactHash || read.View.PayloadSHA256 != exactHash || read.View.RepresentationSHA256 != exactHash {
				t.Fatalf("request/adapter exact-byte hashes differ: request=%q read=%+v want=%q", request.ExpectedPayloadSHA256, read.View, exactHash)
			}
			if bytes.Equal(read.View.Body, benchmarkBody) {
				t.Fatal("product canonical path emitted benchmark JSON bytes")
			}
			benchmarkDigest := sha256.Sum256(benchmarkBody)
			if request.ExpectedPayloadSHA256 == hex.EncodeToString(benchmarkDigest[:]) {
				t.Fatal("canonical request retained the benchmark JSON hash")
			}

			result, err := target.Do(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if result.Format != runner.FormatCanonicalJSON || result.ContentEncoding != runner.EncodingIdentity ||
				result.PayloadSHA256 != request.ExpectedPayloadSHA256 || result.ValueCount != request.ExpectedValueCount ||
				result.AllPresentNonEmpty != request.ExpectAllPresentNonEmpty || !result.AllPresentNonEmpty ||
				result.BytesReceived != int64(len(read.View.Body)) {
				t.Fatalf("target/result contract = request %+v, result %+v", request, result)
			}
			if result.Evidence["media_type"] != datasetadapter.CJSONViewMediaType ||
				result.Evidence["representation_sha256"] != read.View.RepresentationSHA256 ||
				result.Evidence["content_revision"] != "1" || result.Evidence["structure_revision"] != "1" ||
				result.Evidence["export_structure_hash"] != read.Snapshot.RevisionVector.ExportStructureHash ||
				result.Evidence["etag"] != read.ETag.Strong || result.Evidence["all_initial_revision"] != "true" ||
				result.Evidence["initial_revision_values"] != strconv.FormatInt(request.ExpectedValueCount, 10) ||
				result.Evidence["non_initial_revision_values"] != "0" ||
				result.Evidence["present_values"] != strconv.FormatInt(request.ExpectedValueCount, 10) ||
				result.Evidence["non_empty_values"] != strconv.FormatInt(request.ExpectedValueCount, 10) ||
				result.Evidence["read_view_confirmed"] != "true" {
				t.Fatalf("target evidence = %+v, read = %+v", result.Evidence, read)
			}
			if result.ServerTiming == nil || !result.ServerTiming.Synthetic {
				t.Fatal("synthetic target timing was marked as real server evidence")
			}
		})
	}
}

func TestTargetCJSONRevisionOptionsMatchFactory(t *testing.T) {
	ctx := context.Background()
	options := CJSONSnapshotOptions{ContentRevision: "42", StructureRevision: "7"}
	hasher := CJSONHasher{Adapter: CJSONAdapter{Options: options}}
	_, factory, target := newSmokeTargetWithHasher(t, hasher, options)
	request, err := factory.NewRequest(ctx, runner.OperationNamespaceRead, 0)
	if err != nil {
		t.Fatal(err)
	}
	result, err := target.Do(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if result.PayloadSHA256 != request.ExpectedPayloadSHA256 || result.Evidence["content_revision"] != "42" ||
		result.Evidence["structure_revision"] != "7" || result.Evidence["all_initial_revision"] != "true" {
		t.Fatalf("coherent revision options were not preserved: request=%+v result=%+v", request, result)
	}
}

func TestTargetBenchmarkJSONRemainsNonProduct(t *testing.T) {
	ctx := context.Background()
	generator, _, target := newSmokeTargetWithHasher(t, datasetadapter.BenchmarkHasher{}, CJSONSnapshotOptions{})
	for _, operation := range []runner.Operation{runner.OperationNamespaceRead, runner.OperationFullEnvironmentRead} {
		t.Run(string(operation), func(t *testing.T) {
			request := runner.Request{
				Operation: operation, Application: "app00", Environment: "development", Namespace: "ns000",
				Format: runner.FormatBenchmarkJSON, ContentEncoding: runner.EncodingIdentity, ExpectAllPresentNonEmpty: true,
			}
			var body []byte
			var err error
			switch operation {
			case runner.OperationNamespaceRead:
				view, viewErr := generator.NamespaceBySlug(request.Application, request.Environment, request.Namespace)
				if viewErr != nil {
					t.Fatal(viewErr)
				}
				request.ExpectedValueCount = view.Count()
				body, err = view.JSON(ctx)
			case runner.OperationFullEnvironmentRead:
				view, viewErr := generator.Environment(0, 0)
				if viewErr != nil {
					t.Fatal(viewErr)
				}
				request.Namespace = ""
				request.ExpectedValueCount = view.Count()
				body, err = view.JSON(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(body)
			request.ExpectedPayloadSHA256 = hex.EncodeToString(digest[:])
			result, err := target.Do(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if result.Format != runner.FormatBenchmarkJSON || result.Format == runner.FormatCanonicalJSON ||
				result.ContentEncoding != runner.EncodingIdentity || result.PayloadSHA256 != request.ExpectedPayloadSHA256 ||
				result.ValueCount != request.ExpectedValueCount || !result.AllPresentNonEmpty || result.BytesReceived != int64(len(body)) {
				t.Fatalf("benchmark result was mislabeled or changed: %+v", result)
			}
			if result.Evidence["media_type"] != "application/json" ||
				result.Evidence["representation_sha256"] != request.ExpectedPayloadSHA256 ||
				result.Evidence["acceptance_mode"] != string(dataset.ReadViewBenchmarkOnly) ||
				result.Evidence["product_canonical_json"] != "false" {
				t.Fatalf("benchmark evidence = %+v", result.Evidence)
			}
		})
	}
}

func TestTargetRejectsAmbiguousReadContract(t *testing.T) {
	ctx := context.Background()
	_, _, target := newSmokeTargetWithHasher(t, CJSONHasher{}, CJSONSnapshotOptions{})
	base := runner.Request{
		Operation: runner.OperationNamespaceRead, Application: "app00", Environment: "development", Namespace: "ns000",
		Format: runner.FormatCanonicalJSON, ContentEncoding: runner.EncodingIdentity,
	}
	tests := []struct {
		name   string
		mutate func(*runner.Request)
	}{
		{name: "missing format", mutate: func(request *runner.Request) { request.Format = "" }},
		{name: "unknown format", mutate: func(request *runner.Request) { request.Format = "json" }},
		{name: "canonical gzip", mutate: func(request *runner.Request) { request.ContentEncoding = "gzip" }},
		{name: "benchmark gzip", mutate: func(request *runner.Request) {
			request.Format = runner.FormatBenchmarkJSON
			request.ContentEncoding = "gzip"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := base
			test.mutate(&request)
			if _, err := target.Do(ctx, request); err == nil {
				t.Fatal("ambiguous read contract was accepted")
			}
		})
	}
}
