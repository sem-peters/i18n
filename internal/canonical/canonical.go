// Package canonical implements the restricted RFC 8785 CJSONv1 contract profile.
// It uses only the Go standard library and never normalizes Unicode strings.
package canonical

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"unicode/utf8"
)

const (
	JSONMediaType         = "application/vnd.i18n.canonical+json; schema=1"
	NDJSONMediaType       = "application/vnd.i18n.canonical+ndjson; schema=1"
	MaxSafeInteger        = int64(1<<53 - 1)
	MinSafeInteger        = -MaxSafeInteger
	DefaultMaxRecordBytes = 64 << 20
	// MaxMarshalDepth bounds programmatic Object/[]any recursion. Parse uses
	// the same limit for decoded JSON nesting.
	MaxMarshalDepth = 10000
	MaxNestingDepth = MaxMarshalDepth
	// MaxNumberBytes is the longest permitted restricted integer lexeme:
	// a sign followed by the 16 digits of -9007199254740991.
	MaxNumberBytes     = 17
	maxErrorValueBytes = 256
)

var (
	ErrInvalidUTF8    = errors.New("canonical: invalid UTF-8")
	ErrDuplicateName  = errors.New("canonical: duplicate object name")
	ErrUnknownField   = errors.New("canonical: unknown closed-schema field")
	ErrMissingField   = errors.New("canonical: missing required field")
	ErrNonCanonical   = errors.New("canonical: noncanonical CJSONv1 bytes")
	ErrInvalidNumber  = errors.New("canonical: invalid restricted number")
	ErrInvalidNDJSON  = errors.New("canonical: invalid NDJSON framing")
	ErrInvalidJSON    = errors.New("canonical: invalid JSON")
	ErrCycle          = errors.New("canonical: cyclic programmatic value")
	ErrNestingTooDeep = errors.New("canonical: nesting too deep")
	ErrSchema         = errors.New("canonical: schema validation failed")
)

// errorValue bounds user-derived text included in errors. Normal-sized error
// messages remain unchanged, while hostile inputs cannot create huge errors.
func errorValue(value string) string {
	if len(value) <= maxErrorValueBytes {
		return value
	}
	return value[:maxErrorValueBytes] + "..."
}

func invalidJSONf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidJSON, fmt.Sprintf(format, args...))
}

func wrapInvalidJSON(err error, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %w", ErrInvalidJSON, fmt.Sprintf(format, args...), err)
}

// Number preserves a validated integer lexeme. Floating point and exponents are
// deliberately outside CJSONv1.
type Number string

// Object is a JSON object. Marshal sorts its names by UTF-16 code units.
type Object map[string]any

// Parse applies strict UTF-8/JSON syntax, duplicate-name, surrogate, and safe
// integer checks. It does not require canonical whitespace or property order;
// Validate additionally requires exact CJSONv1 bytes.
func Parse(raw []byte) (any, error) {
	value, _, err := parseDocument(raw, false, true)
	return value, err
}

// Validate parses once and emits canonical bytes during that same parse. The
// returned generic tree is retained because this compatibility API returns it;
// ValidateCanonicalBytes is the allocation-lighter validation-only form.
func Validate(raw []byte) (any, error) {
	value, _, err := parseDocument(raw, true, true)
	return value, err
}

// ValidateCanonicalBytes validates exact CJSONv1 without retaining a generic
// JSON tree. It still checks the complete input and all canonical byte rules.
func ValidateCanonicalBytes(raw []byte) error {
	_, _, err := parseDocument(raw, true, false)
	return err
}

// ValidateCanonical is an alias for ValidateCanonicalBytes.
func ValidateCanonical(raw []byte) error { return ValidateCanonicalBytes(raw) }

type parseState struct {
	canonical    bool
	build        bool
	output       []byte
	nonCanonical bool
}

