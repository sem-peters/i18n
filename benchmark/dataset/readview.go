package dataset

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ReadViewValidationMode distinguishes benchmark-only content validation from
// reference acceptance that requires product CJSONv1 evidence.
type ReadViewValidationMode string

const (
	// ReadViewBenchmarkOnly validates generated benchmark content and explicitly
	// makes no product canonical compliance claim.
	ReadViewBenchmarkOnly ReadViewValidationMode = "benchmark-only-non-product"
	// ReadViewReferenceAcceptance requires both valid generated content and
	// confirmed product CJSONv1 schema/codec/read-view evidence.
	ReadViewReferenceAcceptance ReadViewValidationMode = "reference-product-cjsonv1"
	// ProductCJSONv1Format, ProductCJSONv1MediaType, and
	// ProductCJSONv1Encoding identify the required uncompressed snapshot view.
	ProductCJSONv1Format    = "canonical-json"
	ProductCJSONv1MediaType = "application/vnd.i18n.canonical+json; schema=1"
	ProductCJSONv1Encoding  = "identity"
)

// ProductCJSONv1ReadViewEvidence is structured evidence returned by a product
// validator after it parses and re-emits the actual canonical bytes. Legacy
// string-only attestation is rejected by NamespaceReadViewValidationOptions.
type ProductCJSONv1ReadViewEvidence struct {
	SchemaSnapshot       string  `json:"schema_snapshot"`
	SchemaSHA256         string  `json:"schema_sha256,omitempty"`
	CodecConformance     string  `json:"codec_conformance"`
	CodecVersion         string  `json:"codec_version,omitempty"`
	ReadViewConfirmed    bool    `json:"read_view_confirmed"`
	MediaType            string  `json:"media_type,omitempty"`
	ContentEncoding      string  `json:"content_encoding,omitempty"`
	PayloadSHA256        string  `json:"payload_sha256,omitempty"`
	RepresentationSHA256 string  `json:"representation_sha256,omitempty"`
	Application          string  `json:"application,omitempty"`
	Environment          string  `json:"environment,omitempty"`
	Namespace            *string `json:"namespace,omitempty"`
	ContentRevision      string  `json:"content_revision,omitempty"`
	StructureRevision    string  `json:"structure_revision,omitempty"`
	ExportStructureHash  string  `json:"export_structure_hash,omitempty"`
}

// ProductCJSONv1ReadViewResult is the observed product read view returned by a
// ProductCJSONv1ReadViewValidator. Body is the actual uncompressed canonical
// representation; the dataset package recomputes its digest instead of trusting
// a supplied hash. Observed counts must come from parsing that same body.
type ProductCJSONv1ReadViewResult struct {
	Body                  []byte `json:"-"`
	SchemaVersion         string
	Format                string
	Compliance            string
	MediaType             string
	ContentEncoding       string
	Deterministic         bool
	ObservedValues        int64
	ObservedKeys          int64
	ObservedLocales       int64
	PresentValues         int64
	NonEmptyValues        int64
	InitialRevisionValues int64
	InvalidRevisionValues int64
	Evidence              ProductCJSONv1ReadViewEvidence
	Errors                []string
}

// ProductCJSONv1ReadViewValidator independently validates actual product bytes.
// Implementations must derive Evidence and all observed fields from Body; the
// production implementation uses the canonical parser, exact re-emission, and
// structured evidence comparison in datasetadapter.
type ProductCJSONv1ReadViewValidator interface {
	ValidateProductCJSONv1ReadView(context.Context, NamespaceView) (ProductCJSONv1ReadViewResult, error)
}

// NamespaceReadViewValidationOptions selects the validation meaning of Valid.
// An empty Mode fails closed to ReadViewReferenceAcceptance. ProductCJSONv1 is
// retained only so legacy self-attestation fails explicitly; reference product
// confirmation requires ProductCJSONv1Validator.
type NamespaceReadViewValidationOptions struct {
	Mode                    ReadViewValidationMode          `json:"mode"`
	ProductCJSONv1          *ProductCJSONv1ReadViewEvidence `json:"product_cjsonv1,omitempty"`
	ProductCJSONv1Validator ProductCJSONv1ReadViewValidator `json:"-"`
}

