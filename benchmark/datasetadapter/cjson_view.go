package datasetadapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/internal/canonical"
)

const (
	// CJSONViewMediaType is the product snapshot JSON media type.
	CJSONViewMediaType = canonical.JSONMediaType
	// CJSONViewEncoding is required for exact-byte benchmark evidence.
	CJSONViewEncoding = "identity"
	// CJSONViewSchema and CJSONViewCodec identify the reviewed product boundary.
	CJSONViewSchema       = "docs/contract/schemas/snapshot-v1.schema.json"
	CJSONViewSchemaSHA256 = "sha256:a449a79a2339e239c34a63f1cf46a1337192071c83eda4fdaa1569d64f8f8d04"
	CJSONViewCodec        = "internal/canonical/CJSONv1-snapshot-v1"
	CJSONViewCodecVersion = "1"
)

// CJSONSnapshotOptions supplies revision domains not stored by the generator.
// Empty content/structure revisions select the initial revision "1".
type CJSONSnapshotOptions struct {
	ContentRevision     string
	StructureRevision   string
	ExportStructureHash string
}

// CJSONViewEvidence is structured evidence produced from actual parsed bytes.
// It is not acceptable merely because its strings are non-empty or its boolean
// is true: ValidateCJSONNamespaceView recomputes and compares the whole value.
type CJSONViewEvidence struct {
	SchemaSnapshot       string                   `json:"schema_snapshot"`
	SchemaSHA256         string                   `json:"schema_sha256"`
	CodecConformance     string                   `json:"codec_conformance"`
	CodecVersion         string                   `json:"codec_version"`
	ReadViewConfirmed    bool                     `json:"read_view_confirmed"`
	MediaType            string                   `json:"media_type"`
	ContentEncoding      string                   `json:"content_encoding"`
	PayloadSHA256        string                   `json:"payload_sha256"`
	RepresentationSHA256 string                   `json:"representation_sha256"`
	Target               canonical.Target         `json:"target"`
	Namespace            *string                  `json:"namespace"`
	RevisionVector       canonical.RevisionVector `json:"revision_vector"`
}

// CJSONView is one uncompressed canonical JSON namespace representation.
type CJSONView struct {
	Snapshot             canonical.Snapshot
	Body                 []byte
	MediaType            string
	ContentEncoding      string
	PayloadSHA256        string
	RepresentationSHA256 string
	RecordCount          uint64
	ByteCount            int64
	Evidence             CJSONViewEvidence
}

// CJSONViewValidation reports actual codec/read-view validation separately
// from any benchmark performance or backend claim.
type CJSONViewValidation struct {
	Valid    bool
	Evidence CJSONViewEvidence
	Errors   []string
}

// BuildCJSONNamespaceSnapshot converts a small explicit namespace fixture. Every
// key must contain every declared locale; null/missing and empty string remain
// distinct, and each value retains its own revision.
func BuildCJSONNamespaceSnapshot(application, environment, namespace string, locales []string, values []dataset.Value, options CJSONSnapshotOptions) (canonical.Snapshot, error) {
	if application == "" || environment == "" || namespace == "" {
		return canonical.Snapshot{}, errors.New("datasetadapter: application, environment, and namespace are required")
	}
	if len(locales) == 0 {
		return canonical.Snapshot{}, errors.New("datasetadapter: at least one locale is required")
	}
	localeSet := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		if _, exists := localeSet[locale]; exists {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: duplicate locale %q", locale)
		}
		localeSet[locale] = struct{}{}
	}
	groups := make(map[string]map[string]dataset.Value)
	for _, value := range values {
		if value.Application != application || value.Environment != environment || value.Namespace != namespace {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: value scope %q/%q/%q does not match requested scope", value.Application, value.Environment, value.Namespace)
		}
		if _, ok := localeSet[value.Locale]; !ok {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: undeclared locale %q", value.Locale)
		}
		if groups[value.Key] == nil {
			groups[value.Key] = make(map[string]dataset.Value, len(locales))
		}
		if _, exists := groups[value.Key][value.Locale]; exists {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: duplicate key/locale %q/%q", value.Key, value.Locale)
		}
		groups[value.Key][value.Locale] = value
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	canonicalKeys := make([]canonical.Key, 0, len(keys))
	for _, key := range keys {
		group := groups[key]
		if len(group) != len(locales) {
			return canonical.Snapshot{}, fmt.Errorf("datasetadapter: key %q does not contain every locale", key)
		}
		item := canonical.Key{Key: key, Values: make(map[string]canonical.Value, len(locales)), Revisions: make(map[string]string, len(locales))}
		for _, locale := range locales {
			value, ok := group[locale]
			if !ok {
				return canonical.Snapshot{}, fmt.Errorf("datasetadapter: key %q omits locale %q", key, locale)
			}
			item.Values[locale] = canonical.Value{Text: value.Value, Present: value.Present}
			item.Revisions[locale] = value.Revision
		}
		canonicalKeys = append(canonicalKeys, item)
	}
	contentRevision := options.ContentRevision
	if contentRevision == "" {
		contentRevision = "1"
	}
	structureRevision := options.StructureRevision
	if structureRevision == "" {
		structureRevision = "1"
	}
	exportHash, err := canonical.ExportStructureHash(locales, []string{namespace})
	if err != nil {
		return canonical.Snapshot{}, err
	}
	if options.ExportStructureHash != "" && options.ExportStructureHash != exportHash {
		return canonical.Snapshot{}, fmt.Errorf("datasetadapter: export structure hash %q does not match computed %q", options.ExportStructureHash, exportHash)
	}
	namespaceCopy := namespace
	return canonical.Snapshot{
		Target: canonical.Target{Application: application, Environment: environment}, Namespace: &namespaceCopy,
		RevisionVector: canonical.RevisionVector{ContentRevision: contentRevision, StructureRevision: structureRevision, ExportStructureHash: exportHash},
		Locales:        append([]string(nil), locales...), Namespaces: []canonical.Namespace{{Slug: namespace, Keys: canonicalKeys}},
	}, nil
}