func parseDocument(raw []byte, canonical, build bool) (any, []byte, error) {
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("%w: %w: empty input", ErrNonCanonical, ErrInvalidJSON)
	}
	if !utf8.Valid(raw) {
		return nil, nil, ErrInvalidUTF8
	}
	if bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		return nil, nil, fmt.Errorf("%w: %w: BOM", ErrNonCanonical, ErrInvalidJSON)
	}
	if err := validateEscapes(raw); err != nil {
		return nil, nil, err
	}
	if err := validateRawNumberLengths(raw); err != nil {
		return nil, nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	state := &parseState{canonical: canonical, build: build}
	value, err := parseValueState(decoder, 0, state)
	if err != nil {
		return nil, nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, nil, fmt.Errorf("%w: %w: multiple top-level values", ErrNonCanonical, ErrInvalidJSON)
		}
		return nil, nil, wrapInvalidJSON(err, "trailing JSON")
	}
	if canonical && state.nonCanonical {
		return nil, nil, fmt.Errorf("%w: object names are not in UTF-16 order", ErrNonCanonical)
	}
	if canonical && !bytes.Equal(raw, state.output) {
		return nil, nil, fmt.Errorf("%w: spacing, escaping, number, or property order", ErrNonCanonical)
	}
	if !build {
		value = nil
	}
	return value, state.output, nil
}

func parseValueState(decoder *json.Decoder, depth int, state *parseState) (any, error) {
	if depth > MaxMarshalDepth {
		return nil, fmt.Errorf("%w: nesting exceeds %d", ErrSchema, MaxMarshalDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, wrapInvalidJSON(err, "JSON syntax")
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		switch typed := token.(type) {
		case json.Number:
			if err := ValidateNumber(typed.String()); err != nil {
				return nil, err
			}
			if state.canonical {
				state.output = append(state.output, typed.String()...)
			}
			return Number(typed.String()), nil
		case string:
			if state.canonical {
				encoded, err := appendString(nil, typed)
				if err != nil {
					return nil, err
				}
				state.output = append(state.output, encoded...)
			}
			return typed, nil
		case bool:
			if state.canonical {
				state.output = strconv.AppendBool(state.output, typed)
			}
			return typed, nil
		case nil:
			if state.canonical {
				state.output = append(state.output, "null"...)
			}
			return nil, nil
		default:
			return nil, invalidJSONf("unsupported token %T", token)
		}
	}

	switch delimiter {
	case '{':
		if state.canonical {
			state.output = append(state.output, '{')
		}
		var result Object
		if state.build {
			result = make(Object)
		}
		seen := make(map[string]struct{})
		previousName := ""
		havePrevious := false
		first := true
		for decoder.More() {
			nameToken, err := decoder.Token()
			if err != nil {
				return nil, wrapInvalidJSON(err, "object name")
			}
			name, ok := nameToken.(string)
			if !ok {
				return nil, invalidJSONf("object name is not a string")
			}
			if _, exists := seen[name]; exists {
				return nil, fmt.Errorf("%w %q", ErrDuplicateName, errorValue(name))
			}
			seen[name] = struct{}{}
			if state.canonical {
				if havePrevious && !utf16Less(previousName, name) {
					// Continue parsing so malformed syntax retains its more
					// specific ErrInvalidJSON classification.
					state.nonCanonical = true
				}
				if !first {
					state.output = append(state.output, ',')
				}
				encoded, err := appendString(nil, name)
				if err != nil {
					return nil, err
				}
				state.output = append(state.output, encoded...)
				state.output = append(state.output, ':')
			}
			value, err := parseValueState(decoder, depth+1, state)
			if err != nil {
				return nil, err
			}
			if state.build {
				result[name] = value
			}
			previousName, havePrevious, first = name, true, false
		}
		end, err := decoder.Token()
		if err != nil {
			return nil, wrapInvalidJSON(err, "unterminated object")
		}
		if end != json.Delim('}') {
			return nil, invalidJSONf("unterminated object")
		}
		if state.canonical {
			state.output = append(state.output, '}')
		}
		if state.build {
			return result, nil
		}
		return nil, nil

	case '[':
		if state.canonical {
			state.output = append(state.output, '[')
		}
		var result []any
		if state.build {
			result = make([]any, 0)
		}
		first := true
		for decoder.More() {
			if state.canonical && !first {
				state.output = append(state.output, ',')
			}
			value, err := parseValueState(decoder, depth+1, state)
			if err != nil {
				return nil, err
			}
			if state.build {
				result = append(result, value)
			}
			first = false
		}
		end, err := decoder.Token()
		if err != nil {
			return nil, wrapInvalidJSON(err, "unterminated array")
		}
		if end != json.Delim(']') {
			return nil, invalidJSONf("unterminated array")
		}
		if state.canonical {
			state.output = append(state.output, ']')
		}
		if state.build {
			return result, nil
		}
		return nil, nil
	default:
		return nil, invalidJSONf("unexpected delimiter %q", delimiter)
	}
}

// validateEscapes rejects unpaired UTF-16 surrogate escapes before
// encoding/json can replace them with U+FFFD.
func validateEscapes(raw []byte) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		i++
		if i >= len(raw) {
			return invalidJSONf("unterminated escape")
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return invalidJSONf("short Unicode escape")
		}
		firstHex := i + 1
		unit, ok := parseHex4(raw[firstHex : firstHex+4])
		if !ok {
			return invalidJSONf("invalid Unicode escape")
		}
		i = firstHex + 3
		switch {
		case unit >= 0xd800 && unit <= 0xdbff:
			secondSlash := firstHex + 4
			secondU := secondSlash + 1
			secondHex := secondSlash + 2
			if secondHex+4 > len(raw) || raw[secondSlash] != '\\' || raw[secondU] != 'u' {
				return invalidJSONf("unpaired high surrogate")
			}
			low, ok := parseHex4(raw[secondHex : secondHex+4])
			if !ok || low < 0xdc00 || low > 0xdfff {
				return invalidJSONf("unpaired high surrogate")
			}
			i = secondHex + 3
		case unit >= 0xdc00 && unit <= 0xdfff:
			return invalidJSONf("unpaired low surrogate")
		}
	}
	return nil
}

