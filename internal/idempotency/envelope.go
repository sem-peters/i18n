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

// bodyCarryingReceiptOperations is the closed set of registered operationIds
// whose wire request carries a canonical request body AND requires the
// X-I18N-Receipt capability (ADR-0016; coordinator rulings R-M and R-S,
// recorded in ADR-0053):
//
//   - applyPreviousCopy — the copy-apply-v1.schema.json canonical body
//     (schemaVersion/kind/sourceContentRevision/targetContentRevision/
//     structureRevision/changeSetHash);
//   - applyExactReplace — the desired-state JSON or NDJSON body.
//
// The RECEIPT-AWARE constructors enforce these operations' rules (rulings
// R-M/R-S): HashNoBodyEnvelopeWithReceipt rejects them outright (they must
// hash their canonical bodies), and HashBodyEnvelopeWithReceipt rejects an
// empty receipt for them (an apply flow fails closed without its receipt,
// ADR-0011 section 68). HashEnvelope additionally rejects the dangerous
// collapse — one of these operations hashed as no-body WITH a receipt
// presented — because distinct request bodies would collapse into one payload
// hash. The generic receipt-less path (HashNoBodyEnvelope / HashEnvelope
// without a receipt) stays unrestricted: pre-receipt fixtures and suites hash
// arbitrary operationIds there (for example the P2-001 write_idempotency
// suite's applyExactReplace fixture cases), and the ruling scopes its
// enforcement to the receipt-aware constructors. The values are the exact
// operationIds registered in api/openapi/v1/openapi.json; the receipts package
// pins them against its own binding constants in tests (this package cannot
// import receipts — the dependency direction is receipts tests →
// idempotency). The set must grow if a future registered operation combines a
// canonical body with a required receipt.
var bodyCarryingReceiptOperations = map[string]struct{}{
	"applyPreviousCopy": {},
	"applyExactReplace": {},
}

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
	// R-M collapse guard at the single choke point: a body-carrying receipt
	// operation hashed as no-body WITH a receipt presented would collapse
	// distinct request bodies into one payload hash. The receipt-less generic
	// path stays unrestricted (see bodyCarryingReceiptOperations); the
	// receipt-aware constructors enforce the full rules (R-M/R-S).
	if _, ok := bodyCarryingReceiptOperations[envelope.Operation]; ok &&
		envelope.Body.MediaType == MediaTypeNone && envelope.Receipt != "" {
		return "", fmt.Errorf("%w: operation %q carries a canonical request body and must not be hashed as no-body; use HashBodyEnvelopeWithReceipt", ErrInvalidRequest, envelope.Operation)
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
// It is the generic RECEIPT-LESS no-body constructor: it stays unrestricted
// across operationIds because pre-receipt fixtures and suites hash arbitrary
// operation names through it (for example the P2-001 write_idempotency
// suite's applyExactReplace fixture cases). Receipt-bearing flows use the
// receipt-aware constructors below, which enforce the apply rules (rulings
// R-M/R-S, recorded in ADR-0053).
func HashNoBodyEnvelope(operation, applicationScope, method, route string, path map[string]string, query map[string][]string) (string, error) {
	return HashEnvelope(Envelope{
		Operation:        operation,
		ApplicationScope: applicationScope,
		Target:           Target{Method: method, Route: route, Path: path, Query: query},
		Body:             NoBody(),
	})
}

// HashNoBodyEnvelopeWithReceipt is the receipt-aware constructor for TRULY
// NO-BODY operations — request flows that present an X-I18N-Receipt
// capability but carry no request body. The opaque receipt token is hashed
// into the canonical envelope whenever present, so same-key retries
// presenting different receipts produce DIFFERENT payload hashes and a
// mismatch is 409 idempotency_payload_mismatch instead of a silent replay.
//
// Note on intended consumers: the receipt-bound diff-review presentation
// routes (GET diffs:preview/values|keys|export) do NOT use idempotency
// envelopes — they are read-only receipt-Check flows, and validateTarget
// below accepts only POST/PUT/PATCH/DELETE anyway. This constructor exists
// as a guardrail for the P4-006/P4-007 POST apply flows: a no-body POST
// that presents a receipt hashes it into the envelope so a same-key retry
// presenting a different receipt is a 409 mismatch, never a silent replay.
//
// It REJECTS the body-carrying receipt operations (copy-apply,
// exact-replace apply): those have canonical request bodies and must use
// HashBodyEnvelopeWithReceipt — hashing them as no-body would collapse
// distinct request bodies into one payload hash (coordinator ruling R-M,
// recorded in ADR-0053; enforced again at the HashEnvelope choke point).
//
// An empty receipt produces exactly the HashNoBodyEnvelope hash — the
// receipt-less flow semantics are preserved byte-for-byte, so existing
// receipt-less records (localLogout and friends) still replay and the
// published hash-*.json fixtures remain valid. A non-empty receipt must
// match the opaque receipt grammar; HashEnvelope enforces it.
func HashNoBodyEnvelopeWithReceipt(operation, applicationScope, method, route string, path map[string]string, query map[string][]string, receipt string) (string, error) {
	if _, ok := bodyCarryingReceiptOperations[operation]; ok {
		return "", fmt.Errorf("%w: operation %q carries a canonical request body and must not be hashed as no-body; use HashBodyEnvelopeWithReceipt", ErrInvalidRequest, operation)
	}
	return HashEnvelope(Envelope{
		Operation:        operation,
		ApplicationScope: applicationScope,
		Target:           Target{Method: method, Route: route, Path: path, Query: query},
		Body:             NoBody(),
		Receipt:          receipt,
	})
}

// HashBodyEnvelopeWithReceipt builds the envelope for a receipt-bearing
// operation that carries a canonical request body — copy-apply
// (copy-apply-v1.schema.json) and exact-replace apply (the desired-state
// JSON or NDJSON body) — and hashes it with the receipt included
// (ADR-0016: "Apply adds X-I18N-Receipt, whose exact value is also included
// in the API-008 envelope under receipt"; coordinator rulings R-M/R-S,
// recorded in ADR-0053).
//
// body is the operation's canonical body representation and must NOT be
// NoBody() — no-body receipt operations use HashNoBodyEnvelopeWithReceipt.
// For the body-carrying apply operations the receipt is REQUIRED and must
// match the opaque receipt grammar: an apply flow fails closed without it
// (ADR-0011 section 68) — this constructor rejects an empty receipt for
// those operations (ruling R-S).
func HashBodyEnvelopeWithReceipt(operation, applicationScope, method, route string, path map[string]string, query map[string][]string, body Body, receipt string) (string, error) {
	if body.MediaType == MediaTypeNone {
		return "", fmt.Errorf("%w: HashBodyEnvelopeWithReceipt requires a canonical request body; no-body receipt operations use HashNoBodyEnvelopeWithReceipt", ErrInvalidRequest)
	}
	if _, ok := bodyCarryingReceiptOperations[operation]; ok && receipt == "" {
		return "", fmt.Errorf("%w: operation %q requires the X-I18N-Receipt capability in the envelope; an apply flow without a receipt fails closed (ADR-0011 section 68)", ErrInvalidRequest, operation)
	}
	return HashEnvelope(Envelope{
		Operation:        operation,
		ApplicationScope: applicationScope,
		Target:           Target{Method: method, Route: route, Path: path, Query: query},
		Body:             body,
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
