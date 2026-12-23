package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/sempeters/i18n/internal/canonical"
)

// Base media types used inside the ADR-0011 envelope body representation.
// The envelope carries the normalized base media type without parameters
// (ADR-0011 section 2: "normalized base media type"), which is why these
// differ from canonical.JSONMediaType's "; schema=1" response form.
const (
	// MediaTypeCanonicalJSON is the canonical JSON body media type.
	MediaTypeCanonicalJSON = "application/vnd.i18n.canonical+json"
	// MediaTypeCanonicalNDJSON is the canonical NDJSON body media type.
	MediaTypeCanonicalNDJSON = "application/vnd.i18n.canonical+ndjson"
	// MediaTypeOrdinaryJSON is the ordinary application/json body media type.
	MediaTypeOrdinaryJSON = "application/json"
	// MediaTypeNone marks a no-body mutation.
	MediaTypeNone = "none"
)

// EmptySHA256 is the SHA-256 of the empty byte string, the payload hash of a
// no-body mutation (ADR-0011 section 2).
const EmptySHA256 = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

var (
	canonicalNamePattern = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	receiptPattern       = regexp.MustCompile(`^r1_[A-Za-z0-9_-]{43}$`)
	contentSchemaPattern = regexp.MustCompile(`^https://github\.com/sempeters/i18n/api/openapi/v1/openapi\.json#/components/schemas/[A-Za-z][A-Za-z0-9]*$`)
)

// Envelope is the closed ADR-0011 section 2 hash input. Large bodies are
// represented only by their canonical body hash; the raw body is never
// retained in the envelope or the idempotency record.
type Envelope struct {
	Operation        string
	ApplicationScope string
	Target           Target
	Body             Body
	// Receipt is the optional opaque X-I18N-Receipt token for copy and
	// exact-replace apply; when present it is hashed into the envelope so
	// changing receipts changes the payload hash.
	Receipt string
	// IfMatch is the optional conditional header value hashed into the
	// envelope when the operation contract requires it.
	IfMatch string
}

// Target is the decoded request target: the method, the matched OpenAPI route
// template (never a client-supplied string), the decoded path parameter
// values, and the query map of exact string values.
type Target struct {
	Method string
	Route  string
	Path   map[string]string
	Query  map[string][]string
}

// Body is the body representation inside the envelope.
type Body struct {
	MediaType     string
	ContentSchema string // only valid for MediaTypeOrdinaryJSON
	SchemaVersion int
	RecordCount   *int // only valid for MediaTypeCanonicalNDJSON
	PayloadSHA256 string
}

// NoBody returns the no-body representation: mediaType "none" and the SHA-256
// of the empty byte string, with no schemaVersion or recordCount.
func NoBody() Body {
	return Body{MediaType: MediaTypeNone, PayloadSHA256: EmptySHA256}
}

