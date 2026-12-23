package dataset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"testing"
)

func TestValidateBenchmarkNamespaceReadViewSmokeIsExplicitlyNonProduct(t *testing.T) {
	g, err := NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := ValidateBenchmarkNamespaceReadView(context.Background(), g, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Valid || !summary.ContentValid || summary.ReferenceAcceptanceValid || summary.ProductCanonicalConfirmed ||
		summary.AcceptanceMode != ReadViewBenchmarkOnly || summary.Format != "benchmark-json" ||
		summary.ProductCanonicalJSON || summary.CJSONV1Compliant {
		t.Fatalf("invalid benchmark-only read view: %+v", summary)
	}
	if summary.ObservedValues != 9 || summary.ObservedKeys != 3 || summary.ObservedLocales != 3 || summary.InitialRevisionValues != 9 {
		t.Fatalf("smoke counts = %+v", summary)
	}
}

func TestReferenceReadViewFailsClosedWithPreciseCodecBlockers(t *testing.T) {
	g, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := ValidateNamespaceReadView(context.Background(), g, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantBlockers := []string{
		"reference acceptance requires product CJSONv1 snapshot schema evidence",
		"reference acceptance requires product CJSONv1 codec conformance evidence",
		"reference acceptance requires confirmed product canonical read-view validation",
	}
	if !summary.ContentValid || summary.Valid || summary.ReferenceAcceptanceValid || summary.ProductCanonicalConfirmed ||
		summary.AcceptanceMode != ReadViewReferenceAcceptance || !reflect.DeepEqual(summary.Blockers, wantBlockers) {
		t.Fatalf("reference read view did not fail closed: %+v", summary)
	}
	if summary.ObservedValues != 4000 || summary.ObservedKeys != 200 || summary.ObservedLocales != 20 {
		t.Fatalf("reference content counts = %+v", summary)
	}
}

func TestReferenceReadViewRejectsSelfAttestedProductEvidence(t *testing.T) {
	g, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []*ProductCJSONv1ReadViewEvidence{
		{SchemaSnapshot: "snapshot-v1", CodecConformance: "codec-report-v1"},
		{SchemaSnapshot: "snapshot-v1", CodecConformance: "codec-report-v1", ReadViewConfirmed: true},
	} {
		summary, err := ValidateNamespaceReadViewWithOptions(context.Background(), g, 0, 0, 0, NamespaceReadViewValidationOptions{
			Mode: ReadViewReferenceAcceptance, ProductCJSONv1: evidence,
		})
		if err == nil || summary.Valid || summary.ProductCanonicalConfirmed {
			t.Fatalf("self-attestation unexpectedly accepted: %+v, %v", summary, err)
		}
	}
}

type stubProductReadViewValidator struct {
	result ProductCJSONv1ReadViewResult
}

func (s stubProductReadViewValidator) ValidateProductCJSONv1ReadView(context.Context, NamespaceView) (ProductCJSONv1ReadViewResult, error) {
	return s.result, nil
}

func TestReferenceReadViewRecomputesBodyHashAndSeparatesContentFromProduct(t *testing.T) {
	g, err := NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"kind":"snapshot"}`)
	digest := sha256.Sum256(body)
	hash := "sha256:" + hex.EncodeToString(digest[:])
	namespace := "ns000"
	product := ProductCJSONv1ReadViewResult{
		Body: body, SchemaVersion: "docs/contract/schemas/snapshot-v1.schema.json",
		Format: ProductCJSONv1Format, Compliance: "internal/canonical/CJSONv1-snapshot-v1",
		MediaType: ProductCJSONv1MediaType, ContentEncoding: ProductCJSONv1Encoding, Deterministic: true,
		ObservedValues: 9, ObservedKeys: 3, ObservedLocales: 3,
		PresentValues: 9, NonEmptyValues: 9, InitialRevisionValues: 9,
		Evidence: ProductCJSONv1ReadViewEvidence{
			SchemaSnapshot:   "docs/contract/schemas/snapshot-v1.schema.json",
			SchemaSHA256:     "sha256:a449a79a2339e239c34a63f1cf46a1337192071c83eda4fdaa1569d64f8f8d04",
			CodecConformance: "internal/canonical/CJSONv1-snapshot-v1", CodecVersion: "1", ReadViewConfirmed: true,
			MediaType: ProductCJSONv1MediaType, ContentEncoding: ProductCJSONv1Encoding,
			PayloadSHA256: hash, RepresentationSHA256: hash,
			Application: "app00", Environment: "development", Namespace: &namespace,
			ContentRevision: "1", StructureRevision: "1", ExportStructureHash: "sha256:structure",
		},
	}
	validate := func(candidate ProductCJSONv1ReadViewResult) NamespaceReadViewValidation {
		t.Helper()
		summary, err := ValidateNamespaceReadViewWithOptions(context.Background(), g, 0, 0, 0, NamespaceReadViewValidationOptions{
			Mode: ReadViewReferenceAcceptance, ProductCJSONv1Validator: stubProductReadViewValidator{result: candidate},
		})
		if err != nil {
			t.Fatal(err)
		}
		return summary
	}
	valid := validate(product)
	if !valid.ContentValid || !valid.ProductCanonicalConfirmed || !valid.Valid || valid.PayloadSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("coherent product result rejected: %+v", valid)
	}
	forged := product
	forged.Evidence.PayloadSHA256 = "sha256:forged"
	forgedSummary := validate(forged)
	if !forgedSummary.ContentValid || forgedSummary.ProductCanonicalConfirmed || forgedSummary.Valid {
		t.Fatalf("forged hash did not fail product acceptance separately: %+v", forgedSummary)
	}
	missing := product
	missing.PresentValues--
	missing.NonEmptyValues--
	missingSummary := validate(missing)
	if missingSummary.ContentValid || !missingSummary.ProductCanonicalConfirmed || missingSummary.Valid {
		t.Fatalf("missing value did not remain distinct from product evidence: %+v", missingSummary)
	}
	revision := product
	revision.InitialRevisionValues--
	revision.InvalidRevisionValues++
	revisionSummary := validate(revision)
	if revisionSummary.ContentValid || !revisionSummary.ProductCanonicalConfirmed || revisionSummary.Valid {
		t.Fatalf("invalid revision did not fail content acceptance: %+v", revisionSummary)
	}
}

func TestReadViewRejectsAmbiguousOptions(t *testing.T) {
	g, err := NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateNamespaceReadViewWithOptions(context.Background(), g, 0, 0, 0, NamespaceReadViewValidationOptions{Mode: "unknown"}); err == nil {
		t.Fatal("unknown mode unexpectedly accepted")
	}
	if _, err := ValidateNamespaceReadViewWithOptions(context.Background(), g, 0, 0, 0, NamespaceReadViewValidationOptions{
		Mode: ReadViewBenchmarkOnly, ProductCJSONv1: &ProductCJSONv1ReadViewEvidence{},
	}); err == nil {
		t.Fatal("product evidence in benchmark-only mode unexpectedly accepted")
	}
}