// NamespaceReadViewValidation reports benchmark content validity separately
// from reference acceptance validity. Valid is ContentValid in benchmark-only
// mode and ReferenceAcceptanceValid in reference-acceptance mode.
type NamespaceReadViewValidation struct {
	SchemaVersion         string          `json:"schema_version"`
	DatasetSchemaVersion  string          `json:"dataset_schema_version"`
	Profile               ProfileMetadata `json:"profile"`
	Seed                  string          `json:"seed"`
	SeedHex               string          `json:"seed_hex"`
	Application           string          `json:"application"`
	Environment           string          `json:"environment"`
	Namespace             string          `json:"namespace"`
	Format                string          `json:"format"`
	Compliance            string          `json:"compliance"`
	ProductCanonicalJSON  bool            `json:"product_canonical_json"`
	CJSONV1Compliant      bool            `json:"cjson_v1_compliant"`
	InitialValueRevision  string          `json:"initial_value_revision"`
	MediaType             string          `json:"media_type,omitempty"`
	ContentEncoding       string          `json:"content_encoding"`
	ExpectedValues        int64           `json:"expected_values"`
	ObservedValues        int64           `json:"observed_values"`
	ExpectedKeys          int64           `json:"expected_keys"`
	ObservedKeys          int64           `json:"observed_keys"`
	ExpectedLocales       int64           `json:"expected_locales"`
	ObservedLocales       int64           `json:"observed_locales"`
	PresentValues         int64           `json:"present_values"`
	NonEmptyValues        int64           `json:"non_empty_values"`
	InitialRevisionValues int64           `json:"initial_revision_values"`
	InvalidRevisionValues int64           `json:"invalid_revision_values"`
	AllPresentNonEmpty    bool            `json:"all_present_non_empty"`
	AllInitialRevision    bool            `json:"all_initial_revision"`
	Deterministic         bool            `json:"deterministic"`
	PayloadBytes          int             `json:"payload_bytes"`
	PayloadSHA256         string          `json:"payload_sha256"`

	AcceptanceMode            ReadViewValidationMode          `json:"acceptance_mode"`
	ContentValid              bool                            `json:"content_valid"`
	ReferenceAcceptanceValid  bool                            `json:"reference_acceptance_valid"`
	ProductCanonicalConfirmed bool                            `json:"product_canonical_confirmed"`
	ProductAPISchemaConfirmed bool                            `json:"product_api_schema_confirmed,omitempty"`
	ProductAPISchemaEvidence  string                          `json:"product_api_schema_evidence,omitempty"`
	ProductCJSONv1            *ProductCJSONv1ReadViewEvidence `json:"product_cjsonv1,omitempty"`
	Valid                     bool                            `json:"valid"`
	Blockers                  []string                        `json:"blockers,omitempty"`
	Errors                    []string                        `json:"errors,omitempty"`
}

// ValidateNamespaceReadView is the fail-closed reference-acceptance entry point.
// With the production codec still pending, it returns ContentValid=true but
// Valid=false and precise acceptance blockers unless product evidence is supplied
// through ValidateNamespaceReadViewWithOptions.
func ValidateNamespaceReadView(ctx context.Context, g *Generator, application, environment, namespace int) (NamespaceReadViewValidation, error) {
	return ValidateNamespaceReadViewWithOptions(ctx, g, application, environment, namespace, NamespaceReadViewValidationOptions{
		Mode: ReadViewReferenceAcceptance,
	})
}

// ValidateBenchmarkNamespaceReadView validates only benchmark-owned deterministic
// JSON content for smoke tests. Its Valid result is explicitly non-product and
// must not be used as reference CJSONv1 acceptance evidence.
func ValidateBenchmarkNamespaceReadView(ctx context.Context, g *Generator, application, environment, namespace int) (NamespaceReadViewValidation, error) {
	return ValidateNamespaceReadViewWithOptions(ctx, g, application, environment, namespace, NamespaceReadViewValidationOptions{
		Mode: ReadViewBenchmarkOnly,
	})
}

