package canonical

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestUTF16CodeUnitOrderingBoundaries(t *testing.T) {
	values := []string{"\ufffd", "😀", "\ue000", "\U00010000", "a", "Z", "\ud7ff"}
	sortStringsUTF16(values)
	want := []string{"Z", "a", "\ud7ff", "\U00010000", "😀", "\ue000", "\ufffd"}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("UTF-16 order = %q, want %q", values, want)
	}

	// U+10000 (D800 DC00) sorts before U+E000, unlike UTF-8/rune order.
	encoded, err := Marshal(Object{"\ue000": 1, "\U00010000": 2, "a": 3})
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"a":3,"` + "\U00010000" + `":2,"` + "\ue000" + `":1}`
	if string(encoded) != wantJSON {
		t.Fatalf("canonical order = %s, want %s", encoded, wantJSON)
	}
}

func TestMarshalDeterministicAndExactStrings(t *testing.T) {
	value := "e\u0301\u00e9\r\n\x00🌍"
	encoded, err := Marshal(Object{"z": value, "a": ""})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		again, err := Marshal(Object{"a": "", "z": value})
		if err != nil || !bytes.Equal(encoded, again) {
			t.Fatalf("deterministic iteration %d: %q, %v", i, again, err)
		}
	}
	parsed, err := Validate(encoded)
	if err != nil {
		t.Fatal(err)
	}
	object := parsed.(Object)
	if object["z"] != value || object["a"] != "" {
		t.Fatalf("string bytes changed: %#v", object)
	}
	if strings.Contains(string(encoded), "\\u2028") {
		t.Fatal("non-ASCII text was unexpectedly escaped")
	}
}

func TestParseRejectsInvalidUTF8DuplicatesAndSurrogates(t *testing.T) {
	invalidUTF8 := []byte{'{', '"', 'v', '"', ':', '"', 0xff, '"', '}'}
	if _, err := Parse(invalidUTF8); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("invalid UTF-8 error = %v", err)
	}
	if _, err := Marshal(string([]byte{0xff})); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("Marshal invalid UTF-8 error = %v", err)
	}
	if _, err := Marshal(Object{string([]byte{0xff}): 1}); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("Marshal invalid name error = %v", err)
	}
	for _, raw := range []string{`{"a":1,"a":2}`, `{"a":1,"\u0061":2}`} {
		if _, err := Parse([]byte(raw)); !errors.Is(err, ErrDuplicateName) {
			t.Errorf("duplicate %s error = %v", raw, err)
		}
	}
	for _, raw := range []string{`{"v":"\ud800"}`, `{"v":"\udc00"}`, `{"v":"\ud800\u0041"}`} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("unpaired surrogate accepted: %s", raw)
		}
	}
}

func TestUnicodeEscapePairsAndExactRoundTrip(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{raw: `{"v":"\ud800\udc00"}`, want: "\U00010000"},
		{raw: `{"v":"\udbff\udfff"}`, want: "\U0010ffff"},
		{raw: `{"v":"\u00e9"}`, want: "é"},
		{raw: `{"v":"\ud7ff"}`, want: "\ud7ff"},
		{raw: `{"v":"\ue000"}`, want: "\ue000"},
	}
	for _, test := range valid {
		parsed, err := Parse([]byte(test.raw))
		if err != nil {
			t.Errorf("valid Unicode escape %s rejected: %v", test.raw, err)
			continue
		}
		if got := parsed.(Object)["v"]; got != test.want {
			t.Errorf("Parse(%s) = %q, want %q", test.raw, got, test.want)
		}
		canonical, err := Marshal(parsed)
		if err != nil {
			t.Errorf("Marshal(%s): %v", test.raw, err)
			continue
		}
		roundTrip, err := Validate(canonical)
		if err != nil {
			t.Errorf("canonical round trip %q rejected: %v", canonical, err)
			continue
		}
		if got := roundTrip.(Object)["v"]; got != test.want {
			t.Errorf("round trip = %q, want %q", got, test.want)
		}
		again, err := Marshal(roundTrip)
		if err != nil || !bytes.Equal(canonical, again) {
			t.Errorf("exact bytes changed: %q != %q (%v)", canonical, again, err)
		}
		// RFC 8785 emits literal UTF-8 for non-control Unicode, so an escaped
		// non-ASCII input is valid JSON but not canonical CJSONv1 bytes.
		if _, err := Validate([]byte(test.raw)); !errors.Is(err, ErrNonCanonical) {
			t.Errorf("escaped Unicode Validate(%s) error = %v", test.raw, err)
		}
	}

	invalid := []string{
		`{"v":"\ud800"}`,
		`{"v":"\udc00"}`,
		`{"v":"\ud800\u0041"}`,
		`{"v":"\ud800x"}`,
		`{"v":"\ud800\u"}`,
		`{"v":"\ud800\udc"}`,
		`{"v":"\ud800\udc0"}`,
	}
	for _, raw := range invalid {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("unpaired/truncated surrogate accepted: %s", raw)
		}
	}
}

func TestValidateRejectsNoncanonicalBytesAndNumbers(t *testing.T) {
	for _, raw := range []string{
		`{ "a":1}`, `{"a":1} `, `{"b":1,"a":2}`, `{"a":"\/"}`,
		"{\"a\":1}\n", `{"a":1,"a":1}`,
	} {
		if _, err := Validate([]byte(raw)); err == nil {
			t.Errorf("noncanonical input accepted: %q", raw)
		}
	}
	for _, valid := range []string{"0", "-1", "9007199254740991", "-9007199254740991"} {
		if err := ValidateNumber(valid); err != nil {
			t.Errorf("valid number %q: %v", valid, err)
		}
	}
	for _, invalid := range []string{"-0", "00", "1.0", "1e0", "1E+2", "9007199254740992", "-9007199254740992", "", "+1"} {
		if err := ValidateNumber(invalid); !errors.Is(err, ErrInvalidNumber) {
			t.Errorf("invalid number %q error = %v", invalid, err)
		}
	}
	if _, err := Marshal(1.0); !errors.Is(err, ErrInvalidNumber) && err == nil {
		t.Fatal("floating-point value accepted")
	}
}

func TestParseAllowsSyntaxButValidateRequiresCanonicalForm(t *testing.T) {
	raw := []byte(`{ "b": [true, null], "a": "x" }`)
	if _, err := Parse(raw); err != nil {
		t.Fatalf("strict JSON syntax rejected: %v", err)
	}
	if _, err := Validate(raw); !errors.Is(err, ErrNonCanonical) {
		t.Fatalf("Validate error = %v, want ErrNonCanonical", err)
	}
}

func TestNDJSONFramingAndHashDomains(t *testing.T) {
	raw := []byte("{}\n")
	var calls int
	hashes, err := ReadNDJSON(context.Background(), bytes.NewReader(raw), 0, func(_ context.Context, record uint64, rawRecord []byte, object Object) error {
		calls++
		if record != 1 || !bytes.Equal(rawRecord, []byte("{}")) || len(object) != 0 {
			t.Fatalf("record = %d %q %#v", record, rawRecord, object)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lengthPrefixed := []byte{0, 0, 0, 2, '{', '}'}
	if calls != 1 || hashes.RecordCount != 1 || hashes.ByteCount != 3 ||
		hashes.PayloadSHA256 != SHA256(lengthPrefixed) || hashes.RepresentationSHA256 != SHA256(raw) ||
		hashes.PayloadSHA256 == hashes.RepresentationSHA256 {
		t.Fatalf("hash domains = %+v, calls %d", hashes, calls)
	}

	validEscapedCRLF := []byte(`{"v":"a\r\nb"}` + "\n")
	if _, err := ValidateNDJSON(validEscapedCRLF); err != nil {
		t.Fatalf("escaped CRLF content rejected: %v", err)
	}
	for _, invalid := range [][]byte{
		[]byte(""), []byte("{}"), []byte("{}\n\n"), []byte("\n"), []byte("{}\r\n"),
		[]byte("{}\n{}"), []byte("{} {} \n"), []byte("{}\n{ \"a\":1}\n"),
		[]byte("{\"v\":\"a\r\nb\"}\n"),
	} {
		if _, err := ValidateNDJSON(invalid); !errors.Is(err, ErrInvalidNDJSON) {
			t.Errorf("invalid NDJSON %q error = %v", invalid, err)
		}
	}
}

func TestWeakETagComparison(t *testing.T) {
	current := ETag{Strong: `"v1-abc"`, Weak: `W/"v1-abc"`}
	for _, header := range []string{`"v1-abc"`, `W/"v1-abc"`, `"other", W/"v1-abc"`, `*`} {
		if ConditionalStatus(header, current) != 304 {
			t.Errorf("If-None-Match %q did not weakly match", header)
		}
	}
	if ConditionalStatus(`"v1-old"`, current) != 200 {
		t.Fatal("stale validator did not return 200")
	}
}
