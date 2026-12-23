package client

import (
	"strings"
	"testing"
	"time"
)

func TestNewULIDCanonicalForm(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id, err := NewULID(now)
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	if len(id) != ULIDLength {
		t.Fatalf("ULID length = %d, want %d", len(id), ULIDLength)
	}
	if err := ValidateULID(id); err != nil {
		t.Fatalf("generated ULID %q does not validate: %v", id, err)
	}
	// The timestamp component must round-trip the generating instant.
	timestamp, err := ULIDTimestamp(id)
	if err != nil {
		t.Fatalf("ULIDTimestamp: %v", err)
	}
	if !timestamp.Equal(now) {
		t.Fatalf("ULID timestamp = %v, want %v", timestamp, now)
	}
}

func TestNewULIDUniqueness(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := NewULID(now)
		if err != nil {
			t.Fatalf("NewULID: %v", err)
		}
		if seen[id] {
			t.Fatalf("duplicate ULID %q within one millisecond", id)
		}
		seen[id] = true
	}
}

func TestValidateULIDRejectsNonCanonical(t *testing.T) {
	valid, err := NewULID(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	cases := map[string]string{
		"empty":             "",
		"too short":         valid[:25],
		"too long":          valid + "0",
		"lowercase":         strings.ToLower(valid),
		"lookalike I":       "I" + valid[1:],
		"lookalike L":       "L" + valid[1:],
		"lookalike O":       "O" + valid[1:],
		"first char > 7":    "8" + valid[1:],
		"punctuation":       "!" + valid[1:],
		"space":             " " + valid[1:],
		"known valid lower": "01arz3ndektsv4rrffq69g5fav",
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateULID(value); err == nil {
				t.Fatalf("ValidateULID(%q) = nil, want error", value)
			}
		})
	}
}

func TestValidateULIDAcceptsCanonicalBoundary(t *testing.T) {
	// Maximum 128-bit ULID: first character 7, all remaining characters Z.
	maximum := "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	if err := ValidateULID(maximum); err != nil {
		t.Fatalf("ValidateULID(%q) = %v, want nil", maximum, err)
	}
	// Minimum ULID.
	minimum := "00000000000000000000000000"
	if err := ValidateULID(minimum); err != nil {
		t.Fatalf("ValidateULID(%q) = %v, want nil", minimum, err)
	}
}

func TestULIDTimestampRejectsInvalid(t *testing.T) {
	if _, err := ULIDTimestamp("not-a-ulid"); err == nil {
		t.Fatal("ULIDTimestamp(invalid) = nil error, want error")
	}
}

func TestULIDTimestampRoundTrip(t *testing.T) {
	// Millisecond precision is what the ULID encodes.
	now := time.Date(2026, 6, 15, 12, 30, 45, 123000000, time.UTC)
	id, err := NewULID(now)
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	timestamp, err := ULIDTimestamp(id)
	if err != nil {
		t.Fatalf("ULIDTimestamp: %v", err)
	}
	if !timestamp.Equal(now) {
		t.Fatalf("round trip = %v, want %v", timestamp, now)
	}
}
