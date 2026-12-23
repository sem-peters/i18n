package audit

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// This file implements the minimal CJSONv1 (ADR-0009 section 2, RFC 8785
// restricted to the contract data model) encoder the audit HMAC input needs.
// The audit event schema is closed and fixed, so the encoder supports exactly
// the value types the event carries: null, booleans, strings, safe integers,
// and string maps. Object names are sorted by UTF-16 code units as RFC 8785
// requires; contract names are ASCII, for which this is ascending byte order.
// Production code deliberately does not import internal/testutil (ADR-0002),
// so the encoder lives here rather than reusing the test fixture codec.

// canonicalValue is one JSON value in the encoder's supported subset.
type canonicalValue = any

// marshalCanonical encodes value as CJSONv1 bytes. Supported types: nil,
// bool, string, int, int64, map[string]any, map[string]string, []string, and
// []any. Integers are emitted as JSON numbers and must stay within the
// ECMAScript safe-integer profile; sequences and revisions are passed as
// decimal strings per ADR-0009 ("never JSON numbers").
func marshalCanonical(value canonicalValue) ([]byte, error) {
	var out strings.Builder
	if err := appendCanonical(&out, value); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}

func appendCanonical(out *strings.Builder, value canonicalValue) error {
	switch typed := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		if typed {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case string:
		appendCanonicalString(out, typed)
	case int:
		appendCanonicalInt(out, int64(typed))
	case int64:
		appendCanonicalInt(out, typed)
	case map[string]string:
		return appendCanonicalStringMap(out, typed)
	case map[string]any:
		return appendCanonicalMap(out, typed)
	case []string:
		return appendCanonicalStringArray(out, typed)
	case []any:
		return appendCanonicalArray(out, typed)
	default:
		return fmt.Errorf("audit: unsupported canonical JSON value %T", value)
	}
	return nil
}

// sortedCanonicalKeys returns the object names of value sorted by RFC 8785
// UTF-16 code units, with an ASCII fast path (P2-012 round-1 PERF m2): when
// every name is ASCII, byte order, code-point order, and UTF-16 code-unit
// order coincide, so the names sort directly without the per-key
// utf16.Encode allocations the general path needs. Every name is validated
// as UTF-8 exactly as before: an invalid name always contains bytes ≥ 0x80,
// so it takes the general path and fails the same check. The output is
// byte-identical to the pre-optimization encoder on every input (pinned by
// TestCanonicalHMACInputGolden and TestMarshalCanonicalGoldenOrdering).
func sortedCanonicalKeys[V any](value map[string]V) ([]string, error) {
	keys := make([]string, 0, len(value))
	ascii := true
	for key := range value {
		if ascii && !isASCIIString(key) {
			ascii = false
		}
		keys = append(keys, key)
	}
	if ascii {
		sort.Strings(keys)
		return keys, nil
	}
	for _, key := range keys {
		if !utf8.ValidString(key) {
			return nil, fmt.Errorf("audit: canonical JSON object name is not valid UTF-8")
		}
	}
	// The UTF-16 code units are precomputed once per key: comparing them
	// during the sort must not re-encode both strings on every comparison
	// (round-1 Perf minor 3).
	type sortableKey struct {
		name  string
		units []uint16
	}
	sortable := make([]sortableKey, 0, len(keys))
	for _, key := range keys {
		sortable = append(sortable, sortableKey{name: key, units: utf16.Encode([]rune(key))})
	}
	sort.Slice(sortable, func(i, j int) bool { return utf16UnitsLess(sortable[i].units, sortable[j].units) })
	for index, key := range sortable {
		keys[index] = key.name
	}
	return keys, nil
}

// isASCIIString reports whether value is pure ASCII (every byte < 0x80).
// ASCII strings are valid UTF-8 by construction, so the fast path needs no
// separate validation pass.
func isASCIIString(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= 0x80 {
			return false
		}
	}
	return true
}

func appendCanonicalMap(out *strings.Builder, value map[string]any) error {
	keys, err := sortedCanonicalKeys(value)
	if err != nil {
		return err
	}
	out.WriteByte('{')
	for index, key := range keys {
		if index > 0 {
			out.WriteByte(',')
		}
		appendCanonicalString(out, key)
		out.WriteByte(':')
		if err := appendCanonical(out, value[key]); err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return nil
}

// appendCanonicalStringMap encodes a map[string]string directly, without the
// map[string]any conversion allocation (P2-012 round-1 PERF m2). The output
// is byte-identical to encoding the converted map: same key ordering, same
// string escaping.
func appendCanonicalStringMap(out *strings.Builder, value map[string]string) error {
	keys, err := sortedCanonicalKeys(value)
	if err != nil {
		return err
	}
	out.WriteByte('{')
	for index, key := range keys {
		if index > 0 {
			out.WriteByte(',')
		}
		appendCanonicalString(out, key)
		out.WriteByte(':')
		appendCanonicalString(out, value[key])
	}
	out.WriteByte('}')
	return nil
}

func appendCanonicalArray(out *strings.Builder, value []any) error {
	out.WriteByte('[')
	for index, item := range value {
		if index > 0 {
			out.WriteByte(',')
		}
		if err := appendCanonical(out, item); err != nil {
			return err
		}
	}
	out.WriteByte(']')
	return nil
}

// appendCanonicalStringArray encodes a []string directly, without the
// []any conversion allocation (P2-012 round-1 PERF m2). Byte-identical to
// encoding the converted slice.
func appendCanonicalStringArray(out *strings.Builder, value []string) error {
	out.WriteByte('[')
	for index, item := range value {
		if index > 0 {
			out.WriteByte(',')
		}
		appendCanonicalString(out, item)
	}
	out.WriteByte(']')
	return nil
}

// appendCanonicalInt emits a safe integer per ADR-0009 section 2 rule 4.
func appendCanonicalInt(out *strings.Builder, value int64) {
	// The audit schema only carries nonnegative safe integers (sequence,
	// schemaVersion) by construction. The encoder emits whatever int64 it is
	// given — there is no range check here (round-2 B: an earlier comment
	// cited an absolute-value guard that does not exist); callers must pass
	// schema-valid values, and the golden tests pin the emitted bytes.
	out.WriteString(strconv.FormatInt(value, 10))
}

// appendCanonicalString writes an RFC 8785/ECMAScript-escaped string.
func appendCanonicalString(out *strings.Builder, value string) {
	out.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

// utf16UnitsLess reports whether left sorts before right by UTF-16 code
// units (RFC 8785 object-name ordering). Callers precompute the units once
// per key so the sort performs no per-comparison allocation.
func utf16UnitsLess(left, right []uint16) bool {
	for index := 0; index < len(left) && index < len(right); index++ {
		if left[index] != right[index] {
			return left[index] < right[index]
		}
	}
	return len(left) < len(right)
}
