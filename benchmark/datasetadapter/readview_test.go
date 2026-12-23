package datasetadapter

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

func TestNamespaceCJSONReadViewBridgeUsesActualBytes(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation, view, err := ValidateNamespaceCJSONReadView(ctx, generator, 0, 0, 0, CJSONSnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !validation.ContentValid || !validation.ReferenceAcceptanceValid || !validation.Valid ||
		!validation.ProductCanonicalConfirmed || !validation.ProductAPISchemaConfirmed ||
		!validation.ProductCanonicalJSON || !validation.CJSONV1Compliant ||
		!validation.AllPresentNonEmpty || !validation.AllInitialRevision || !validation.Deterministic {
		t.Fatalf("actual canonical read view rejected: %+v", validation)
	}
	if validation.Format != CJSONFormatJSON || validation.Compliance != CJSONViewCodec ||
		validation.MediaType != CJSONViewMediaType || validation.ContentEncoding != CJSONViewEncoding ||
		validation.ProductAPISchemaEvidence != CJSONViewSchema {
		t.Fatalf("wrong product identity: %+v", validation)
	}
	if validation.MediaType != dataset.ProductCJSONv1MediaType {
		t.Fatalf("adapter/dataset media type identity drift: %q", validation.MediaType)
	}
	if validation.ContentEncoding != dataset.ProductCJSONv1Encoding {
		t.Fatalf("adapter/dataset encoding identity drift: %q", validation.ContentEncoding)
	}
	if validation.ObservedValues != 9 || validation.ObservedKeys != 3 || validation.ObservedLocales != 3 ||
		validation.PresentValues != 9 || validation.NonEmptyValues != 9 || validation.InitialRevisionValues != 9 ||
		validation.InvalidRevisionValues != 0 {
		t.Fatalf("wrong observed canonical counts: %+v", validation)
	}
	evidence := validation.ProductCJSONv1
	if evidence == nil || !evidence.ReadViewConfirmed || evidence.SchemaSnapshot != CJSONViewSchema ||
		evidence.SchemaSHA256 != CJSONViewSchemaSHA256 || evidence.CodecConformance != CJSONViewCodec ||
		evidence.CodecVersion != CJSONViewCodecVersion || evidence.MediaType != CJSONViewMediaType ||
		evidence.ContentEncoding != CJSONViewEncoding || evidence.PayloadSHA256 != view.PayloadSHA256 ||
		evidence.RepresentationSHA256 != view.RepresentationSHA256 || evidence.Application != "app00" ||
		evidence.Environment != "development" || evidence.Namespace == nil || *evidence.Namespace != "ns000" ||
		evidence.ContentRevision != "1" || evidence.StructureRevision != "1" || evidence.ExportStructureHash == "" {
		t.Fatalf("wrong structured actual-byte evidence: %+v", evidence)
	}
	if validation.PayloadSHA256 != strings.TrimPrefix(view.PayloadSHA256, "sha256:") ||
		validation.PayloadBytes != len(view.Body) || view.ByteCount != int64(len(view.Body)) {
		t.Fatalf("actual body hash/count differs: validation=%+v view=%+v", validation, view)
	}
	parsed, err := canonical.ParseSnapshot(view.Body)
	if err != nil || !canonical.Equal(parsed, view.Snapshot) {
		t.Fatalf("actual body does not parse to expected snapshot: %v", err)
	}
	namespaceView, err := generator.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	benchmarkJSON, err := namespaceView.JSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(view.Body, benchmarkJSON) || bytes.Contains(view.Body, []byte(dataset.BenchmarkJSONCompliance)) {
		t.Fatal("product read view unexpectedly uses benchmark-owned JSON")
	}

	tampered := view
	tampered.Body = append(append([]byte(nil), view.Body...), '\n')
	assertCJSONViewRejected(t, tampered, view.Evidence)
	wrongMediaType := view
	wrongMediaType.MediaType = "application/json"
	assertCJSONViewRejected(t, wrongMediaType, view.Evidence)
	wrongEncoding := view
	wrongEncoding.ContentEncoding = "gzip"
	assertCJSONViewRejected(t, wrongEncoding, view.Evidence)
	forgedHash := view
	forgedHash.PayloadSHA256 = canonical.SHA256([]byte("forged"))
	assertCJSONViewRejected(t, forgedHash, view.Evidence)
	assertCJSONViewRejected(t, view, CJSONViewEvidence{
		SchemaSnapshot: "arbitrary", CodecConformance: "self-attestation", ReadViewConfirmed: true,
	})
}

func assertCJSONViewRejected(t *testing.T, view CJSONView, evidence CJSONViewEvidence) {
	t.Helper()
	validation, err := ValidateCJSONView(view, view.Snapshot, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if validation.Valid {
		t.Fatalf("invalid actual-byte view accepted: %+v", validation)
	}
}