func parseHex4(raw []byte) (uint16, bool) {
	if len(raw) != 4 {
		return 0, false
	}
	var value uint16
	for _, c := range raw {
		value <<= 4
		switch {
		case c >= '0' && c <= '9':
			value |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			value |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			value |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return value, true
}

// validateRawNumberLengths rejects hostile number lexemes before encoding/json
// allocates and scans them. Strings are skipped, including escaped quotes.
func validateRawNumberLengths(raw []byte) error {
	inString, escaped := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c != '-' && (c < '0' || c > '9') {
			continue
		}
		start := i
		for i+1 < len(raw) && isNumberLexemeByte(raw[i+1]) {
			i++
		}
		if i-start+1 > MaxNumberBytes {
			return fmt.Errorf("%w: number lexeme exceeds %d bytes", ErrInvalidNumber, MaxNumberBytes)
		}
	}
	return nil
}

func isNumberLexemeByte(c byte) bool {
	return c >= '0' && c <= '9' || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

// ValidateNumber enforces decimal integers in [-2^53+1, 2^53-1]. Negative
// zero, leading zeroes, fractions, and exponents are forbidden.
func ValidateNumber(text string) error {
	if text == "" {
		return ErrInvalidNumber
	}
	if len(text) > MaxNumberBytes {
		return fmt.Errorf("%w: number lexeme exceeds %d bytes", ErrInvalidNumber, MaxNumberBytes)
	}
	digits := text
	if digits[0] == '-' {
		if len(digits) == 1 {
			return ErrInvalidNumber
		}
		digits = digits[1:]
	}
	if digits == "0" {
		if text != "0" {
			return ErrInvalidNumber
		}
		return nil
	}
	if digits[0] < '1' || digits[0] > '9' {
		return ErrInvalidNumber
	}
	for i := 1; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return ErrInvalidNumber
		}
	}
	const limit = "9007199254740991"
	if len(digits) > len(limit) || len(digits) == len(limit) && digits > limit {
		return fmt.Errorf("%w %q exceeds safe-integer range", ErrInvalidNumber, errorValue(text))
	}
	return nil
}

