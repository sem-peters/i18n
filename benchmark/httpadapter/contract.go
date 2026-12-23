package httpadapter

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/sempeters/i18n/benchmark/runner"
)

const (
	// SHA256Prefix is the product contract's SHA-256 representation prefix.
	SHA256Prefix = "sha256:"
	// FormatCanonicalNDJSON is the product NDJSON read format. The runner's
	// original format constants predate the NDJSON product read-view boundary.
	FormatCanonicalNDJSON = "canonical-ndjson"
	// CanonicalNDJSONMediaType is the versioned product NDJSON media type.
	CanonicalNDJSONMediaType = "application/vnd.i18n.canonical+ndjson; schema=1"

	// EvidenceRepresentationSHA256 identifies the adapter-computed hash of the
	// exact response bytes. It is not an NDJSON idempotency payload hash.
	EvidenceRepresentationSHA256 = "representation_sha256"
	// EvidencePayloadSHA256 identifies the canonical prefixed payload hash in
	// the domain named by EvidencePayloadHashDomain.
	EvidencePayloadSHA256 = "payload_sha256"
	// EvidencePayloadHashDomain identifies the algorithm used for
	// EvidencePayloadSHA256.
	EvidencePayloadHashDomain = "payload_hash_domain"
)

// PayloadHashDomain names a payload hash algorithm. In particular, NDJSON's
// length-prefixed payload hash must never be replaced by the hash of its wire
// bytes, which include LF framing.
type PayloadHashDomain string

const (
	PayloadHashDomainJSONExactBytes       PayloadHashDomain = "cjson-v1-json-exact-bytes"
	PayloadHashDomainNDJSONLengthPrefixed PayloadHashDomain = "cjson-v1-ndjson-length-prefixed"
)

// PayloadEvidence is optional decoder-supplied payload evidence. The adapter
// independently computes the exact representation hash; decoders supply only
// the separate payload domain that cannot be derived by the generic transport.
// A decoder must compute this evidence from the same response stream.
type PayloadEvidence struct {
	PayloadSHA256 string
	Domain        PayloadHashDomain
}

// PayloadEvidenceDecoder is an additive interface for product decoders that
// can attest a payload hash domain while consuming the response stream. It is
// required for canonical NDJSON reads. Existing ResponseDecoder implementations
// remain valid for JSON and non-product mechanics.
type PayloadEvidenceDecoder interface {
	DecodeResponseWithPayloadEvidence(context.Context, runner.Request, *http.Response, io.Reader) (runner.Result, PayloadEvidence, error)
}

// ErrInvalidSHA256 identifies a malformed or ambiguous hash at the product
// integration boundary.
var ErrInvalidSHA256 = errors.New("httpadapter: invalid SHA-256")

// NormalizeSHA256 accepts the legacy bare lowercase hexadecimal form and the
// product's sha256:-prefixed form, and returns exactly one canonical prefix.
// It does not hash, decode, or normalize any payload bytes. Uppercase,
// whitespace-padded, malformed, and already-double-prefixed values are
// rejected rather than silently repaired.
func NormalizeSHA256(value string) (string, error) {
	digits := value
	if strings.HasPrefix(value, SHA256Prefix) {
		digits = strings.TrimPrefix(value, SHA256Prefix)
	}
	if len(digits) != sha256HexLength || strings.Contains(digits, SHA256Prefix) {
		return "", fmt.Errorf("%w: got %q, want sha256:<64 lowercase hex> or <64 lowercase hex>", ErrInvalidSHA256, value)
	}
	for _, character := range digits {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return "", fmt.Errorf("%w: got %q, want lowercase hexadecimal", ErrInvalidSHA256, value)
		}
	}
	if _, err := hex.DecodeString(digits); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSHA256, err)
	}
	return SHA256Prefix + digits, nil
}

const sha256HexLength = 64

// NormalizeRequest canonicalizes the expected response hash on a copy of a
// namespace/environment read request. Request payload bytes, write/input
// hashes, and all product-specific idempotency inputs are deliberately left
// untouched: an API-008 envelope hash is not the same hash domain as an exact
// HTTP representation hash. Callers that compare read requests and results
// themselves must use the returned request on both sides.
func NormalizeRequest(request runner.Request) (runner.Request, error) {
	if !isReadOperation(request.Operation) || request.ExpectedPayloadSHA256 == "" {
		return request, nil
	}
	normalized, err := NormalizeSHA256(request.ExpectedPayloadSHA256)
	if err != nil {
		return runner.Request{}, fmt.Errorf("expected payload SHA-256: %w", err)
	}
	request.ExpectedPayloadSHA256 = normalized
	return request, nil
}

type digestForm uint8

const (
	digestFormPrefixed digestForm = iota
	digestFormBare
)

// normalizeTargetRequest retains the caller's validated lexical form for the
// temporary runner-compatibility bridge. The normalized request is used inside
// the adapter; the original request outside Target.Do is not mutated.
func normalizeTargetRequest(request runner.Request, requirePrefixed bool) (runner.Request, digestForm, error) {
	original := request.ExpectedPayloadSHA256
	normalized, err := NormalizeRequest(request)
	if err != nil {
		return runner.Request{}, digestFormPrefixed, err
	}
	form := digestFormPrefixed
	if original != "" && !strings.HasPrefix(original, SHA256Prefix) {
		if requirePrefixed && isReadOperation(request.Operation) {
			return runner.Request{}, digestFormPrefixed, errors.New("httpadapter: bare expected SHA-256 is disabled by RequirePrefixedSHA256")
		}
		form = digestFormBare
	}
	return normalized, form, nil
}

