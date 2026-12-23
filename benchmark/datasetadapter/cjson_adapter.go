package datasetadapter

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
)

const (
	CJSONFormatJSON   = "canonical-json"
	CJSONFormatNDJSON = "canonical-ndjson"
)

// EncodeCJSONView emits either product snapshot format with the production
// codec. NDJSON hashes are obtained by parsing the actual framed bytes.
func EncodeCJSONView(ctx context.Context, snapshot canonical.Snapshot, format string) (CJSONView, error) {
	if ctx == nil {
		return CJSONView{}, errors.New("datasetadapter: nil context")
	}
	if format == CJSONFormatJSON {
		return EncodeCJSONNamespaceView(snapshot)
	}
	if format != CJSONFormatNDJSON {
		return CJSONView{}, fmt.Errorf("datasetadapter: unsupported CJSON format %q", format)
	}
	var body bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(ctx, &body, snapshot); err != nil {
		return CJSONView{}, err
	}
	_, hashes, err := canonical.ParseSnapshotNDJSON(body.Bytes())
	if err != nil {
		return CJSONView{}, err
	}
	return CJSONView{Snapshot: snapshot, Body: body.Bytes(), MediaType: canonical.NDJSONMediaType,
		ContentEncoding: CJSONViewEncoding, PayloadSHA256: hashes.PayloadSHA256,
		RepresentationSHA256: hashes.RepresentationSHA256, RecordCount: hashes.RecordCount, ByteCount: hashes.ByteCount}, nil
}

// NewCJSONView encodes and independently validates one actual representation.
func NewCJSONView(ctx context.Context, snapshot canonical.Snapshot, format string) (CJSONView, CJSONViewValidation, error) {
	view, err := EncodeCJSONView(ctx, snapshot, format)
	if err != nil {
		return CJSONView{}, CJSONViewValidation{}, err
	}
	validation := validateCJSONView(view, snapshot, CJSONViewEvidence{}, false)
	view.Evidence = validation.Evidence
	if !validation.Valid {
		return view, validation, errors.New("datasetadapter: canonical view validation failed: " + strings.Join(validation.Errors, "; "))
	}
	return view, validation, nil
}

// ValidateCJSONView independently validates actual JSON or NDJSON bytes and
// requires exact structured evidence for Valid.
func ValidateCJSONView(view CJSONView, expected canonical.Snapshot, supplied CJSONViewEvidence) (CJSONViewValidation, error) {
	if view.Body == nil {
		return CJSONViewValidation{}, errors.New("datasetadapter: nil canonical body")
	}
	return validateCJSONView(view, expected, supplied, true), nil
}

func validateCJSONView(view CJSONView, expected canonical.Snapshot, supplied CJSONViewEvidence, requireSupplied bool) CJSONViewValidation {
	if view.MediaType == canonical.JSONMediaType {
		return validateCJSONNamespaceView(view, expected, supplied, requireSupplied)
	}
	if view.MediaType != canonical.NDJSONMediaType {
		result := CJSONViewValidation{Errors: []string{"wrong canonical media type"}}
		return result
	}
	result := CJSONViewValidation{}
	parsed, hashes, err := canonical.ParseSnapshotNDJSON(view.Body)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result
	}
	var reemitted bytes.Buffer
	if err := canonical.WriteSnapshotNDJSON(context.Background(), &reemitted, parsed); err != nil {
		result.Errors = append(result.Errors, err.Error())
	} else if !bytes.Equal(reemitted.Bytes(), view.Body) {
		result.Errors = append(result.Errors, "canonical NDJSON re-emission or strict framing differs")
	}
	if !canonical.Equal(parsed, expected) {
		result.Errors = append(result.Errors, "parsed NDJSON semantics differ from expected snapshot")
	}
	if view.ContentEncoding != CJSONViewEncoding {
		result.Errors = append(result.Errors, "content encoding is not identity")
	}
	if view.PayloadSHA256 != hashes.PayloadSHA256 || view.RepresentationSHA256 != hashes.RepresentationSHA256 ||
		view.RecordCount != hashes.RecordCount || view.ByteCount != hashes.ByteCount {
		result.Errors = append(result.Errors, "NDJSON payload/representation hash, record count, or byte count differs")
	}
	expectedRecords := uint64(1)
	for _, namespace := range expected.Namespaces {
		expectedRecords += uint64(len(namespace.Keys))
	}
	if hashes.RecordCount != expectedRecords {
		result.Errors = append(result.Errors, "NDJSON record count does not match header plus keys")
	}
	computed := CJSONViewEvidence{
		SchemaSnapshot: CJSONViewSchema, SchemaSHA256: CJSONViewSchemaSHA256,
		CodecConformance: CJSONViewCodec, CodecVersion: CJSONViewCodecVersion,
		ReadViewConfirmed: len(result.Errors) == 0, MediaType: view.MediaType, ContentEncoding: view.ContentEncoding,
		PayloadSHA256: hashes.PayloadSHA256, RepresentationSHA256: hashes.RepresentationSHA256,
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

// CJSONViewETag computes algorithm v1 from the actual uncompressed body and
// the parsed coherent target/revision vector. No incarnation/ABA input exists.
func CJSONViewETag(view CJSONView) (canonical.ETag, canonical.Snapshot, error) {
	var zero canonical.ETag
	format, err := cjsonViewFormat(view.MediaType)
	if err != nil {
		return zero, canonical.Snapshot{}, err
	}
	var snapshot canonical.Snapshot
	switch format {
	case CJSONFormatJSON:
		snapshot, err = canonical.ParseSnapshot(view.Body)
	case CJSONFormatNDJSON:
		snapshot, _, err = canonical.ParseSnapshotNDJSON(view.Body)
	}
	if err != nil {
		return zero, canonical.Snapshot{}, err
	}
	if !canonical.Equal(snapshot, view.Snapshot) {
		return zero, canonical.Snapshot{}, errors.New("datasetadapter: ETag snapshot differs from actual body")
	}
	representationHash := canonical.SHA256(view.Body)
	if view.RepresentationSHA256 != representationHash {
		return zero, canonical.Snapshot{}, errors.New("datasetadapter: ETag representation hash differs from actual body")
	}
	etag, err := canonical.ComputeETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target:              canonical.ETagTarget{Application: snapshot.Target.Application, Environment: snapshot.Target.Environment, Namespace: snapshot.Namespace},
		Format:              format, ContentRevision: snapshot.RevisionVector.ContentRevision,
		ExportStructureHash: snapshot.RevisionVector.ExportStructureHash, RepresentationSHA256: representationHash,
	})
	if err != nil {
		return zero, canonical.Snapshot{}, err
	}
	return etag, snapshot, nil
}