// Marshal returns deterministic restricted RFC 8785 bytes without a trailing
// newline. Supported values are nil, bool, string, Number, json.Number, signed
// and unsigned integers, Object/map[string]any, []any, and []string. Cyclic and
// excessively deep programmatic containers are rejected.
func Marshal(value any) ([]byte, error) {
	output := make([]byte, 0, 128)
	output, err := appendValueWithState(output, value, 0, newMarshalState())
	if err != nil {
		return nil, err
	}
	return output, nil
}

type marshalVisit struct {
	typ      reflect.Type
	pointer  uintptr
	length   int
	capacity int
}

type marshalState struct {
	visiting map[marshalVisit]struct{}
}

func newMarshalState() *marshalState {
	return &marshalState{visiting: make(map[marshalVisit]struct{})}
}

func (s *marshalState) enter(value any) (func(), error) {
	reflected := reflect.ValueOf(value)
	if reflected.Kind() != reflect.Map && reflected.Kind() != reflect.Slice || reflected.Len() == 0 {
		return func() {}, nil
	}
	visit := marshalVisit{typ: reflected.Type(), pointer: reflected.Pointer()}
	if reflected.Kind() == reflect.Slice {
		visit.length, visit.capacity = reflected.Len(), reflected.Cap()
	}
	if _, exists := s.visiting[visit]; exists {
		return nil, fmt.Errorf("%w: %w: %s", ErrSchema, ErrCycle, reflected.Type())
	}
	s.visiting[visit] = struct{}{}
	return func() { delete(s.visiting, visit) }, nil
}

func appendValueWithState(output []byte, value any, depth int, state *marshalState) ([]byte, error) {
	if depth > MaxMarshalDepth {
		return nil, fmt.Errorf("%w: %w: depth %d exceeds %d", ErrSchema, ErrNestingTooDeep, depth, MaxMarshalDepth)
	}
	switch typed := value.(type) {
	case nil:
		return append(output, "null"...), nil
	case bool:
		return strconv.AppendBool(output, typed), nil
	case string:
		return appendString(output, typed)
	case Number:
		if err := ValidateNumber(string(typed)); err != nil {
			return nil, err
		}
		return append(output, string(typed)...), nil
	case json.Number:
		if err := ValidateNumber(typed.String()); err != nil {
			return nil, err
		}
		return append(output, typed.String()...), nil
	case int:
		return appendInt(output, int64(typed))
	case int8:
		return appendInt(output, int64(typed))
	case int16:
		return appendInt(output, int64(typed))
	case int32:
		return appendInt(output, int64(typed))
	case int64:
		return appendInt(output, typed)
	case uint:
		return appendUint(output, uint64(typed))
	case uint8:
		return appendUint(output, uint64(typed))
	case uint16:
		return appendUint(output, uint64(typed))
	case uint32:
		return appendUint(output, uint64(typed))
	case uint64:
		return appendUint(output, typed)
	case Object:
		return appendObjectWithState(output, map[string]any(typed), depth, state)
	case map[string]any:
		return appendObjectWithState(output, typed, depth, state)
	case []any:
		leave, err := state.enter(typed)
		if err != nil {
			return nil, err
		}
		defer leave()
		output = append(output, '[')
		for i, item := range typed {
			if i != 0 {
				output = append(output, ',')
			}
			output, err = appendValueWithState(output, item, depth+1, state)
			if err != nil {
				return nil, err
			}
		}
		return append(output, ']'), nil
	case []string:
		output = append(output, '[')
		for i, item := range typed {
			if i != 0 {
				output = append(output, ',')
			}
			var err error
			output, err = appendString(output, item)
			if err != nil {
				return nil, err
			}
		}
		return append(output, ']'), nil
	default:
		return nil, fmt.Errorf("canonical: unsupported Go value %T", value)
	}
}

