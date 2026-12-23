package canonical

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/iotest"
)

func TestParseTopLevelNumberWhitespaceBoundary(t *testing.T) {
	for _, raw := range []string{" 1", "1 ", "\t-1\n"} {
		if _, err := Parse([]byte(raw)); err != nil {
			t.Errorf("Parse(%q) rejected legal JSON whitespace: %v", raw, err)
		}
		if _, err := Validate([]byte(raw)); !errors.Is(err, ErrNonCanonical) {
			t.Errorf("Validate(%q) error = %v, want ErrNonCanonical", raw, err)
		}
	}
	spaced := []byte(" \n{\"a\":1}\t")
	if _, err := Parse(spaced); err != nil {
		t.Fatalf("legal document whitespace rejected: %v", err)
	}
	if _, err := Validate(spaced); !errors.Is(err, ErrNonCanonical) {
		t.Fatalf("Validate spaced document error = %v, want ErrNonCanonical", err)
	}
}

func TestNDJSONMaxIntAndRetainedHandlerRecords(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	if _, err := ReadNDJSON(context.Background(), bytes.NewReader([]byte("{}\n")), maxInt, nil); err != nil {
		t.Fatalf("MaxInt record limit rejected a small record: %v", err)
	}

	first := []byte(`{"a":1}`)
	second := []byte(`{"b":2}`)
	raw := append(append(append([]byte(nil), first...), '\n'), second...)
	raw = append(raw, '\n')
	var retained [][]byte
	_, err := ReadNDJSON(context.Background(), iotest.OneByteReader(bytes.NewReader(raw)), 0, func(_ context.Context, _ uint64, record []byte, _ Object) error {
		retained = append(retained, record)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(retained) != 2 || !bytes.Equal(retained[0], first) || !bytes.Equal(retained[1], second) {
		t.Fatalf("retained handler records changed: %q", retained)
	}
}

func TestSnapshotInvalidUTF8AndZeroByteNDJSONPreflight(t *testing.T) {
	snapshot := referenceSnapshot(t)
	snapshot.Namespaces[1].Keys[2].Values["en"] = Value{Text: string([]byte{0xff}), Present: true}
	if err := ValidateSnapshot(snapshot); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("invalid present UTF-8 error = %v, want ErrInvalidUTF8", err)
	}
	var output bytes.Buffer
	if err := WriteSnapshotNDJSON(context.Background(), &output, snapshot); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("invalid snapshot write error = %v, want ErrInvalidUTF8", err)
	}
	if output.Len() != 0 {
		t.Fatalf("invalid snapshot wrote %d bytes before preflight failed", output.Len())
	}

	missing := referenceSnapshot(t)
	missing.Namespaces[1].Keys[0].Values["fr"] = Value{Text: string([]byte{0xff}), Present: false}
	if err := ValidateSnapshot(missing); err != nil {
		t.Fatalf("null value's ignored text changed missing semantics: %v", err)
	}
}

func hasJSONSyntaxCause(err error) bool {
	var syntax *json.SyntaxError
	return errors.As(err, &syntax)
}

func TestMalformedJSONSchemaErrorAndCauseChains(t *testing.T) {
	for _, raw := range []string{"{", `{"a":}`, `{"a":"\x"}`, `{} {}`} {
		_, err := Parse([]byte(raw))
		if !IsSchemaError(err) || !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("Parse(%q) error = %v, want classified ErrInvalidJSON", raw, err)
		}
	}
	if _, err := Parse([]byte("{")); !hasJSONSyntaxCause(err) {
		t.Fatalf("truncated JSON lost its syntax cause: %v", err)
	}
	_, err := ValidateNDJSON([]byte("{\n"))
	if !IsSchemaError(err) || !errors.Is(err, ErrInvalidNDJSON) || !errors.Is(err, ErrInvalidJSON) || !hasJSONSyntaxCause(err) {
		t.Fatalf("NDJSON error chain = %v, want framing, JSON, and syntax causes", err)
	}
}

func TestSnapshotNDJSONExplicitRecordLimit(t *testing.T) {
	var raw bytes.Buffer
	if err := WriteSnapshotNDJSON(context.Background(), &raw, referenceSnapshot(t)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParseSnapshotNDJSONWithMaxRecordBytes(raw.Bytes(), 1); !errors.Is(err, ErrInvalidNDJSON) {
		t.Fatalf("small snapshot record limit error = %v, want ErrInvalidNDJSON", err)
	}
	if _, _, err := ParseSnapshotNDJSONWithMaxRecordBytes(raw.Bytes(), raw.Len()); err != nil {
		t.Fatalf("exact enclosing snapshot record limit rejected: %v", err)
	}
}

func TestLocaleCoreVariantDuplicatesAndPrivateUseControls(t *testing.T) {
	valid := []string{
		"en-abcde",
		"en-1abc",
		"es-1234",
		"de-CH-1901",
		"en-abcde-x-abcde",
		"en-x-abcde-abcde",
		"x-abcde-abcde",
	}
	for _, locale := range valid {
		if _, err := ExportStructureHash([]string{locale}, nil); err != nil {
			t.Errorf("valid locale %q rejected: %v", locale, err)
		}
	}
	invalid := []string{
		"en-abcde-abcde",
		"de-CH-1901-1901",
		"en-abcde-abcde-x-acme",
	}
	for _, locale := range invalid {
		if _, err := ExportStructureHash([]string{locale}, nil); !errors.Is(err, ErrSchema) {
			t.Errorf("invalid locale %q error = %v, want ErrSchema", locale, err)
		}
	}
}
