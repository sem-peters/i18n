package testutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	CanonicalJSONMediaType   = "application/vnd.i18n.canonical+json"
	CanonicalNDJSONMediaType = "application/vnd.i18n.canonical+ndjson"
	OrdinaryJSONMediaType    = "application/json"
	OpenAPIContentSchemaBase = "https://github.com/sempeters/i18n/api/openapi/v1/openapi.json#/components/schemas/"
	EmptySHA256              = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

var (
	ErrInvalidPayloadHash   = errors.New("invalid API-008 payload hash")
	canonicalNamePattern    = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	applicationScopePattern = regexp.MustCompile(`^(instance|application:[a-z0-9]+(?:-[a-z0-9]+)*)$`)
	subjectPattern          = regexp.MustCompile(`^(user|api-key):[A-Za-z0-9_-]{1,128}$`)
	receiptPattern          = regexp.MustCompile(`^r1_[A-Za-z0-9_-]{43}$`)
	sha256Pattern           = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	canonicalIntegerPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	contentSchemaPattern    = regexp.MustCompile(`^https://github\.com/sempeters/i18n/api/openapi/v1/openapi\.json#/components/schemas/[A-Za-z][A-Za-z0-9]*$`)
)

// IdempotencyEnvelope is the closed API-008 hash input. Large bodies are
// represented only by their canonical body hash; raw receipts are caller-side
// input and are never stored in IdempotencyRecorder entries.
type IdempotencyEnvelope struct {
	Operation        string
	ApplicationScope string
	Target           IdempotencyTarget
	Body             IdempotencyBody
	Receipt          string
	IfMatch          string
}

// OrdinaryJSONSchemaValidator validates a strictly parsed JSON value against
// the operation schema identified by contentSchema. The validator runs before
// canonicalization and must reject unknown fields and schema violations. A nil
// validator is never accepted for ordinary application/json hashing.
type OrdinaryJSONSchemaValidator func(contentSchema string, value any) error

type IdempotencyTarget struct {
	Method string
	Route  string
	Path   map[string]string
	Query  map[string][]string
}

type IdempotencyBody struct {
	MediaType     string
	ContentSchema string
	SchemaVersion int
	RecordCount   *int
	PayloadSHA256 string
}

// ValidateSHA256 enforces the contract's prefixed lowercase representation.
func ValidateSHA256(value string) error {
	if !sha256Pattern.MatchString(value) {
		return fmt.Errorf("%w: got %q, want sha256:<64 lowercase hex>", ErrInvalidPayloadHash, value)
	}
	return nil
}

func sha256Prefix(data []byte) string {
	digest := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// HashCanonicalJSONBody hashes validated CJSONv1 bytes. This is a contract
// fixture codec, not a replacement for the production RFC 8785/schema library.
func HashCanonicalJSONBody(raw []byte) (string, error) {
	if _, err := ValidateCanonicalJSON(raw); err != nil {
		return "", err
	}
	return sha256Prefix(raw), nil
}

// CanonicalizeOrdinaryJSONBody strictly parses ordinary application/json,
// validates it against the identified operation schema, and only then encodes
// CJSONv1. Unlike ValidateCanonicalJSON, the input need not already be
// canonical: whitespace and object-property order are intentionally normalized
// after validation. Duplicate names, invalid UTF-8/surrogates, non-integer
// numbers, and unsafe integers are rejected by the strict parser.
func CanonicalizeOrdinaryJSONBody(raw []byte, contentSchema string, validate OrdinaryJSONSchemaValidator) ([]byte, error) {
	if !contentSchemaPattern.MatchString(contentSchema) {
		return nil, fmt.Errorf("invalid API-008 content schema %q", contentSchema)
	}
	value, err := parseStrictJSONDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid ordinary JSON body: %w", err)
	}
	if validate == nil {
		return nil, fmt.Errorf("ordinary JSON schema validator is required for %q", contentSchema)
	}
	if err := validate(contentSchema, value); err != nil {
		return nil, fmt.Errorf("ordinary JSON schema validation failed for %q: %w", contentSchema, err)
	}
	canonical, err := marshalCanonicalJSON(value)
	if err != nil {
		return nil, fmt.Errorf("canonicalize ordinary JSON body: %w", err)
	}
	return canonical, nil
}