func prefixDigest(digest []byte) string {
	return SHA256Prefix + hex.EncodeToString(digest)
}

func formatNormalizedDigest(normalized string, form digestForm) string {
	if form == digestFormBare {
		return strings.TrimPrefix(normalized, SHA256Prefix)
	}
	return normalized
}

type readContract struct {
	format    string
	accept    string
	canonical bool
}

func contractForRequest(request runner.Request) (readContract, error) {
	if !isReadOperation(request.Operation) {
		return readContract{}, nil
	}
	switch request.Format {
	case "", runner.FormatCanonicalJSON:
		return readContract{format: runner.FormatCanonicalJSON, accept: runner.CanonicalMediaType, canonical: true}, nil
	case FormatCanonicalNDJSON:
		return readContract{format: FormatCanonicalNDJSON, accept: CanonicalNDJSONMediaType, canonical: true}, nil
	case runner.FormatBenchmarkJSON:
		// Benchmark-owned JSON remains explicitly non-product. It can exercise
		// transport mechanics without being labeled as CJSONv1 evidence.
		return readContract{format: runner.FormatBenchmarkJSON, accept: "application/json"}, nil
	default:
		return readContract{}, fmt.Errorf("httpadapter: unsupported read format %q", request.Format)
	}
}

func isReadOperation(operation runner.Operation) bool {
	return operation == runner.OperationNamespaceRead || operation == runner.OperationFullEnvironmentRead
}

func validateRequestContract(request runner.Request, contract readContract) error {
	if !isReadOperation(request.Operation) {
		return nil
	}
	if request.ContentEncoding != "" && !strings.EqualFold(request.ContentEncoding, runner.EncodingIdentity) {
		return fmt.Errorf("httpadapter: request content encoding = %q, want identity", request.ContentEncoding)
	}
	// Empty Format is retained as the legacy default-Accept mechanics path.
	// Explicit product formats must make the same identity requirement that the
	// runner checks before reference evaluation.
	if contract.canonical && request.Format != "" && request.ContentEncoding == "" {
		return errors.New("httpadapter: explicit canonical reads require request content encoding identity")
	}
	return nil
}

func headerValues(header http.Header, name string) []string {
	var values []string
	for candidate, entries := range header {
		if strings.EqualFold(candidate, name) {
			values = append(values, entries...)
		}
	}
	return values
}

func headerPresent(header http.Header, name string) bool {
	for candidate := range header {
		if strings.EqualFold(candidate, name) {
			return true
		}
	}
	return false
}

func headerValue(header http.Header, name string) string {
	values := headerValues(header, name)
	if len(values) == 0 {
		return ""
	}
	return strings.Join(values, ",")
}

func validateAcceptHeader(header http.Header, contract readContract) error {
	if !contract.canonical || !headerPresent(header, "Accept") {
		return nil
	}
	values := headerValues(header, "Accept")
	if len(values) != 1 {
		return errors.New("httpadapter: canonical reads require exactly one Accept media type")
	}
	return validateMediaType(values[0], contract.accept, "Accept")
}

func validateResponseContract(response *http.Response, result runner.Result, contract readContract) error {
	if !contract.canonical {
		return nil
	}
	if response.StatusCode == http.StatusPartialContent || response.StatusCode == http.StatusNotModified {
		return fmt.Errorf("httpadapter: canonical benchmark reads require a complete 200 response; status %d needs runner-owned partial/conditional state", response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		// HTTP error status handling remains with the runner. Do not turn an
		// error body into canonical payload evidence.
		return nil
	}
	var errs []error
	if result.Format != contract.format {
		errs = append(errs, fmt.Errorf("httpadapter: canonical response format = %q, want %q", result.Format, contract.format))
	}
	if result.ContentEncoding != runner.EncodingIdentity {
		errs = append(errs, fmt.Errorf("httpadapter: canonical response encoding = %q, want identity", result.ContentEncoding))
	}
	if err := validateMediaType(headerValue(response.Header, "Content-Type"), contract.accept, "Content-Type"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validateMediaType(actual, expected, field string) error {
	if actual == "" {
		return fmt.Errorf("httpadapter: canonical %s is missing", field)
	}
	actualMediaType, actualParameters, err := mime.ParseMediaType(actual)
	if err != nil {
		return fmt.Errorf("httpadapter: invalid canonical %s %q: %w", field, actual, err)
	}
	expectedMediaType, expectedParameters, err := mime.ParseMediaType(expected)
	if err != nil {
		return fmt.Errorf("httpadapter: invalid expected canonical media type %q: %w", expected, err)
	}
	if actualMediaType != expectedMediaType || actualParameters["schema"] != expectedParameters["schema"] {
		return fmt.Errorf("httpadapter: canonical %s = %q, want media type %q with schema=%q", field, actual, expectedMediaType, expectedParameters["schema"])
	}
	return nil
}

func responseContentEncoding(header http.Header) string {
	value := headerValue(header, "Content-Encoding")
	if value == "" || strings.EqualFold(strings.TrimSpace(value), runner.EncodingIdentity) {
		return runner.EncodingIdentity
	}
	return value
}

func cloneEvidence(evidence map[string]string) map[string]string {
	clone := make(map[string]string, len(evidence)+3)
	for key, value := range evidence {
		clone[key] = value
	}
	return clone
}
