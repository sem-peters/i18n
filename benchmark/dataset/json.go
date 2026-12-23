package dataset

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"
)

// JSON returns the deterministic benchmark-owned uncompressed namespace
// representation. It is not CJSONv1 or product canonical JSON. The returned
// byte slice is namespace-sized; WriteJSON is the streaming form.
func (v NamespaceView) JSON(ctx context.Context) ([]byte, error) {
	var buffer bytes.Buffer
	if err := v.WriteJSON(ctx, &buffer); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// WriteJSON writes deterministic, benchmark-owned, uncompressed JSON without a
// trailing newline. It explicitly labels the payload as not CJSONv1 and not
// product canonical JSON. Translation records are sorted by key and then by
// normative locale index; the locales array preserves catalog order exactly.
// Cancellation is checked between records and writes.
func (v NamespaceView) WriteJSON(ctx context.Context, output io.Writer) error {
	if v.generator == nil {
		return errors.New("dataset: nil NamespaceView generator")
	}
	if output == nil {
		return errors.New("dataset: nil JSON writer")
	}
	if ctx == nil {
		return errors.New("dataset: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	g := v.generator
	writer := &deterministicJSONWriter{ctx: ctx, writer: bufio.NewWriter(output)}
	write := func(value string) error { return writer.write(value) }
	writeString := func(value string) error { return writer.writeJSONString(value) }
	if err := writeBenchmarkJSONEnvelopePrefix(writer, g, NamespaceJSONSchemaVersion); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"application", v.Application()},
		{"environment", v.Environment()},
		{"namespace", v.Namespace()},
	} {
		if err := write(",\"" + field.name + "\":"); err != nil {
			return err
		}
		if err := writeString(field.value); err != nil {
			return err
		}
	}
	if err := write(",\"key_count\":"); err != nil {
		return err
	}
	if err := writer.writeInt(v.KeyCount()); err != nil {
		return err
	}
	if err := write(",\"value_count\":"); err != nil {
		return err
	}
	if err := writer.writeInt(v.Count()); err != nil {
		return err
	}

	localeIndices := g.orderedLocaleIndices()
	if err := write(",\"locales\":["); err != nil {
		return err
	}
	for i, localeIndex := range localeIndices {
		if i > 0 {
			if err := write(","); err != nil {
				return err
			}
		}
		if err := writeString(g.shape.LocaleSlug(localeIndex)); err != nil {
			return err
		}
	}
	if err := write("],\"translations\":["); err != nil {
		return err
	}

	keyIndices := g.sortedKeyIndices(v.application, v.namespace)
	first := true
	for _, keyIndex := range keyIndices {
		key := g.keyAt(v.application, v.namespace, keyIndex)
		for _, localeIndex := range localeIndices {
			if err := ctx.Err(); err != nil {
				return err
			}
			value := g.valueAt(v.application, v.environment, v.namespace, keyIndex, localeIndex, key)
			if !first {
				if err := write(","); err != nil {
					return err
				}
			}
			first = false
			if err := writeBenchmarkTranslationJSON(writer, value); err != nil {
				return err
			}
		}
	}
	if err := write("]}"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writer.writer.Flush(); err != nil {
		return err
	}
	return ctx.Err()
}

// writeBenchmarkJSONEnvelopePrefix writes the common explicit non-product
// metadata through initial_value_revision. The caller continues with a comma.
func writeBenchmarkJSONEnvelopePrefix(writer *deterministicJSONWriter, g *Generator, schemaVersion string) error {
	if err := writer.write("{\"schema_version\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(schemaVersion); err != nil {
		return err
	}
	if err := writer.write(",\"dataset_schema_version\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(GeneratorSchemaVersion); err != nil {
		return err
	}
	if err := writer.write(",\"profile\":"); err != nil {
		return err
	}
	if err := writeProfileJSON(writer, g.Profile()); err != nil {
		return err
	}
	if err := writer.write(",\"seed\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(g.Seed()); err != nil {
		return err
	}
	if err := writer.write(",\"seed_hex\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(g.SeedHex()); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"format", BenchmarkJSONFormat},
		{"compliance", BenchmarkJSONCompliance},
		{"initial_value_revision", InitialValueRevision},
	} {
		if err := writer.write(",\"" + field.name + "\":"); err != nil {
			return err
		}
		if err := writer.writeJSONString(field.value); err != nil {
			return err
		}
		if field.name == "compliance" {
			if err := writer.write(",\"product_canonical_json\":false,\"cjson_v1_compliant\":false"); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeProfileJSON(writer *deterministicJSONWriter, profile ProfileMetadata) error {
	if err := writer.write("{\"kind\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(profile.Kind); err != nil {
		return err
	}
	if err := writer.write(",\"schemaVersion\":"); err != nil {
		return err
	}
	if err := writer.write(strconv.Itoa(profile.SchemaVersion)); err != nil {
		return err
	}
	if err := writer.write(",\"profileVersion\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(profile.ProfileVersion); err != nil {
		return err
	}
	return writer.write("}")
}

func writeBenchmarkTranslationJSON(writer *deterministicJSONWriter, value Value) error {
	if err := writer.write("{\"key\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(value.Key); err != nil {
		return err
	}
	if err := writer.write(",\"locale\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(value.Locale); err != nil {
		return err
	}
	if err := writer.write(",\"present\":"); err != nil {
		return err
	}
	if err := writer.write(strconv.FormatBool(value.Present)); err != nil {
		return err
	}
	if err := writer.write(",\"revision\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(value.Revision); err != nil {
		return err
	}
	if err := writer.write(",\"value\":"); err != nil {
		return err
	}
	if err := writer.writeJSONString(value.Value); err != nil {
		return err
	}
	return writer.write("}")
}

type deterministicJSONWriter struct {
	ctx    context.Context
	writer *bufio.Writer
}

func (w *deterministicJSONWriter) write(value string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	_, err := io.WriteString(w.writer, value)
	return err
}

func (w *deterministicJSONWriter) writeBytes(value []byte) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	_, err := w.writer.Write(value)
	return err
}

func (w *deterministicJSONWriter) writeJSONString(value string) error {
	encoded, err := appendJSONString(nil, value)
	if err != nil {
		return err
	}
	return w.writeBytes(encoded)
}

func (w *deterministicJSONWriter) writeInt(value int64) error {
	return w.write(strconv.FormatInt(value, 10))
}

// appendJSONString applies the benchmark-owned deterministic string escaping
// contract. It is deliberately not represented as an RFC 8785/CJSONv1 codec.
// Only quote, reverse solidus, and U+0000 through U+001F are escaped. Short
// escapes are used where available; other controls use lowercase \u00xx.
func appendJSONString(destination []byte, value string) ([]byte, error) {
	if !utf8.ValidString(value) {
		return nil, fmt.Errorf("dataset: JSON string is not valid UTF-8")
	}
	destination = append(destination, '"')
	segmentStart := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		destination = append(destination, value[segmentStart:i]...)
		switch c {
		case '"', '\\':
			destination = append(destination, '\\', c)
		case '\b':
			destination = append(destination, '\\', 'b')
		case '\f':
			destination = append(destination, '\\', 'f')
		case '\n':
			destination = append(destination, '\\', 'n')
		case '\r':
			destination = append(destination, '\\', 'r')
		case '\t':
			destination = append(destination, '\\', 't')
		default:
			const hexadecimal = "0123456789abcdef"
			destination = append(destination, '\\', 'u', '0', '0', hexadecimal[c>>4], hexadecimal[c&0x0f])
		}
		segmentStart = i + 1
	}
	destination = append(destination, value[segmentStart:]...)
	destination = append(destination, '"')
	return destination, nil
}