// CJSONHTTPResponse is a small conditional-response model, not a running
// server or backend proof. Gzip bytes are generated deterministically from the
// validated uncompressed representation; its corresponding validator is weak.
type CJSONHTTPResponse struct {
	StatusCode           int
	Header               http.Header
	Body                 []byte
	Snapshot             canonical.Snapshot
	ETag                 canonical.ETag
	RepresentationSHA256 string
}

// ConditionalCJSONResponse applies weak If-None-Match comparison and returns
// coherent revision/validator headers. A stale validator returns 200 and the
// new body; a current validator may return 304 without a body.
func ConditionalCJSONResponse(view CJSONView, ifNoneMatch, contentEncoding string) (CJSONHTTPResponse, error) {
	validation := validateCJSONView(view, view.Snapshot, CJSONViewEvidence{}, false)
	if !validation.Valid {
		return CJSONHTTPResponse{}, errors.New("datasetadapter: cannot condition an invalid canonical view: " + strings.Join(validation.Errors, "; "))
	}
	etag, snapshot, err := CJSONViewETag(view)
	if err != nil {
		return CJSONHTTPResponse{}, err
	}
	if contentEncoding == "" {
		contentEncoding = CJSONViewEncoding
	}
	if contentEncoding != CJSONViewEncoding && contentEncoding != "gzip" {
		return CJSONHTTPResponse{}, fmt.Errorf("datasetadapter: unsupported content encoding %q", contentEncoding)
	}
	header := make(http.Header)
	header.Set("Content-Type", view.MediaType)
	header.Set("Content-Encoding", contentEncoding)
	header.Set("Vary", "Accept-Encoding")
	header.Set("Content-Revision", snapshot.RevisionVector.ContentRevision)
	header.Set("Structure-Revision", snapshot.RevisionVector.StructureRevision)
	header.Set("Export-Structure-Hash", snapshot.RevisionVector.ExportStructureHash)
	if contentEncoding == "gzip" {
		header.Set("ETag", etag.Weak)
	} else {
		header.Set("ETag", etag.Strong)
	}
	status := canonical.ConditionalStatus(ifNoneMatch, etag)
	response := CJSONHTTPResponse{StatusCode: status, Header: header, Snapshot: snapshot, ETag: etag, RepresentationSHA256: canonical.SHA256(view.Body)}
	if status == 304 {
		return response, nil
	}
	if contentEncoding == "gzip" {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		writer.ModTime = time.Unix(0, 0)
		if _, err := writer.Write(view.Body); err != nil {
			return CJSONHTTPResponse{}, err
		}
		if err := writer.Close(); err != nil {
			return CJSONHTTPResponse{}, err
		}
		response.Body = compressed.Bytes()
	} else {
		response.Body = append([]byte(nil), view.Body...)
	}
	return response, nil
}

func cjsonViewFormat(mediaType string) (string, error) {
	switch mediaType {
	case canonical.JSONMediaType:
		return CJSONFormatJSON, nil
	case canonical.NDJSONMediaType:
		return CJSONFormatNDJSON, nil
	default:
		return "", fmt.Errorf("datasetadapter: unsupported canonical media type %q", mediaType)
	}
}