// HashOrdinaryJSONBody hashes the canonical bytes produced by
// CanonicalizeOrdinaryJSONBody, not the original application/json bytes.
func HashOrdinaryJSONBody(raw []byte, contentSchema string, validate OrdinaryJSONSchemaValidator) (string, error) {
	canonical, err := CanonicalizeOrdinaryJSONBody(raw, contentSchema, validate)
	if err != nil {
		return "", err
	}
	return sha256Prefix(canonical), nil
}

// HashCanonicalNDJSONBody validates each CJSONv1 record and hashes
// uint32-be(length) || record-byte sequences, excluding LF framings.
func HashCanonicalNDJSONBody(raw []byte) (hash string, recordCount int, err error) {
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return "", 0, fmt.Errorf("canonical NDJSON requires a final LF")
	}
	if bytes.ContainsRune(raw, '\r') {
		return "", 0, fmt.Errorf("canonical NDJSON rejects CR/CRLF framing")
	}
	records := bytes.Split(raw[:len(raw)-1], []byte{'\n'})
	digest := sha256.New()
	for index, record := range records {
		if len(record) == 0 {
			return "", 0, fmt.Errorf("canonical NDJSON record %d is blank", index+1)
		}
		if _, err := ValidateCanonicalJSON(record); err != nil {
			return "", 0, fmt.Errorf("canonical NDJSON record %d: %w", index+1, err)
		}
		if uint64(len(record)) > uint64(^uint32(0)) {
			return "", 0, fmt.Errorf("canonical NDJSON record %d exceeds uint32 length", index+1)
		}
		var length [4]byte
		length[0] = byte(len(record) >> 24)
		length[1] = byte(len(record) >> 16)
		length[2] = byte(len(record) >> 8)
		length[3] = byte(len(record))
		_, _ = digest.Write(length[:])
		_, _ = digest.Write(record)
	}
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), len(records), nil
}

// HashIdempotencyEnvelope constructs and hashes the closed CJSONv1 API-008
// envelope, including decoded target, sorted filters, body representation and
// optional receipt. Query values are sorted without deduplication.
func HashIdempotencyEnvelope(envelope IdempotencyEnvelope) (string, error) {
	if !canonicalNamePattern.MatchString(envelope.Operation) {
		return "", fmt.Errorf("invalid API-008 operation %q", envelope.Operation)
	}
	if !applicationScopePattern.MatchString(envelope.ApplicationScope) {
		return "", fmt.Errorf("invalid API-008 application scope %q", envelope.ApplicationScope)
	}
	if envelope.Receipt != "" && !receiptPattern.MatchString(envelope.Receipt) {
		return "", fmt.Errorf("invalid API-008 receipt")
	}
	if envelope.IfMatch != "" && (!utf8.ValidString(envelope.IfMatch) || strings.ContainsAny(envelope.IfMatch, "\r\n")) {
		return "", fmt.Errorf("invalid API-008 ifMatch")
	}
	if err := validateIdempotencyTarget(envelope.Target); err != nil {
		return "", err
	}
	body, err := canonicalIdempotencyBody(envelope.Body)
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
	canonical, err := marshalCanonicalJSON(document)
	if err != nil {
		return "", err
	}
	return sha256Prefix(canonical), nil
}

func validateIdempotencyTarget(target IdempotencyTarget) error {
	switch target.Method {
	case "POST", "PUT", "PATCH", "DELETE":
	default:
		return fmt.Errorf("invalid API-008 target method %q", target.Method)
	}
	if target.Route != "/v1" && !strings.HasPrefix(target.Route, "/v1/") {
		return fmt.Errorf("invalid API-008 target route %q", target.Route)
	}
	for name, value := range target.Path {
		if !canonicalNamePattern.MatchString(name) || !utf8.ValidString(value) || len(value) == 0 || len(value) > 255 {
			return fmt.Errorf("invalid API-008 target path parameter %q", name)
		}
	}
	for name, values := range target.Query {
		if !canonicalNamePattern.MatchString(name) {
			return fmt.Errorf("invalid API-008 query name %q", name)
		}
		for _, value := range values {
			if !utf8.ValidString(value) {
				return fmt.Errorf("API-008 query value for %q is not valid UTF-8", name)
			}
			if len(value) > 2048 {
				return fmt.Errorf("API-008 query value for %q exceeds 2048 bytes", name)
			}
		}
	}
	return nil
}