// NamespaceCJSONSnapshot converts one current generator namespace view. The
// generator's first-appearance locale order is its normative application order.
func NamespaceCJSONSnapshot(ctx context.Context, view dataset.NamespaceView, options CJSONSnapshotOptions) (canonical.Snapshot, error) {
	if ctx == nil {
		return canonical.Snapshot{}, errors.New("datasetadapter: nil context")
	}
	values, err := view.Values(ctx)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	locales := make([]string, 0, view.Count())
	seen := make(map[string]struct{})
	for _, value := range values {
		if _, ok := seen[value.Locale]; !ok {
			seen[value.Locale] = struct{}{}
			locales = append(locales, value.Locale)
		}
	}
	return BuildCJSONNamespaceSnapshot(view.Application(), view.Environment(), view.Namespace(), locales, values, options)
}

// EncodeCJSONNamespaceView uses the production MarshalSnapshot codec. It does
// not mark the view valid; validation is a separate independent parse step.
func EncodeCJSONNamespaceView(snapshot canonical.Snapshot) (CJSONView, error) {
	body, err := canonical.MarshalSnapshot(snapshot)
	if err != nil {
		return CJSONView{}, err
	}
	payloadHash, err := canonical.HashJSONPayload(body)
	if err != nil {
		return CJSONView{}, err
	}
	return CJSONView{Snapshot: snapshot, Body: body, MediaType: CJSONViewMediaType, ContentEncoding: CJSONViewEncoding,
		PayloadSHA256: payloadHash, RepresentationSHA256: canonical.SHA256(body), RecordCount: 1, ByteCount: int64(len(body))}, nil
}

// NewCJSONNamespaceView encodes and independently validates a snapshot, then
// attaches evidence derived from those actual bytes.
func NewCJSONNamespaceView(snapshot canonical.Snapshot) (CJSONView, CJSONViewValidation, error) {
	view, err := EncodeCJSONNamespaceView(snapshot)
	if err != nil {
		return CJSONView{}, CJSONViewValidation{}, err
	}
	validation := validateCJSONNamespaceView(view, snapshot, CJSONViewEvidence{}, false)
	view.Evidence = validation.Evidence
	if !validation.Valid {
		return view, validation, errors.New("datasetadapter: canonical namespace validation failed: " + strings.Join(validation.Errors, "; "))
	}
	return view, validation, nil
}

// ValidateCJSONNamespaceView independently parses the actual body with
// ParseSnapshot, requires exact canonical re-emission and semantic equality,
// and requires an exact structured schema+codec+read-view evidence match for
// Valid. Arbitrary evidence strings and self-attestation fail closed.
func ValidateCJSONNamespaceView(view CJSONView, expected canonical.Snapshot, supplied CJSONViewEvidence) (CJSONViewValidation, error) {
	if view.Body == nil {
		return CJSONViewValidation{}, errors.New("datasetadapter: nil canonical body")
	}
	return validateCJSONNamespaceView(view, expected, supplied, true), nil
}

func validateCJSONNamespaceView(view CJSONView, expected canonical.Snapshot, supplied CJSONViewEvidence, requireSupplied bool) CJSONViewValidation {
	result := CJSONViewValidation{}
	parsed, err := canonical.ParseSnapshot(view.Body)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result
	}
	reemitted, err := canonical.MarshalSnapshot(parsed)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
	} else if !bytes.Equal(reemitted, view.Body) {
		result.Errors = append(result.Errors, "canonical re-emission differs from actual bytes")
	}
	if !canonical.Equal(parsed, expected) {
		result.Errors = append(result.Errors, "parsed semantics differ from expected snapshot")
	}
	if view.MediaType != CJSONViewMediaType {
		result.Errors = append(result.Errors, "wrong canonical media type")
	}
	if view.ContentEncoding != CJSONViewEncoding {
		result.Errors = append(result.Errors, "content encoding is not identity")
	}
	payloadHash, hashErr := canonical.HashJSONPayload(view.Body)
	if hashErr != nil {
		result.Errors = append(result.Errors, hashErr.Error())
	}
	representationHash := canonical.SHA256(view.Body)
	if view.PayloadSHA256 != payloadHash || view.RepresentationSHA256 != representationHash || view.RecordCount != 1 || view.ByteCount != int64(len(view.Body)) {
		result.Errors = append(result.Errors, "payload/representation hash or byte metadata differs")
	}
	computed := CJSONViewEvidence{
		SchemaSnapshot: CJSONViewSchema, SchemaSHA256: CJSONViewSchemaSHA256,
		CodecConformance: CJSONViewCodec, CodecVersion: CJSONViewCodecVersion,
		ReadViewConfirmed: len(result.Errors) == 0, MediaType: view.MediaType, ContentEncoding: view.ContentEncoding,
		PayloadSHA256: payloadHash, RepresentationSHA256: representationHash,
		Target: parsed.Target, Namespace: cloneCJSONString(parsed.Namespace), RevisionVector: parsed.RevisionVector,
	}
	result.Evidence = computed
	evidenceMatches := reflect.DeepEqual(supplied, computed)
	if requireSupplied && (!supplied.ReadViewConfirmed || !evidenceMatches) {
		result.Errors = append(result.Errors, "structured schema+codec+read-view evidence does not match actual bytes")
	}
	result.Valid = len(result.Errors) == 0 && computed.ReadViewConfirmed && (!requireSupplied || evidenceMatches)
	return result
}

func cloneCJSONString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