func appendInt(output []byte, value int64) ([]byte, error) {
	if value < MinSafeInteger || value > MaxSafeInteger {
		return nil, fmt.Errorf("%w %d exceeds safe-integer range", ErrInvalidNumber, value)
	}
	return strconv.AppendInt(output, value, 10), nil
}

func appendUint(output []byte, value uint64) ([]byte, error) {
	if value > uint64(MaxSafeInteger) {
		return nil, fmt.Errorf("%w %d exceeds safe-integer range", ErrInvalidNumber, value)
	}
	return strconv.AppendUint(output, value, 10), nil
}

func appendObjectWithState(output []byte, object map[string]any, depth int, state *marshalState) ([]byte, error) {
	leave, err := state.enter(object)
	if err != nil {
		return nil, err
	}
	defer leave()
	names := make([]string, 0, len(object))
	for name := range object {
		if !utf8.ValidString(name) {
			return nil, ErrInvalidUTF8
		}
		names = append(names, name)
	}
	sortUTF16(names)
	output = append(output, '{')
	for i, name := range names {
		if i != 0 {
			output = append(output, ',')
		}
		output, err = appendString(output, name)
		if err != nil {
			return nil, err
		}
		output = append(output, ':')
		output, err = appendValueWithState(output, object[name], depth+1, state)
		if err != nil {
			return nil, err
		}
	}
	return append(output, '}'), nil
}

func appendString(output []byte, value string) ([]byte, error) {
	if !utf8.ValidString(value) {
		return nil, ErrInvalidUTF8
	}
	const hexadecimal = "0123456789abcdef"
	output = append(output, '"')
	segment := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		output = append(output, value[segment:i]...)
		switch c {
		case '"', '\\':
			output = append(output, '\\', c)
		case '\b':
			output = append(output, `\b`...)
		case '\f':
			output = append(output, `\f`...)
		case '\n':
			output = append(output, `\n`...)
		case '\r':
			output = append(output, `\r`...)
		case '\t':
			output = append(output, `\t`...)
		default:
			output = append(output, '\\', 'u', '0', '0', hexadecimal[c>>4], hexadecimal[c&15])
		}
		segment = i + 1
	}
	output = append(output, value[segment:]...)
	return append(output, '"'), nil
}

