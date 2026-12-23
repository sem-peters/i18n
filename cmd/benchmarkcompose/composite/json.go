package composite

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// decodeJSON rejects duplicate object names at every depth and trailing JSON
// values. encoding/json's map decoder alone would silently accept duplicates,
// which would make the hashed bytes ambiguous to independent consumers.
func decodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err == nil {
		return nil, errors.New("multiple top-level JSON values")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing JSON data: %w", err)
	}
	return value, nil
}

func decodeJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			nameToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := nameToken.(string)
			if !ok {
				return nil, errors.New("object name is not a string")
			}
			if _, duplicate := object[name]; duplicate {
				return nil, fmt.Errorf("duplicate object name %q", name)
			}
			child, err := decodeJSONValue(decoder)
			if err != nil {
				return nil, fmt.Errorf("object field %q: %w", name, err)
			}
			object[name] = child
		}
		closing, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if closing != json.Delim('}') {
			return nil, errors.New("object is not closed")
		}
		return object, nil
	case '[':
		var array []any
		for decoder.More() {
			child, err := decodeJSONValue(decoder)
			if err != nil {
				return nil, fmt.Errorf("array item %d: %w", len(array), err)
			}
			array = append(array, child)
		}
		closing, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if closing != json.Delim(']') {
			return nil, errors.New("array is not closed")
		}
		if array == nil {
			array = []any{}
		}
		return array, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func decodeObject(data []byte) (map[string]any, error) {
	value, err := decodeJSON(data)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("top-level JSON value must be an object")
	}
	return object, nil
}

func decodeStrictObject(data []byte, destination any) (map[string]any, error) {
	object, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return nil, err
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, err
	}
	return object, nil
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func asObject(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok
}

func asArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

func childObject(object map[string]any, key string) (map[string]any, bool) {
	child, ok := object[key].(map[string]any)
	return child, ok
}

func childArray(object map[string]any, key string) ([]any, bool) {
	child, ok := object[key].([]any)
	return child, ok
}

func stringValue(object map[string]any, key string) (string, bool) {
	value, exists := object[key]
	if !exists {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

func boolValue(object map[string]any, key string) (bool, bool) {
	value, exists := object[key]
	if !exists {
		return false, false
	}
	boolean, ok := value.(bool)
	return boolean, ok
}

func int64Value(object map[string]any, key string) (int64, bool) {
	value, exists := object[key]
	if !exists {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	return parsed, err == nil
}

func uint64Value(object map[string]any, key string) (uint64, bool) {
	value, exists := object[key]
	if !exists {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseUint(number.String(), 10, 64)
	return parsed, err == nil
}

func float64Value(object map[string]any, key string) (float64, bool) {
	value, exists := object[key]
	if !exists {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Float64()
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false
	}
	return parsed, true
}

func timeValue(object map[string]any, key string) (time.Time, bool) {
	text, ok := stringValue(object, key)
	if !ok {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func field(parent, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

func indexField(parent string, index int) string {
	return fmt.Sprintf("%s[%d]", parent, index)
}

func backendField(parent, backend string) string {
	return fmt.Sprintf("%s[%s]", parent, backend)
}

func normalizedText(value string) string {
	return strings.TrimSpace(value)
}

func equalFloat(left, right float64) bool {
	if math.IsNaN(left) || math.IsNaN(right) || math.IsInf(left, 0) || math.IsInf(right, 0) {
		return false
	}
	if left == right {
		return true
	}
	difference := math.Abs(left - right)
	scale := math.Max(1, math.Max(math.Abs(left), math.Abs(right)))
	return difference <= 1e-12*scale
}

func validSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
