package datasetadapter

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

const cjsonTestExportHash = "sha256:698deac867571267f1428974945507a06c6d8ae4e28b39549e988d6be16e5a91"

func cjsonTestSnapshot(t *testing.T) canonical.Snapshot {
	t.Helper()
	values := []dataset.Value{
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "en", Present: true, Revision: "3", Value: "Hello 🌍\r\n"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "a.literal", Locale: "fr", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "en", Present: false, Revision: "0"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "unicode", Locale: "fr", Present: true, Revision: "4", Value: ""},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "a.literal", Locale: "en", Present: true, Revision: "1", Value: "Hello"},
		{Application: "acme", Environment: "prod", Namespace: "web", Key: "all-null", Locale: "fr", Present: false, Revision: "0"},
	}
	snapshot, err := BuildCJSONNamespaceSnapshot("acme", "prod", "web", []string{"en", "fr"}, values, CJSONSnapshotOptions{ContentRevision: "42", StructureRevision: "7"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.RevisionVector.ExportStructureHash != cjsonTestExportHash {
		t.Fatalf("export hash = %q, want %q", snapshot.RevisionVector.ExportStructureHash, cjsonTestExportHash)
	}
	return snapshot
}

func TestCJSONViewJSONGoldenAndIndependentValidation(t *testing.T) {
	snapshot := cjsonTestSnapshot(t)
	view, validation, err := NewCJSONView(context.Background(), snapshot, CJSONFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !validation.Valid || !view.Evidence.ReadViewConfirmed {
		t.Fatalf("valid canonical view rejected: %+v", validation)
	}
	want := `{"kind":"snapshot","locales":["en","fr"],"namespace":"web","namespaces":[{"keys":[{"key":"a.literal","revisions":{"en":"1","fr":"0"},"values":{"en":"Hello","fr":null}},{"key":"all-null","revisions":{"en":"0","fr":"0"},"values":{"en":null,"fr":null}},{"key":"unicode","revisions":{"en":"3","fr":"4"},"values":{"en":"Hello 🌍\r\n","fr":""}}],"slug":"web"}],"revisionVector":{"contentRevision":"42","exportStructureHash":"` + cjsonTestExportHash + `","structureRevision":"7"},"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	if string(view.Body) != want {
		t.Fatalf("canonical JSON golden mismatch\n got: %s\nwant: %s", view.Body, want)
	}
	parsed, err := canonical.ParseSnapshot(view.Body)
	if err != nil {
		t.Fatal(err)
	}
	reemitted, err := canonical.MarshalSnapshot(parsed)
	if err != nil || !bytes.Equal(reemitted, view.Body) {
		t.Fatalf("independent re-emission differs: %v", err)
	}
	keys := parsed.Namespaces[0].Keys
	if len(keys) != 3 || keys[0].Key != "a.literal" || keys[1].Key != "all-null" || keys[2].Key != "unicode" {
		t.Fatalf("literal key order changed: %+v", keys)
	}
	if keys[0].Values["fr"].Present || !keys[2].Values["fr"].Present || keys[2].Values["fr"].Text != "" {
		t.Fatalf("null and empty values were conflated: %+v", keys)
	}
	for _, key := range keys {
		for locale, value := range key.Values {
			if value.Present {
				if key.Revisions[locale] == "" {
					t.Fatalf("missing revision for %q/%q", key.Key, locale)
				}
			}
		}
	}
	if keys[2].Values["en"].Text != "Hello 🌍\r\n" || keys[2].Revisions["en"] != "3" || keys[2].Revisions["fr"] != "4" {
		t.Fatalf("Unicode/CRLF or revisions changed: %+v", keys[2])
	}
	for _, key := range keys[1].Values {
		if key.Present {
			t.Fatal("all-null key gained a present value")
		}
	}
	validated, err := ValidateCJSONView(view, snapshot, view.Evidence)
	if err != nil || !validated.Valid {
		t.Fatalf("structured evidence rejected valid view: %+v, %v", validated, err)
	}
	arbitrary := CJSONViewEvidence{SchemaSnapshot: "arbitrary", CodecConformance: "self-attestation", ReadViewConfirmed: true}
	rejected, err := ValidateCJSONView(view, snapshot, arbitrary)
	if err != nil || rejected.Valid {
		t.Fatalf("arbitrary evidence accepted: %+v, %v", rejected, err)
	}
	forged := view.Evidence
	forged.SchemaSnapshot = "forged"
	rejected, err = ValidateCJSONView(view, snapshot, forged)
	if err != nil || rejected.Valid {
		t.Fatalf("forged structured evidence accepted: %+v, %v", rejected, err)
	}
	tampered := view
	tampered.Body = append(append([]byte(nil), view.Body...), '\n')
	rejected, err = ValidateCJSONView(tampered, snapshot, view.Evidence)
	if err != nil || rejected.Valid {
		t.Fatalf("noncanonical bytes accepted: %+v, %v", rejected, err)
	}
}

func TestCJSONViewNDJSONGoldenHashesAndEvidence(t *testing.T) {
	snapshot := cjsonTestSnapshot(t)
	view, validation, err := NewCJSONView(context.Background(), snapshot, CJSONFormatNDJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !validation.Valid || view.MediaType != canonical.NDJSONMediaType || view.RecordCount != 4 || view.ByteCount != int64(len(view.Body)) {
		t.Fatalf("NDJSON metadata = %+v, validation = %+v", view, validation)
	}
	if len(view.Body) == 0 || view.Body[len(view.Body)-1] != '\n' || bytes.Contains(view.Body, []byte("\r\n")) {
		t.Fatalf("invalid NDJSON framing: %q", view.Body)
	}
	parsed, hashes, err := canonical.ParseSnapshotNDJSON(view.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !canonical.Equal(parsed, snapshot) || hashes.RecordCount != 4 || hashes.RepresentationSHA256 != canonical.SHA256(view.Body) || hashes.PayloadSHA256 == hashes.RepresentationSHA256 {
		t.Fatalf("independent NDJSON parse/hashes differ: %+v", hashes)
	}
	var reemitted bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(context.Background(), &reemitted, parsed); err != nil || !bytes.Equal(reemitted.Bytes(), view.Body) {
		t.Fatalf("NDJSON re-emission differs: %v", err)
	}
	if view.PayloadSHA256 != hashes.PayloadSHA256 || view.RepresentationSHA256 != hashes.RepresentationSHA256 {
		t.Fatalf("adapter hash domains differ: %+v versus %+v", view, hashes)
	}
	validated, err := ValidateCJSONView(view, snapshot, view.Evidence)
	if err != nil || !validated.Valid {
		t.Fatalf("valid NDJSON evidence rejected: %+v, %v", validated, err)
	}
	jsonView, _, err := NewCJSONView(context.Background(), snapshot, CJSONFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := ValidateCJSONView(view, snapshot, jsonView.Evidence)
	if err != nil || rejected.Valid {
		t.Fatalf("cross-format evidence accepted: %+v, %v", rejected, err)
	}
	missingLF := view
	missingLF.Body = bytes.TrimSuffix(view.Body, []byte("\n"))
	rejected, err = ValidateCJSONView(missingLF, snapshot, view.Evidence)
	if err != nil || rejected.Valid {
		t.Fatalf("missing final LF accepted: %+v, %v", rejected, err)
	}
}

func TestCJSONConditionalETagAndEnvironmentReorder(t *testing.T) {
	snapshot := cjsonTestSnapshot(t)
	base, _, err := NewCJSONView(context.Background(), snapshot, CJSONFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	baseResponse, err := ConditionalCJSONResponse(base, "", "identity")
	if err != nil {
		t.Fatal(err)
	}
	if baseResponse.StatusCode != 200 || !strings.HasPrefix(baseResponse.Header.Get("ETag"), `"v1-`) || baseResponse.Header.Get("Vary") != "Accept-Encoding" ||
		baseResponse.Header.Get("Content-Revision") != "42" || baseResponse.Header.Get("Structure-Revision") != "7" ||
		baseResponse.Header.Get("Export-Structure-Hash") != cjsonTestExportHash || !bytes.Equal(baseResponse.Body, base.Body) {
		t.Fatalf("base conditional response = %+v", baseResponse)
	}
	gzipResponse, err := ConditionalCJSONResponse(base, "", "gzip")
	if err != nil {
		t.Fatal(err)
	}
	if gzipResponse.StatusCode != 200 || gzipResponse.Header.Get("ETag") != baseResponse.ETag.Weak || gzipResponse.Header.Get("Vary") != "Accept-Encoding" || gzipResponse.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip response = %+v", gzipResponse)
	}
	reader, err := gzip.NewReader(bytes.NewReader(gzipResponse.Body))
	if err != nil {
		t.Fatal(err)
	}
	uncompressed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(uncompressed, base.Body) {
		t.Fatal("gzip response does not represent the validated body")
	}

	reorderedSnapshot := snapshot
	reorderedSnapshot.RevisionVector.StructureRevision = "8"
	reordered, _, err := NewCJSONView(context.Background(), reorderedSnapshot, CJSONFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	oldValidator, err := ConditionalCJSONResponse(reordered, baseResponse.Header.Get("ETag"), "identity")
	if err != nil {
		t.Fatal(err)
	}
	if oldValidator.StatusCode != 200 || !bytes.Equal(oldValidator.Body, reordered.Body) || oldValidator.Header.Get("Structure-Revision") != "8" ||
		oldValidator.Header.Get("ETag") == baseResponse.Header.Get("ETag") || oldValidator.Header.Get("Export-Structure-Hash") != cjsonTestExportHash {
		t.Fatalf("old validator did not receive new coherent body: %+v", oldValidator)
	}
	currentValidator, err := ConditionalCJSONResponse(reordered, oldValidator.Header.Get("ETag"), "identity")
	if err != nil {
		t.Fatal(err)
	}
	if currentValidator.StatusCode != 304 || len(currentValidator.Body) != 0 || currentValidator.Header.Get("Structure-Revision") != "8" {
		t.Fatalf("current validator did not return coherent 304: %+v", currentValidator)
	}
}

func TestNamespaceCJSONSnapshotGeneratorReferenceValues(t *testing.T) {
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	view, err := generator.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := NamespaceCJSONSnapshot(context.Background(), view, CJSONSnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Target.Application != "app00" || snapshot.Target.Environment != "development" || snapshot.Namespace == nil || *snapshot.Namespace != "ns000" ||
		strings.Join(snapshot.Locales, ",") != "en,de,fr" || snapshot.RevisionVector.ContentRevision != "1" || snapshot.RevisionVector.StructureRevision != "1" {
		t.Fatalf("generator scope/locales/revisions changed: %+v", snapshot)
	}
	for _, namespace := range snapshot.Namespaces {
		for i, key := range namespace.Keys {
			if i > 0 && namespace.Keys[i-1].Key >= key.Key {
				t.Fatalf("generator keys are not sorted: %+v", namespace.Keys)
			}
			for locale, value := range key.Values {
				if !value.Present || value.Text == "" || key.Revisions[locale] != "1" {
					t.Fatalf("reference value invariant changed at %q/%q: %+v", key.Key, locale, value)
				}
			}
		}
	}
}