// ValidateNamespaceReadViewWithOptions validates generated content and applies
// the selected acceptance policy. Without a product validator, reference mode
// retains its fail-closed benchmark-content result and precise blockers. A
// product validator replaces benchmark JSON with actual canonical read-view
// evidence; direct ProductCJSONv1 attestation is always rejected.
func ValidateNamespaceReadViewWithOptions(ctx context.Context, g *Generator, application, environment, namespace int, options NamespaceReadViewValidationOptions) (NamespaceReadViewValidation, error) {
	mode := options.Mode
	if mode == "" {
		mode = ReadViewReferenceAcceptance
	}
	if mode != ReadViewBenchmarkOnly && mode != ReadViewReferenceAcceptance {
		return NamespaceReadViewValidation{}, fmt.Errorf("dataset: unknown read-view validation mode %q", mode)
	}
	if options.ProductCJSONv1 != nil {
		return NamespaceReadViewValidation{}, errors.New("dataset: self-attested product CJSONv1 evidence is rejected; use ProductCJSONv1Validator with actual canonical bytes")
	}
	if mode == ReadViewBenchmarkOnly && options.ProductCJSONv1Validator != nil {
		return NamespaceReadViewValidation{}, errors.New("dataset: product CJSONv1 validator is not valid in benchmark-only mode")
	}
	view, err := g.Namespace(application, environment, namespace)
	if err != nil {
		return NamespaceReadViewValidation{}, err
	}
	result := NamespaceReadViewValidation{
		SchemaVersion: NamespaceJSONSchemaVersion, DatasetSchemaVersion: GeneratorSchemaVersion,
		Profile: g.Profile(), Seed: g.Seed(), SeedHex: g.SeedHex(), Application: view.Application(),
		Environment: view.Environment(), Namespace: view.Namespace(),
		Format: BenchmarkJSONFormat, Compliance: BenchmarkJSONCompliance,
		ProductCanonicalJSON: false, CJSONV1Compliant: false,
		InitialValueRevision: InitialValueRevision, ContentEncoding: "identity",
		ExpectedValues: view.Count(), ExpectedKeys: view.KeyCount(), ExpectedLocales: int64(g.Shape().Locales),
		AcceptanceMode: mode,
	}
	if mode == ReadViewReferenceAcceptance && options.ProductCJSONv1Validator != nil {
		product, err := options.ProductCJSONv1Validator.ValidateProductCJSONv1ReadView(ctx, view)
		if err != nil {
			return result, err
		}
		return applyProductCJSONv1ReadView(result, product), nil
	}
	payload, err := view.JSON(ctx)
	if err != nil {
		return result, err
	}
	second, err := view.JSON(ctx)
	if err != nil {
		return result, err
	}
	result.Deterministic = bytes.Equal(payload, second)
	if !result.Deterministic {
		result.Errors = append(result.Errors, "repeated benchmark JSON encoding differs")
	}
	result.PayloadBytes = len(payload)
	digest := sha256.Sum256(payload)
	result.PayloadSHA256 = hex.EncodeToString(digest[:])
	if len(payload) == 0 || payload[len(payload)-1] != '}' {
		result.Errors = append(result.Errors, "benchmark JSON is empty or has a trailing value/newline")
	}

	var envelope namespaceReadEnvelope
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return result, fmt.Errorf("dataset: decode generated namespace JSON: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return result, err
	}
	result.ObservedValues = int64(len(envelope.Translations))
	result.ObservedLocales = int64(len(envelope.Locales))
	checkReadEnvelopeMetadata(&result, envelope)

	expectedLocales := g.Shape().LocaleSlugs()
	if !equalStrings(expectedLocales, envelope.Locales) {
		result.Errors = append(result.Errors, "locale array does not preserve the complete normative shape order")
	}
	localeSet := make(map[string]struct{}, len(envelope.Locales))
	for _, locale := range envelope.Locales {
		localeSet[locale] = struct{}{}
	}
	keys := make(map[string]map[string]struct{}, g.Shape().KeysPerNamespace)
	pairs := make(map[string]struct{}, len(envelope.Translations))
	for _, translation := range envelope.Translations {
		if translation.Present {
			result.PresentValues++
			if translation.Value != "" {
				result.NonEmptyValues++
			}
		}
		if translation.Revision == InitialValueRevision {
			result.InitialRevisionValues++
		} else {
			result.InvalidRevisionValues++
			result.Errors = append(result.Errors, fmt.Sprintf("translation %q/%q has revision %q", translation.Key, translation.Locale, translation.Revision))
		}
		if err := ValidateKey(translation.Key); err != nil {
			result.Errors = append(result.Errors, err.Error())
		}
		if _, ok := localeSet[translation.Locale]; !ok {
			result.Errors = append(result.Errors, fmt.Sprintf("translation has undeclared locale %q", translation.Locale))
		}
		pair := translation.Key + "\x00" + translation.Locale
		if _, exists := pairs[pair]; exists {
			result.Errors = append(result.Errors, fmt.Sprintf("duplicate key/locale pair %q/%q", translation.Key, translation.Locale))
		}
		pairs[pair] = struct{}{}
		if keys[translation.Key] == nil {
			keys[translation.Key] = make(map[string]struct{}, g.Shape().Locales)
		}
		keys[translation.Key][translation.Locale] = struct{}{}
	}
	result.ObservedKeys = int64(len(keys))
	for key, locales := range keys {
		if len(locales) != g.Shape().Locales {
			result.Errors = append(result.Errors, fmt.Sprintf("key %q has %d locales, want %d", key, len(locales), g.Shape().Locales))
		}
		for _, locale := range expectedLocales {
			if _, ok := locales[locale]; !ok {
				result.Errors = append(result.Errors, fmt.Sprintf("key %q is missing locale %q", key, locale))
			}
		}
	}
	result.AllPresentNonEmpty = result.ObservedValues == result.ExpectedValues && result.PresentValues == result.ExpectedValues && result.NonEmptyValues == result.ExpectedValues
	result.AllInitialRevision = result.ObservedValues == result.ExpectedValues && result.InitialRevisionValues == result.ExpectedValues && result.InvalidRevisionValues == 0
	result.ContentValid = len(result.Errors) == 0 && result.Deterministic && result.AllPresentNonEmpty && result.AllInitialRevision &&
		result.ObservedValues == result.ExpectedValues && result.ObservedKeys == result.ExpectedKeys && result.ObservedLocales == result.ExpectedLocales

	if mode == ReadViewBenchmarkOnly {
		result.Valid = result.ContentValid
		return result, nil
	}
	result.ProductCanonicalConfirmed = confirmProductCJSONv1Evidence(options.ProductCJSONv1, &result.Blockers)
	result.ReferenceAcceptanceValid = result.ContentValid && result.ProductCanonicalConfirmed
	result.Valid = result.ReferenceAcceptanceValid
	return result, nil
}