// SHA256 returns the contract's prefixed lowercase digest of exact bytes.
func SHA256(raw []byte) string {
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// HashJSONPayload validates CJSONv1 before hashing its exact bytes.
func HashJSONPayload(raw []byte) (string, error) {
	if err := ValidateCanonicalBytes(raw); err != nil {
		return "", err
	}
	return SHA256(raw), nil
}

// RepresentationHash hashes actual response bytes, including NDJSON LFs. It
// intentionally does not validate or substitute a payload hash.
func RepresentationHash(reader io.Reader) (string, int64, error) {
	hash := sha256.New()
	count, err := io.Copy(hash, reader)
	if err != nil {
		return "", count, err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), count, nil
}

// NDJSONHashes keeps idempotency payload and export representation hashes
// separate. Payload hashes uint32-be(length)||record; representation hashes
// the actual bytes including every LF.
type NDJSONHashes struct {
	PayloadSHA256        string
	RepresentationSHA256 string
	RecordCount          uint64
	ByteCount            int64
}

// RecordHandler receives one validated canonical object and its bytes without
// LF. Ownership of the byte slice transfers to the handler: ReadNDJSON never
// reuses or mutates it after the callback, including when the handler retains it.
type RecordHandler func(context.Context, uint64, []byte, Object) error

// ReadNDJSON strictly frames and validates records while computing both hash
// domains. maxRecordBytes <= 0 selects DefaultMaxRecordBytes. The limit applies
// to each record excluding its LF, including across bufio.ErrBufferFull reads.
func ReadNDJSON(ctx context.Context, reader io.Reader, maxRecordBytes int, handler RecordHandler) (NDJSONHashes, error) {
	var result NDJSONHashes
	if ctx == nil || reader == nil {
		return result, errors.New("canonical: nil NDJSON context or reader")
	}
	if maxRecordBytes <= 0 {
		maxRecordBytes = DefaultMaxRecordBytes
	}
	buffered := bufio.NewReaderSize(reader, 64*1024)
	payload := sha256.New()
	representation := sha256.New()
	record := make([]byte, 0, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return NDJSONHashes{}, err
		}
		fragment, readErr := buffered.ReadSlice('\n')
		if len(fragment) != 0 {
			if uint64(len(record))+uint64(len(fragment)) > uint64(maxRecordBytes)+1 {
				return NDJSONHashes{}, fmt.Errorf("%w: record exceeds %d bytes", ErrInvalidNDJSON, maxRecordBytes)
			}
			record = append(record, fragment...)
			_, _ = representation.Write(fragment)
			result.ByteCount += int64(len(fragment))
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if len(record) != 0 {
				return NDJSONHashes{}, fmt.Errorf("%w: missing final LF", ErrInvalidNDJSON)
			}
			if result.RecordCount == 0 {
				return NDJSONHashes{}, fmt.Errorf("%w: empty input", ErrInvalidNDJSON)
			}
			result.PayloadSHA256 = "sha256:" + hex.EncodeToString(payload.Sum(nil))
			result.RepresentationSHA256 = "sha256:" + hex.EncodeToString(representation.Sum(nil))
			return result, nil
		}
		if readErr != nil {
			return NDJSONHashes{}, readErr
		}
		if len(record) < 2 || record[len(record)-1] != '\n' {
			return NDJSONHashes{}, fmt.Errorf("%w: incomplete record", ErrInvalidNDJSON)
		}
		record = record[:len(record)-1]
		if len(record) == 0 {
			return NDJSONHashes{}, fmt.Errorf("%w: blank record", ErrInvalidNDJSON)
		}
		if bytes.Contains(record, []byte{'\r'}) {
			return NDJSONHashes{}, fmt.Errorf("%w: CR/CRLF", ErrInvalidNDJSON)
		}
		value, err := Validate(record)
		if err != nil {
			return NDJSONHashes{}, fmt.Errorf("%w record %d: %w", ErrInvalidNDJSON, result.RecordCount+1, err)
		}
		object, ok := value.(Object)
		if !ok {
			return NDJSONHashes{}, fmt.Errorf("%w record %d is not an object", ErrInvalidNDJSON, result.RecordCount+1)
		}
		var length [4]byte
		if uint64(len(record)) > uint64(^uint32(0)) {
			return NDJSONHashes{}, fmt.Errorf("%w: record exceeds uint32", ErrInvalidNDJSON)
		}
		length[0], length[1], length[2], length[3] = byte(len(record)>>24), byte(len(record)>>16), byte(len(record)>>8), byte(len(record))
		_, _ = payload.Write(length[:])
		_, _ = payload.Write(record)
		result.RecordCount++
		if handler != nil {
			if err := handler(ctx, result.RecordCount, record, object); err != nil {
				return NDJSONHashes{}, err
			}
			// Transfer this backing array to the handler rather than reusing
			// it for the next record. The reader allocates a fresh bounded
			// buffer; retained handler records remain stable and exact.
			record = make([]byte, 0, 4096)
		} else {
			record = record[:0]
		}
	}
}

// ValidateNDJSON validates framing and canonical records without snapshot
// semantics. It uses DefaultMaxRecordBytes per record, just like ReadNDJSON
// with a nonpositive limit. Closed snapshot records are checked separately.
func ValidateNDJSON(raw []byte) (NDJSONHashes, error) {
	return ReadNDJSON(context.Background(), bytes.NewReader(raw), 0, nil)
}

