package dataset

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
)

// EnvironmentJSONSchemaVersion versions the benchmark-owned deterministic
// application-environment JSON envelope. It is not CJSONv1 or a product schema.
const EnvironmentJSONSchemaVersion = "i18n.benchmark.dataset.environment-json/v2"

// EnvironmentView addresses every namespace in one application environment.
// Its methods are safe for concurrent use.
type EnvironmentView struct {
	generator   *Generator
	application int
	environment int
}

// Environment returns a random-access application-environment view using
// zero-based indices.
func (g *Generator) Environment(application, environment int) (EnvironmentView, error) {
	if g == nil {
		return EnvironmentView{}, errors.New("dataset: nil Generator")
	}
	if application < 0 || application >= g.shape.Applications ||
		environment < 0 || environment >= g.shape.Environments {
		return EnvironmentView{}, fmt.Errorf("%w: application=%d environment=%d", ErrInvalidIndex, application, environment)
	}
	return EnvironmentView{generator: g, application: application, environment: environment}, nil
}

// Application returns the view's application slug.
func (v EnvironmentView) Application() string {
	if v.generator == nil {
		return ""
	}
	return v.generator.shape.ApplicationSlug(v.application)
}

// Environment returns the view's environment slug.
func (v EnvironmentView) Environment() string {
	if v.generator == nil {
		return ""
	}
	return v.generator.shape.EnvironmentSlug(v.environment)
}

// NamespaceCount returns the number of namespaces in this view.
func (v EnvironmentView) NamespaceCount() int64 {
	if v.generator == nil {
		return 0
	}
	return int64(v.generator.shape.Namespaces)
}

// KeyCount returns the number of logical keys across all namespaces in this
// view. A logical key is counted once, not once per locale.
func (v EnvironmentView) KeyCount() int64 {
	if v.generator == nil {
		return 0
	}
	return v.generator.shape.KeysPerApplicationEnvironment()
}

// Count returns the number of values in this application-environment fetch.
func (v EnvironmentView) Count() int64 {
	if v.generator == nil {
		return 0
	}
	return v.generator.shape.ValuesPerApplicationEnvironment()
}

// Indices returns the zero-based application and environment indices.
func (v EnvironmentView) Indices() (int, int) { return v.application, v.environment }

// Stream emits this view in deterministic namespace-slug, key, and normative
// locale-index order. It retains ordering metadata and the current value, not
// an environment-sized value slice.
func (v EnvironmentView) Stream(ctx context.Context, sink Sink) error {
	if v.generator == nil {
		return errors.New("dataset: nil EnvironmentView generator")
	}
	if sink == nil {
		return errors.New("dataset: nil Sink")
	}
	if ctx == nil {
		return errors.New("dataset: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	g := v.generator
	namespaceIndices := g.sortedEnvironmentNamespaceIndices()
	localeIndices := g.orderedLocaleIndices()
	emit := func(value Value) error { return sink.WriteValue(ctx, value) }
	for _, namespaceIndex := range namespaceIndices {
		if err := ctx.Err(); err != nil {
			return err
		}
		namespaceView, err := g.Namespace(v.application, v.environment, namespaceIndex)
		if err != nil {
			return err
		}
		if err := streamEnvironmentNamespace(ctx, namespaceView, localeIndices, emit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ForEach emits this view to a callback in the same order as Stream.
func (v EnvironmentView) ForEach(ctx context.Context, callback Callback) error {
	if callback == nil {
		return errors.New("dataset: nil Callback")
	}
	return v.Stream(ctx, SinkFunc(func(_ context.Context, value Value) error {
		return callback(value)
	}))
}

// JSON returns the deterministic benchmark-owned uncompressed environment
// representation. It is not CJSONv1 or product canonical JSON.
func (v EnvironmentView) JSON(ctx context.Context) ([]byte, error) {
	var buffer bytes.Buffer
	if err := v.WriteJSON(ctx, &buffer); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// WriteJSON writes deterministic, benchmark-owned, uncompressed JSON without a
// trailing newline. The locales array preserves normative catalog order.
// Namespaces and keys use deterministic bytewise ordering; translations use
// normative locale-index order. Cancellation is checked between records/writes.
func (v EnvironmentView) WriteJSON(ctx context.Context, output io.Writer) error {
	if v.generator == nil {
		return errors.New("dataset: nil EnvironmentView generator")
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
	if err := writeBenchmarkJSONEnvelopePrefix(writer, g, EnvironmentJSONSchemaVersion); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"application", v.Application()},
		{"environment", v.Environment()},
	} {
		if err := write(",\"" + field.name + "\":"); err != nil {
			return err
		}
		if err := writeString(field.value); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name  string
		value int64
	}{
		{"namespace_count", v.NamespaceCount()},
		{"key_count", v.KeyCount()},
		{"value_count", v.Count()},
	} {
		if err := write(",\"" + field.name + "\":"); err != nil {
			return err
		}
		if err := writer.writeInt(field.value); err != nil {
			return err
		}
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
	if err := write("],\"namespaces\":["); err != nil {
		return err
	}

	namespaceIndices := g.sortedEnvironmentNamespaceIndices()
	for i, namespaceIndex := range namespaceIndices {
		if err := ctx.Err(); err != nil {
			return err
		}
		namespaceView, err := g.Namespace(v.application, v.environment, namespaceIndex)
		if err != nil {
			return err
		}
		if i > 0 {
			if err := write(","); err != nil {
				return err
			}
		}
		if err := write("{\"namespace\":"); err != nil {
			return err
		}
		if err := writeString(namespaceView.Namespace()); err != nil {
			return err
		}
		if err := write(",\"translations\":["); err != nil {
			return err
		}
		first := true
		err = streamEnvironmentNamespace(ctx, namespaceView, localeIndices, func(value Value) error {
			if !first {
				if err := write(","); err != nil {
					return err
				}
			}
			first = false
			return writeBenchmarkTranslationJSON(writer, value)
		})
		if err != nil {
			return err
		}
		if err := write("]}"); err != nil {
			return err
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

func streamEnvironmentNamespace(ctx context.Context, view NamespaceView, localeIndices []int, emit func(Value) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := view.generator
	keyIndices := g.sortedKeyIndices(view.application, view.namespace)
	for _, keyIndex := range keyIndices {
		key := g.keyAt(view.application, view.namespace, keyIndex)
		for _, localeIndex := range localeIndices {
			if err := ctx.Err(); err != nil {
				return err
			}
			value := g.valueAt(view.application, view.environment, view.namespace, keyIndex, localeIndex, key)
			if err := emit(value); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (g *Generator) sortedEnvironmentNamespaceIndices() []int {
	indices := make([]int, g.shape.Namespaces)
	slugs := make([]string, g.shape.Namespaces)
	for i := range indices {
		indices[i] = i
		slugs[i] = g.shape.NamespaceSlug(i)
	}
	sort.Slice(indices, func(i, j int) bool {
		left, right := slugs[indices[i]], slugs[indices[j]]
		if left == right {
			return indices[i] < indices[j]
		}
		return left < right
	})
	return indices
}