func applyProductCJSONv1ReadView(result NamespaceReadViewValidation, product ProductCJSONv1ReadViewResult) NamespaceReadViewValidation {
	evidence := product.Evidence
	if evidence.Namespace != nil {
		namespace := *evidence.Namespace
		evidence.Namespace = &namespace
	}
	result.SchemaVersion = product.SchemaVersion
	result.Format = product.Format
	result.Compliance = product.Compliance
	result.MediaType = product.MediaType
	result.ContentEncoding = product.ContentEncoding
	result.ProductCJSONv1 = &evidence
	result.Deterministic = product.Deterministic
	result.ObservedValues = product.ObservedValues
	result.ObservedKeys = product.ObservedKeys
	result.ObservedLocales = product.ObservedLocales
	result.PresentValues = product.PresentValues
	result.NonEmptyValues = product.NonEmptyValues
	result.InitialRevisionValues = product.InitialRevisionValues
	result.InvalidRevisionValues = product.InvalidRevisionValues
	result.Errors = append(result.Errors, product.Errors...)
	if !product.Deterministic {
		result.Errors = append(result.Errors, "repeated product canonical encoding differs")
	}
	if product.InvalidRevisionValues != 0 {
		result.Errors = append(result.Errors, "product read view contains non-initial value revisions")
	}
	result.PayloadBytes = len(product.Body)
	digest := sha256.Sum256(product.Body)
	result.PayloadSHA256 = hex.EncodeToString(digest[:])
	result.AllPresentNonEmpty = result.ObservedValues == result.ExpectedValues &&
		result.PresentValues == result.ExpectedValues && result.NonEmptyValues == result.ExpectedValues
	result.AllInitialRevision = result.ObservedValues == result.ExpectedValues &&
		result.InitialRevisionValues == result.ExpectedValues && result.InvalidRevisionValues == 0
	result.ContentValid = len(product.Body) != 0 && len(result.Errors) == 0 && result.Deterministic &&
		result.AllPresentNonEmpty && result.AllInitialRevision &&
		result.ObservedValues == result.ExpectedValues && result.ObservedKeys == result.ExpectedKeys &&
		result.ObservedLocales == result.ExpectedLocales

	basicEvidence := confirmProductCJSONv1Evidence(&evidence, &result.Blockers)
	coherentEvidence := productCJSONv1EvidenceCoherent(result, product, evidence)
	if !coherentEvidence {
		result.Blockers = append(result.Blockers, "product CJSONv1 structured evidence does not match actual canonical bytes, identity, scope, or revisions")
	}
	result.ProductCanonicalConfirmed = basicEvidence && coherentEvidence && len(product.Errors) == 0
	result.ProductAPISchemaConfirmed = result.ProductCanonicalConfirmed
	if result.ProductCanonicalConfirmed {
		result.ProductAPISchemaEvidence = evidence.SchemaSnapshot
	}
	result.ProductCanonicalJSON = result.ProductCanonicalConfirmed
	result.CJSONV1Compliant = result.ProductCanonicalConfirmed
	result.ReferenceAcceptanceValid = result.ContentValid && result.ProductCanonicalConfirmed
	result.Valid = result.ReferenceAcceptanceValid
	return result
}