// ValidateNDJSONWithMaxRecordBytes is the byte-slice form with an explicit
// per-record limit. A nonpositive limit selects DefaultMaxRecordBytes.
func ValidateNDJSONWithMaxRecordBytes(raw []byte, maxRecordBytes int) (NDJSONHashes, error) {
	return ReadNDJSON(context.Background(), bytes.NewReader(raw), maxRecordBytes, nil)
}

// marshalNDJSONRecord enforces the reader's object-only record contract before
// any writer can observe bytes.
func marshalNDJSONRecord(value any) ([]byte, error) {
	switch value.(type) {
	case Object, map[string]any:
	default:
		return nil, fmt.Errorf("%w: record must be an object, got %T", ErrInvalidNDJSON, value)
	}
	return Marshal(value)
}

// WriteNDJSONRecord writes exactly one canonical object and one LF. Scalars,
// arrays, null, cyclic values, and invalid values fail before writing.
func WriteNDJSONRecord(ctx context.Context, writer io.Writer, value any) error {
	if ctx == nil || writer == nil {
		return errors.New("canonical: nil NDJSON context or writer")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded, err := marshalNDJSONRecord(value)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	n, err := writer.Write(encoded)
	if err == nil && n != len(encoded) {
		return io.ErrShortWrite
	}
	return err
}

// WeakETagMatch implements HTTP weak comparison for If-None-Match lists. It
// parses quoted entity-tags (including commas), rejects malformed input, and
// compares opaque tags exactly while ignoring only the weak prefix.
func WeakETagMatch(header, current string) bool {
	currentTag, next, ok := parseEntityTagAt(current, 0)
	if !ok || skipHTTPWhitespace(current, next) != len(current) {
		return false
	}
	candidates, wildcard, ok := parseEntityTagList(header)
	if !ok {
		return false
	}
	if wildcard {
		return true
	}
	for _, candidate := range candidates {
		if candidate == currentTag {
			return true
		}
	}
	return false
}

func skipHTTPWhitespace(value string, index int) int {
	for index < len(value) && (value[index] == ' ' || value[index] == '\t') {
		index++
	}
	return index
}

// parseEntityTagAt returns the quoted opaque tag without its weak prefix and
// the first byte after the tag. Entity-tags use HTTP etagc rules, not
// quoted-string backslash escaping.
func parseEntityTagAt(value string, start int) (string, int, bool) {
	index := skipHTTPWhitespace(value, start)
	if index+1 < len(value) && value[index] == 'W' && value[index+1] == '/' {
		index += 2
	}
	if index >= len(value) || value[index] != '"' {
		return "", start, false
	}
	quote := index
	index++
	for index < len(value) && value[index] != '"' {
		c := value[index]
		if c != 0x21 && (c < 0x23 || c > 0x7e) && c < 0x80 {
			return "", start, false
		}
		if c == 0x7f {
			return "", start, false
		}
		index++
	}
	if index >= len(value) {
		return "", start, false
	}
	index++
	return value[quote:index], index, true
}

func parseEntityTagList(header string) ([]string, bool, bool) {
	index := skipHTTPWhitespace(header, 0)
	if index >= len(header) {
		return nil, false, false
	}
	if header[index] == '*' {
		index = skipHTTPWhitespace(header, index+1)
		return nil, index == len(header), index == len(header)
	}
	var tags []string
	for {
		tag, next, ok := parseEntityTagAt(header, index)
		if !ok {
			return nil, false, false
		}
		tags = append(tags, tag)
		index = skipHTTPWhitespace(header, next)
		if index == len(header) {
			return tags, false, true
		}
		if header[index] != ',' {
			return nil, false, false
		}
		index++
		if skipHTTPWhitespace(header, index) == len(header) {
			return nil, false, false
		}
	}
}
