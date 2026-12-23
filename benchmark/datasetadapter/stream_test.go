package datasetadapter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

func generatedNamespaceNDJSON(t *testing.T, generator *dataset.Generator, application, environment, namespace int, options CJSONStreamOptions) []byte {
	t.Helper()
	expected, err := newNamespaceNDJSONStream(context.Background(), generator, application, environment, namespace, options)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	if err := expected.writeTo(context.Background(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Bytes()
}

func TestCJSONNamespaceNDJSONStreamActualBytesAndEvidence(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	options := CJSONStreamOptions{}
	body := generatedNamespaceNDJSON(t, generator, 0, 0, 0, options)
	computed, err := validateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(body), options, CJSONViewEvidence{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !computed.Valid || !computed.ContentValid || computed.ObservedValues != 9 || computed.PresentValues != 9 ||
		computed.NonEmptyValues != 9 || computed.InitialRevisionValues != 9 || computed.InvalidRevisionValues != 0 ||
		computed.RecordCount != 4 || computed.ByteCount != int64(len(body)) || computed.MaxObservedRecordBytes <= 0 {
		t.Fatalf("valid bounded stream rejected: %+v", computed)
	}
	hashes, err := canonical.ReadNDJSON(ctx, bytes.NewReader(body), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computed.Evidence
	if !evidence.ReadViewConfirmed || evidence.MediaType != canonical.NDJSONMediaType || evidence.ContentEncoding != CJSONViewEncoding ||
		evidence.PayloadSHA256 != hashes.PayloadSHA256 || evidence.RepresentationSHA256 != hashes.RepresentationSHA256 ||
		evidence.RepresentationSHA256 != canonical.SHA256(body) || evidence.PayloadSHA256 == evidence.RepresentationSHA256 ||
		evidence.Target.Application != "app00" || evidence.Target.Environment != "development" ||
		evidence.Namespace == nil || *evidence.Namespace != "ns000" || evidence.RevisionVector.ContentRevision != "1" ||
		evidence.RevisionVector.StructureRevision != "1" || evidence.RevisionVector.ExportStructureHash == "" {
		t.Fatalf("wrong actual stream evidence: %+v", evidence)
	}
	validated, err := ValidateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(body), options, evidence)
	if err != nil || !validated.Valid || !validated.ContentValid {
		t.Fatalf("matching structured stream evidence rejected: %+v, %v", validated, err)
	}
	arbitrary, err := ValidateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(body), options, CJSONViewEvidence{
		SchemaSnapshot: "arbitrary", CodecConformance: "self-attestation", ReadViewConfirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if arbitrary.Valid || !arbitrary.ContentValid {
		t.Fatalf("arbitrary stream attestation changed the wrong decision: %+v", arbitrary)
	}

	headerTamper := bytes.Replace(body, []byte(`"contentRevision":"1"`), []byte(`"contentRevision":"2"`), 1)
	lines := bytes.SplitAfter(body, []byte{'\n'})
	if len(lines) < 4 {
		t.Fatalf("unexpected test framing: %d lines", len(lines))
	}
	missingRecord := append(append([]byte(nil), lines[0]...), bytes.Join(lines[2:], nil)...)
	tests := map[string][]byte{
		"missing final LF":   body[:len(body)-1],
		"extra blank record": append(append([]byte(nil), body...), '\n'),
		"header revision":    headerTamper,
		"missing key record": missingRecord,
		"extra record":       append(append([]byte(nil), body...), body...),
	}
	for name, candidate := range tests {
		t.Run(name, func(t *testing.T) {
			validation, err := validateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(candidate), options, CJSONViewEvidence{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if validation.Valid || validation.ContentValid {
				t.Fatalf("tampered stream accepted: %+v", validation)
			}
		})
	}
	if _, err := ValidateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(body), CJSONStreamOptions{MaxNamespaceKeys: 2}, evidence); err == nil {
		t.Fatal("namespace key bound was not enforced")
	}
	if _, err := ValidateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(body), CJSONStreamOptions{MaxRecordBytes: 16}, evidence); err == nil {
		t.Fatal("record byte bound was not enforced")
	}
}

func TestCJSONNamespaceNDJSONStreamDistinguishesCanonicalFixtures(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	view, err := generator.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	original, err := view.Values(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*dataset.Value){
		"null":     func(value *dataset.Value) { value.Present = false; value.Value = ""; value.Revision = "0" },
		"empty":    func(value *dataset.Value) { value.Present = true; value.Value = "" },
		"Unicode":  func(value *dataset.Value) { value.Value = "Hello 🌍\r\n" },
		"revision": func(value *dataset.Value) { value.Revision = "2" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			values := append([]dataset.Value(nil), original...)
			mutate(&values[0])
			snapshot, err := BuildCJSONNamespaceSnapshot(view.Application(), view.Environment(), view.Namespace(), []string{"en", "de", "fr"}, values, CJSONSnapshotOptions{})
			if err != nil {
				t.Fatal(err)
			}
			actual, validation, err := NewCJSONView(ctx, snapshot, CJSONFormatNDJSON)
			if err != nil || !validation.Valid {
				t.Fatalf("canonical fixture itself is invalid: %+v, %v", validation, err)
			}
			observed, err := validateCJSONNamespaceNDJSONStream(ctx, generator, 0, 0, 0, bytes.NewReader(actual.Body), CJSONStreamOptions{}, CJSONViewEvidence{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if observed.Valid || observed.ContentValid {
				t.Fatalf("different %s fixture matched reference bytes: %+v", name, observed)
			}
		})
	}
}

func TestCJSONDatasetNDJSONStreamSmokeAndCancellation(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	first, err := ValidateCJSONDatasetNDJSONStream(ctx, generator, CJSONStreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Complete || !first.Valid || !first.ReferenceContentValid || first.ExpectedNamespaces != 8 ||
		first.ObservedNamespaces != 8 || first.ExpectedValues != 72 || first.ObservedValues != 72 ||
		first.PresentValues != 72 || first.NonEmptyValues != 72 || first.MissingValues != 0 || first.EmptyValues != 0 ||
		first.InitialRevisionValues != 72 || first.InvalidRevisionValues != 0 || first.Format != CJSONFormatNDJSON ||
		!strings.HasPrefix(first.EvidenceSHA256, "sha256:") || first.EvidenceHashAlgorithm != datasetStreamEvidenceAlgorithm ||
		first.MaxObservedRecordBytes <= 0 || first.MaxObservedRecordBytes > first.MaxRecordBytes {
		t.Fatalf("full smoke stream summary = %+v", first)
	}
	second, err := ValidateCJSONDatasetNDJSONStream(ctx, generator, CJSONStreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.EvidenceSHA256 != second.EvidenceSHA256 {
		t.Fatalf("stream evidence is not deterministic: %q versus %q", first.EvidenceSHA256, second.EvidenceSHA256)
	}
	if _, err := ValidateCJSONDatasetNDJSONStream(ctx, generator, CJSONStreamOptions{MaxNamespaceKeys: 2}); err == nil {
		t.Fatal("full stream accepted a namespace above its key bound")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ValidateCJSONDatasetNDJSONStream(canceled, generator, CJSONStreamOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled full stream error = %v", err)
	}
}

// TestCJSONDatasetNDJSONStreamReferenceOptIn exercises all 20,000,000 values
// only when I18N_DATASET_CJSON_FULL_STREAM=1. It is generated-codec evidence,
// not real backend or performance acceptance.
func TestCJSONDatasetNDJSONStreamReferenceOptIn(t *testing.T) {
	if os.Getenv("I18N_DATASET_CJSON_FULL_STREAM") != "1" {
		t.Skip("set I18N_DATASET_CJSON_FULL_STREAM=1 to run the full bounded 20-million-value CJSON stream validation")
	}
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := ValidateCJSONDatasetNDJSONStream(context.Background(), generator, CJSONStreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Complete || !summary.Valid || !summary.ReferenceContentValid || summary.ObservedNamespaces != 5000 ||
		summary.ObservedValues != 20000000 || summary.PresentValues != 20000000 || summary.NonEmptyValues != 20000000 ||
		summary.InitialRevisionValues != 20000000 || summary.InvalidRevisionValues != 0 {
		t.Fatalf("reference stream validation failed: %+v", summary)
	}
	t.Logf("reference CJSON stream evidence=%s max_record_bytes=%d", summary.EvidenceSHA256, summary.MaxObservedRecordBytes)
}