// HashEnvelope constructs the closed CJSONv1 idempotency-request envelope and
// returns "sha256:" plus the lowercase hex SHA-256 over its canonical bytes.
// The output is byte-compatible with docs/contract/fixtures/idempotency/
// hash-*.json (pinned by the package golden tests).
func HashEnvelope(envelope Envelope) (string, error) {
	if !operationPattern.MatchString(envelope.Operation) {
		return "", fmt.Errorf("%w: operation %q", ErrInvalidRequest, envelope.Operation)
	}
	if !applicationScopePattern.MatchString(envelope.ApplicationScope) {
		return "", fmt.Errorf("%w: application scope %q", ErrInvalidRequest, envelope.ApplicationScope)
	}
	if envelope.Receipt != "" && !receiptPattern.MatchString(envelope.Receipt) {
		return "", fmt.Errorf("%w: receipt", ErrInvalidRequest)
	}
	if envelope.IfMatch != "" && (!utf8.ValidString(envelope.IfMatch) || strings.ContainsAny(envelope.IfMatch, "\r\n")) {
		return "", fmt.Errorf("%w: ifMatch", ErrInvalidRequest)
	}
	if err := validateTarget(envelope.Target); err != nil {
		return "", err
	}
	body, err := canonicalBody(envelope.Body)
	if err != nil {
		return "", err
	}
	target := map[string]any{
		"method": envelope.Target.Method,
		"route":  envelope.Target.Route,
		"path":   stringMapToAny(envelope.Target.Path),
		"query":  queryMapToAny(envelope.Target.Query),
	}
	document := map[string]any{
		"schemaVersion":    1,
		"kind":             "idempotency-request",
		"hashAlgorithm":    "cjson-v1-sha256",
		"operation":        envelope.Operation,
		"applicationScope": envelope.ApplicationScope,
		"target":           target,
		"body":             body,
	}
	if envelope.Receipt != "" {
		document["receipt"] = envelope.Receipt
	}
	if envelope.IfMatch != "" {
		document["ifMatch"] = envelope.IfMatch
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("%w: canonical envelope: %v", ErrInvalidRequest, err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// HashNoBodyEnvelope builds the envelope for a no-body mutation (the
// localLogout shape: mediaType "none", empty-body SHA-256) and hashes it.
// It is the RECEIPT-LESS constructor: receipt-bearing no-body flows (copy
// apply, exact-replace apply) must use HashNoBodyEnvelopeWithReceipt —
// hashing a receipt flow without its receipt token makes every receipt
// produce the same payload hash, so a same-key retry presenting a different
// receipt would replay instead of returning 409 idempotency_payload_mismatch
// (P4-003 fix round, finding D).
func HashNoBodyEnvelope(operation, applicationScope, method, route string, path map[string]string, query map[string][]string) (string, error) {
	return HashEnvelope(Envelope{
		Operation:        operation,
		ApplicationScope: applicationScope,
		Target:           Target{Method: method, Route: route, Path: path, Query: query},
		Body:             NoBody(),
	})
}

// HashNoBodyEnvelopeWithReceipt is the receipt-aware no-body constructor
// (P4-003 fix round, finding D): the opaque X-I18N-Receipt token is hashed
// into the canonical envelope whenever present, so no-body operations (copy
// apply, exact-replace apply) with different receipt tokens produce
// DIFFERENT payload hashes and a same-key retry presenting a different
// receipt is 409 idempotency_payload_mismatch instead of a silent replay.
//
// An empty receipt produces exactly the HashNoBodyEnvelope hash — the
// receipt-less flow semantics are preserved byte-for-byte, so existing
// receipt-less records (localLogout and friends) still replay and the
// published hash-*.json fixtures remain valid. A non-empty receipt must
// match the opaque receipt grammar; HashEnvelope enforces it.
func HashNoBodyEnvelopeWithReceipt(operation, applicationScope, method, route string, path map[string]string, query map[string][]string, receipt string) (string, error) {
	return HashEnvelope(Envelope{
		Operation:        operation,
		ApplicationScope: applicationScope,
		Target:           Target{Method: method, Route: route, Path: path, Query: query},
		Body:             NoBody(),
		Receipt:          receipt,
	})
}

// HashCanonicalJSONBody validates CJSONv1 bytes and returns their prefixed
// SHA-256 for use as Body.PayloadSHA256.
func HashCanonicalJSONBody(raw []byte) (string, error) {
	if err := canonical.ValidateCanonicalBytes(raw); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return canonical.SHA256(raw), nil
}

func validateTarget(target Target) error {
	switch target.Method {
	case "POST", "PUT", "PATCH", "DELETE":
	default:
		return fmt.Errorf("%w: target method %q", ErrInvalidRequest, target.Method)
	}
	if target.Route != "/v1" && !strings.HasPrefix(target.Route, "/v1/") {
		return fmt.Errorf("%w: target route %q", ErrInvalidRequest, target.Route)
	}
	for name, value := range target.Path {
		if !canonicalNamePattern.MatchString(name) || !utf8.ValidString(value) || len(value) == 0 || len(value) > 255 {
			return fmt.Errorf("%w: target path parameter %q", ErrInvalidRequest, name)
		}
	}
	for name, values := range target.Query {
		if !canonicalNamePattern.MatchString(name) {
			return fmt.Errorf("%w: query name %q", ErrInvalidRequest, name)
		}
		for _, value := range values {
			if !utf8.ValidString(value) {
				return fmt.Errorf("%w: query value for %q is not valid UTF-8", ErrInvalidRequest, name)
			}
			if len(value) > 2048 {
				return fmt.Errorf("%w: query value for %q exceeds 2048 bytes", ErrInvalidRequest, name)
			}
		}
	}
	return nil
}

// canonicalBody renders the body representation object, enforcing the
// per-media-type metadata rules of ADR-0011 section 2.
func canonicalBody(body Body) (map[string]any, error) {
	if !sha256Pattern.MatchString(body.PayloadSHA256) {
		return nil, fmt.Errorf("%w: body payload hash %q", ErrInvalidRequest, body.PayloadSHA256)
	}
	if body.MediaType != MediaTypeOrdinaryJSON && body.ContentSchema != "" {
		return nil, fmt.Errorf("%w: contentSchema is only valid for ordinary application/json", ErrInvalidRequest)
	}
	result := map[string]any{"mediaType": body.MediaType, "payloadSha256": body.PayloadSHA256}
	switch body.MediaType {
	case MediaTypeCanonicalJSON:
		if body.SchemaVersion != 1 || body.RecordCount != nil {
			return nil, fmt.Errorf("%w: invalid canonical JSON body metadata", ErrInvalidRequest)
		}
		result["schemaVersion"] = 1
	case MediaTypeCanonicalNDJSON:
		if body.SchemaVersion != 1 || body.RecordCount == nil || *body.RecordCount < 0 {
			return nil, fmt.Errorf("%w: invalid canonical NDJSON body metadata", ErrInvalidRequest)
		}
		result["schemaVersion"] = 1
		result["recordCount"] = *body.RecordCount
	case MediaTypeOrdinaryJSON:
		if !contentSchemaPattern.MatchString(body.ContentSchema) || body.SchemaVersion != 1 || body.RecordCount != nil {
			return nil, fmt.Errorf("%w: invalid ordinary JSON body metadata", ErrInvalidRequest)
		}
		result["contentSchema"] = body.ContentSchema
		result["schemaVersion"] = 1
	case MediaTypeNone:
		if body.SchemaVersion != 0 || body.RecordCount != nil || body.PayloadSHA256 != EmptySHA256 {
			return nil, fmt.Errorf("%w: invalid no-body metadata", ErrInvalidRequest)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported body media type %q", ErrInvalidRequest, body.MediaType)
	}
	return result, nil
}

func stringMapToAny(input map[string]string) map[string]any {
	output := make(map[string]any, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

// queryMapToAny sorts each query name's values ascending and retains
// duplicates, so target and filters are hashed even when the body is empty.
func queryMapToAny(input map[string][]string) map[string]any {
	output := make(map[string]any, len(input))
	for key, values := range input {
		sorted := append([]string(nil), values...)
		sort.Strings(sorted)
		items := make([]any, len(sorted))
		for index, value := range sorted {
			items[index] = value
		}
		output[key] = items
	}
	return output
}