func canonicalIdempotencyBody(body IdempotencyBody) (map[string]any, error) {
	if err := ValidateSHA256(body.PayloadSHA256); err != nil {
		return nil, err
	}
	if body.MediaType != OrdinaryJSONMediaType && body.ContentSchema != "" {
		return nil, fmt.Errorf("contentSchema is only valid for ordinary application/json")
	}
	result := map[string]any{"mediaType": body.MediaType, "payloadSha256": body.PayloadSHA256}
	switch body.MediaType {
	case CanonicalJSONMediaType:
		if body.SchemaVersion != 1 || body.RecordCount != nil {
			return nil, fmt.Errorf("invalid canonical JSON idempotency body metadata")
		}
		result["schemaVersion"] = 1
	case CanonicalNDJSONMediaType:
		if body.SchemaVersion != 1 || body.RecordCount == nil || *body.RecordCount < 0 {
			return nil, fmt.Errorf("invalid canonical NDJSON idempotency body metadata")
		}
		result["schemaVersion"] = 1
		result["recordCount"] = *body.RecordCount
	case OrdinaryJSONMediaType:
		if !contentSchemaPattern.MatchString(body.ContentSchema) || body.SchemaVersion != 1 || body.RecordCount != nil {
			return nil, fmt.Errorf("invalid ordinary JSON idempotency body metadata")
		}
		result["contentSchema"] = body.ContentSchema
		result["schemaVersion"] = 1
	case "none":
		if body.SchemaVersion != 0 || body.RecordCount != nil || body.PayloadSHA256 != EmptySHA256 {
			return nil, fmt.Errorf("invalid no-body idempotency metadata")
		}
	default:
		return nil, fmt.Errorf("unsupported API-008 body media type %q", body.MediaType)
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

// ValidateCanonicalJSON parses one value, rejects duplicate names, invalid
// surrogate escapes and non-contract numbers, and verifies exact CJSONv1 bytes.
func ValidateCanonicalJSON(raw []byte) ([]byte, error) {
	value, err := parseStrictJSONDocument(raw)
	if err != nil {
		return nil, err
	}
	canonical, err := marshalCanonicalJSON(value)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, canonical) {
		return nil, fmt.Errorf("JSON bytes are not canonical CJSONv1")
	}
	return canonical, nil
}

func parseStrictJSONDocument(raw []byte) (any, error) {
	if len(raw) == 0 || !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		return nil, fmt.Errorf("JSON must be nonempty UTF-8 without a BOM")
	}
	if err := validateJSONSurrogateEscapes(raw); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeCanonicalValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("JSON contains multiple values")
		}
		return nil, fmt.Errorf("JSON trailing data: %w", err)
	}
	return value, nil
}

// encoding/json replaces unpaired UTF-16 surrogate escapes with U+FFFD. That
// normalization can make distinct inputs collide, so reject them before the
// decoder sees the document. Valid surrogate pairs remain supported.
func validateJSONSurrogateEscapes(raw []byte) error {
	inString := false
	for index := 0; index < len(raw); index++ {
		current := raw[index]
		if !inString {
			if current == '"' {
				inString = true
			}
			continue
		}
		switch current {
		case '"':
			inString = false
		case '\\':
			index++
			if index >= len(raw) {
				return fmt.Errorf("unterminated JSON string escape")
			}
			if raw[index] != 'u' {
				continue
			}
			if index+4 >= len(raw) {
				return fmt.Errorf("short JSON Unicode escape")
			}
			first, err := strconv.ParseUint(string(raw[index+1:index+5]), 16, 16)
			if err != nil {
				return fmt.Errorf("invalid JSON Unicode escape: %w", err)
			}
			index += 4
			switch {
			case first >= 0xd800 && first <= 0xdbff:
				if index+6 >= len(raw) || raw[index+1] != '\\' || raw[index+2] != 'u' {
					return fmt.Errorf("unpaired high surrogate in JSON string")
				}
				second, err := strconv.ParseUint(string(raw[index+3:index+7]), 16, 16)
				if err != nil || second < 0xdc00 || second > 0xdfff {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				index += 6
			case first >= 0xdc00 && first <= 0xdfff:
				return fmt.Errorf("unpaired low surrogate in JSON string")
			}
		}
	}
	return nil
}

func decodeCanonicalValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		switch value := token.(type) {
		case json.Number:
			if err := validateCanonicalNumber(value); err != nil {
				return nil, err
			}
			return value, nil
		case string, bool, nil:
			return value, nil
		default:
			return nil, fmt.Errorf("unsupported JSON token %T", token)
		}
	}
	switch delimiter {
	case '{':
		result := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("JSON object name is not a string")
			}
			if _, exists := result[key]; exists {
				return nil, fmt.Errorf("duplicate JSON object name %q", key)
			}
			value, err := decodeCanonicalValue(decoder)
			if err != nil {
				return nil, err
			}
			result[key] = value
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return nil, fmt.Errorf("unterminated JSON object")
		}
		return result, nil
	case '[':
		var result []any
		for decoder.More() {
			value, err := decodeCanonicalValue(decoder)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return nil, fmt.Errorf("unterminated JSON array")
		}
		if result == nil {
			result = make([]any, 0)
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func validateCanonicalNumber(number json.Number) error {
	text := number.String()
	if !canonicalIntegerPattern.MatchString(text) || text == "-0" {
		return fmt.Errorf("non-canonical JSON number %q", text)
	}
	value, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return fmt.Errorf("invalid JSON number %q", text)
	}
	limit := new(big.Int).SetUint64(uint64(1<<53 - 1))
	absolute := new(big.Int).Abs(value)
	if absolute.Cmp(limit) > 0 {
		return fmt.Errorf("JSON number %q exceeds the ECMAScript safe-integer profile", text)
	}
	return nil
}

