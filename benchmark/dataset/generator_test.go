package dataset

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func mustGenerator(t *testing.T, shape Shape, seed string) *Generator {
	t.Helper()
	g, err := NewGenerator(shape, seed)
	if err != nil {
		t.Fatalf("NewGenerator: %v", err)
	}
	return g
}

func collectDatasetValues(t *testing.T, g *Generator) []Value {
	t.Helper()
	var values []Value
	if err := g.ForEach(context.Background(), func(value Value) error {
		values = append(values, value)
		return nil
	}); err != nil {
		t.Fatalf("ForEach: %v", err)
	}
	return values
}

func TestDeterminismFingerprintAndStringSeed(t *testing.T) {
	firstGenerator := mustGenerator(t, SmokeShape, DefaultSeed)
	secondGenerator := mustGenerator(t, SmokeShape, DefaultSeed)
	first := collectDatasetValues(t, firstGenerator)
	second := collectDatasetValues(t, secondGenerator)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("same shape and complete seed produced different records")
	}
	firstFingerprint, err := firstGenerator.Fingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondFingerprint, err := secondGenerator.ContentFingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(firstFingerprint) != 64 || firstFingerprint != secondFingerprint {
		t.Fatalf("fingerprints differ or are malformed: %q / %q", firstFingerprint, secondFingerprint)
	}
	different := mustGenerator(t, SmokeShape, DefaultSeed+"|alternate")
	differentFingerprint, err := different.Fingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if differentFingerprint == firstFingerprint {
		t.Fatal("different complete seed strings produced the same fingerprint")
	}
	if different.Seed() != DefaultSeed+"|alternate" {
		t.Fatalf("Seed = %q", different.Seed())
	}
	if _, err := NewGenerator(SmokeShape, ""); err == nil {
		t.Fatal("empty seed unexpectedly accepted")
	}
}

func TestKeyUniquenessGrammarSuffixAndEnvironmentStability(t *testing.T) {
	shape := Shape{Applications: 2, Environments: 3, Namespaces: 4, KeysPerNamespace: 200, Locales: 2}
	g := mustGenerator(t, shape, DefaultSeed)
	for application := 0; application < shape.Applications; application++ {
		seen := make(map[string]struct{})
		for namespace := 0; namespace < shape.Namespaces; namespace++ {
			for keyIndex := 0; keyIndex < shape.KeysPerNamespace; keyIndex++ {
				key, err := g.KeyAt(application, namespace, keyIndex)
				if err != nil {
					t.Fatal(err)
				}
				if !ValidKey(key) {
					t.Fatalf("generated invalid key %q", key)
				}
				ordinal := namespace*200 + keyIndex
				suffix := "k" + base36ForTest(ordinal)
				if !strings.HasSuffix(key, suffix) {
					t.Fatalf("key %q lacks suffix %q", key, suffix)
				}
				if _, exists := seen[key]; exists {
					t.Fatalf("duplicate key %q in application %d", key, application)
				}
				seen[key] = struct{}{}
				for environment := 0; environment < shape.Environments; environment++ {
					value, err := g.ValueAt(application, environment, namespace, keyIndex, 0)
					if err != nil {
						t.Fatal(err)
					}
					if value.Key != key {
						t.Fatalf("key changed across environments: %q != %q", value.Key, key)
					}
				}
			}
		}
	}
	for _, value := range collectDatasetValues(t, mustGenerator(t, SmokeShape, DefaultSeed)) {
		if !value.Present || value.Value == "" || value.Revision != "1" || !utf8.ValidString(value.Value) || !ValidKey(value.Key) {
			t.Errorf("invalid reference value: %+v", value)
		}
	}
}

func base36ForTest(value int) string {
	if value == 0 {
		return "0"
	}
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	var buffer [32]byte
	position := len(buffer)
	for value > 0 {
		position--
		buffer[position] = alphabet[value%36]
		value /= 36
	}
	return string(buffer[position:])
}

func TestValueAtMatchesStream(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	type coordinate struct{ application, environment, namespace, key, locale string }
	fromStream := make(map[coordinate]Value)
	for _, value := range collectDatasetValues(t, g) {
		fromStream[coordinate{value.Application, value.Environment, value.Namespace, value.Key, value.Locale}] = value
	}
	if len(fromStream) != int(SmokeShape.TotalValues()) {
		t.Fatalf("stream coordinate count = %d", len(fromStream))
	}
	for application := 0; application < SmokeShape.Applications; application++ {
		for environment := 0; environment < SmokeShape.Environments; environment++ {
			for namespace := 0; namespace < SmokeShape.Namespaces; namespace++ {
				for keyIndex := 0; keyIndex < SmokeShape.KeysPerNamespace; keyIndex++ {
					for locale := 0; locale < SmokeShape.Locales; locale++ {
						value, err := g.ValueAt(application, environment, namespace, keyIndex, locale)
						if err != nil {
							t.Fatal(err)
						}
						key := coordinate{value.Application, value.Environment, value.Namespace, value.Key, value.Locale}
						if fromStream[key] != value {
							t.Fatalf("ValueAt(%d,%d,%d,%d,%d) differs from stream", application, environment, namespace, keyIndex, locale)
						}
					}
				}
			}
		}
	}
	if _, err := g.ValueAt(-1, 0, 0, 0, 0); !errors.Is(err, ErrInvalidIndex) {
		t.Fatalf("negative ValueAt error = %v", err)
	}
	if _, err := g.KeyAt(0, 0, SmokeShape.KeysPerNamespace); !errors.Is(err, ErrInvalidIndex) {
		t.Fatalf("out-of-range KeyAt error = %v", err)
	}
}

func TestStreamSinkCallbackErrorsAndCancellation(t *testing.T) {
	g := mustGenerator(t, SmokeShape, DefaultSeed)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := g.Stream(canceled, SinkFunc(func(context.Context, Value) error { calls++; return nil }))
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-canceled Stream error = %v, calls = %d", err, calls)
	}
	ctx, cancelMid := context.WithCancel(context.Background())
	calls = 0
	err = g.ForEach(ctx, func(Value) error {
		calls++
		if calls == 5 {
			cancelMid()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls != 5 {
		t.Fatalf("mid-stream cancellation error = %v, calls = %d", err, calls)
	}
	sentinel := errors.New("sink stopped")
	calls = 0
	err = g.ForEach(context.Background(), func(Value) error {
		calls++
		if calls == 3 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) || calls != 3 {
		t.Fatalf("callback error = %v, calls = %d", err, calls)
	}
	calls = 0
	if err := Generate(context.Background(), SmokeShape, DefaultSeed, SinkFunc(func(context.Context, Value) error {
		calls++
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if calls != int(SmokeShape.TotalValues()) {
		t.Fatalf("Generate calls = %d", calls)
	}
}