func productCJSONv1EvidenceCoherent(result NamespaceReadViewValidation, product ProductCJSONv1ReadViewResult, evidence ProductCJSONv1ReadViewEvidence) bool {
	actualHash := "sha256:" + result.PayloadSHA256
	if product.SchemaVersion == "" || product.SchemaVersion != evidence.SchemaSnapshot ||
		product.Format != ProductCJSONv1Format || product.Compliance == "" || product.Compliance != evidence.CodecConformance ||
		product.MediaType != ProductCJSONv1MediaType || evidence.MediaType != ProductCJSONv1MediaType ||
		product.ContentEncoding != ProductCJSONv1Encoding || evidence.ContentEncoding != ProductCJSONv1Encoding ||
		evidence.SchemaSHA256 == "" || evidence.CodecVersion == "" ||
		evidence.PayloadSHA256 != actualHash || evidence.RepresentationSHA256 != actualHash ||
		evidence.Application != result.Application || evidence.Environment != result.Environment ||
		evidence.Namespace == nil || *evidence.Namespace != result.Namespace ||
		evidence.ContentRevision == "" || evidence.StructureRevision == "" || evidence.ExportStructureHash == "" {
		return false
	}
	return true
}

func confirmProductCJSONv1Evidence(evidence *ProductCJSONv1ReadViewEvidence, blockers *[]string) bool {
	confirmed := true
	if evidence == nil || strings.TrimSpace(evidence.SchemaSnapshot) == "" {
		*blockers = append(*blockers, "reference acceptance requires product CJSONv1 snapshot schema evidence")
		confirmed = false
	}
	if evidence == nil || strings.TrimSpace(evidence.CodecConformance) == "" {
		*blockers = append(*blockers, "reference acceptance requires product CJSONv1 codec conformance evidence")
		confirmed = false
	}
	if evidence == nil || !evidence.ReadViewConfirmed {
		*blockers = append(*blockers, "reference acceptance requires confirmed product canonical read-view validation")
		confirmed = false
	}
	return confirmed
}

type namespaceReadEnvelope struct {
	SchemaVersion        string          `json:"schema_version"`
	DatasetSchemaVersion string          `json:"dataset_schema_version"`
	Profile              ProfileMetadata `json:"profile"`
	Seed                 string          `json:"seed"`
	SeedHex              string          `json:"seed_hex"`
	Format               string          `json:"format"`
	Compliance           string          `json:"compliance"`
	ProductCanonicalJSON bool            `json:"product_canonical_json"`
	CJSONV1Compliant     bool            `json:"cjson_v1_compliant"`
	InitialValueRevision string          `json:"initial_value_revision"`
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

func checkReadEnvelopeMetadata(result *NamespaceReadViewValidation, envelope namespaceReadEnvelope) {
	if envelope.SchemaVersion != result.SchemaVersion || envelope.DatasetSchemaVersion != result.DatasetSchemaVersion ||
		envelope.Profile != result.Profile || envelope.Seed != result.Seed || envelope.SeedHex != result.SeedHex {
		result.Errors = append(result.Errors, "JSON schema, profile, or seed metadata does not match the generator")
	}
	if envelope.Format != result.Format || envelope.Compliance != result.Compliance ||
		envelope.ProductCanonicalJSON || envelope.CJSONV1Compliant {
		result.Errors = append(result.Errors, "JSON format does not retain the explicit benchmark-only non-CJSONv1 label")
	}
	if envelope.InitialValueRevision != result.InitialValueRevision {
		result.Errors = append(result.Errors, "JSON initial value revision does not match the generator")
	}
	if envelope.Application != result.Application || envelope.Environment != result.Environment || envelope.Namespace != result.Namespace {
		result.Errors = append(result.Errors, "JSON scope metadata does not match the requested namespace")
	}
	if envelope.KeyCount != result.ExpectedKeys || envelope.ValueCount != result.ExpectedValues {
		result.Errors = append(result.Errors, "JSON count metadata does not match the shape")
	}
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("dataset: generated JSON has multiple top-level values")
		}
		return fmt.Errorf("dataset: trailing generated JSON: %w", err)
	}
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