func marshalCanonicalJSON(value any) ([]byte, error) {
	var output bytes.Buffer
	if err := appendCanonicalValue(&output, value); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func appendCanonicalValue(output *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case nil:
		output.WriteString("null")
	case bool:
		if typed {
			output.WriteString("true")
		} else {
			output.WriteString("false")
		}
	case string:
		return appendCanonicalString(output, typed)
	case json.Number:
		return appendCanonicalInteger(output, typed.String())
	case int:
		return appendCanonicalInteger(output, strconv.Itoa(typed))
	case int8:
		return appendCanonicalInteger(output, strconv.FormatInt(int64(typed), 10))
	case int16:
		return appendCanonicalInteger(output, strconv.FormatInt(int64(typed), 10))
	case int32:
		return appendCanonicalInteger(output, strconv.FormatInt(int64(typed), 10))
	case int64:
		return appendCanonicalInteger(output, strconv.FormatInt(typed, 10))
	case uint:
		return appendCanonicalInteger(output, strconv.FormatUint(uint64(typed), 10))
	case uint8:
		return appendCanonicalInteger(output, strconv.FormatUint(uint64(typed), 10))
	case uint16:
		return appendCanonicalInteger(output, strconv.FormatUint(uint64(typed), 10))
	case uint32:
		return appendCanonicalInteger(output, strconv.FormatUint(uint64(typed), 10))
	case uint64:
		return appendCanonicalInteger(output, strconv.FormatUint(typed, 10))
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			if !utf8.ValidString(key) {
				return fmt.Errorf("canonical JSON object name is not valid UTF-8")
			}
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return utf16Less(keys[i], keys[j]) })
		output.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				output.WriteByte(',')
			}
			if err := appendCanonicalString(output, key); err != nil {
				return err
			}
			output.WriteByte(':')
			if err := appendCanonicalValue(output, typed[key]); err != nil {
				return err
			}
		}
		output.WriteByte('}')
	case []any:
		output.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				output.WriteByte(',')
			}
			if err := appendCanonicalValue(output, item); err != nil {
				return err
			}
		}
		output.WriteByte(']')
	default:
		return fmt.Errorf("unsupported canonical JSON value %T", value)
	}
	return nil
}

func appendCanonicalInteger(output *bytes.Buffer, text string) error {
	if err := validateCanonicalNumber(json.Number(text)); err != nil {
		return err
	}
	output.WriteString(text)
	return nil
}

func appendCanonicalString(output *bytes.Buffer, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("canonical JSON string is not valid UTF-8")
	}
	output.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			output.WriteByte('\\')
			output.WriteRune(r)
		case '\b':
			output.WriteString(`\b`)
		case '\f':
			output.WriteString(`\f`)
		case '\n':
			output.WriteString(`\n`)
		case '\r':
			output.WriteString(`\r`)
		case '\t':
			output.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(output, `\u%04x`, r)
			} else {
				output.WriteRune(r)
			}
		}
	}
	output.WriteByte('"')
	return nil
}

func utf16Less(left, right string) bool {
	leftUnits := utf16.Encode([]rune(left))
	rightUnits := utf16.Encode([]rune(right))
	for index := 0; index < len(leftUnits) && index < len(rightUnits); index++ {
		if leftUnits[index] != rightUnits[index] {
			return leftUnits[index] < rightUnits[index]
		}
	}
	return len(leftUnits) < len(rightUnits)
}
