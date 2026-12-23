package idempotency

import (
	"testing"
	"time"
)

func TestULIDRoundTripEdgeCases_API008(t *testing.T) {
	// Edge cases: min value, max value, various bit patterns
	cases := []struct {
		name string
		ms   int64
		ent  [10]byte
	}{
		{"zero", 0, [10]byte{}},
		{"max-timestamp", 1<<48 - 1, [10]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"max-all", 1<<48 - 1, [10]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"one-ms", 1, [10]byte{}},
		{"real-world", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli(), [10]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
		{"alternating", 0xAAAAAAAAAAAA, [10]byte{0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original, err := NewULID(tc.ms, tc.ent)
			if err != nil {
				t.Fatalf("NewULID: %v", err)
			}
			text := original.String()
			if len(text) != ULIDLength {
				t.Fatalf("String() length = %d, want %d", len(text), ULIDLength)
			}
			parsed, err := ParseULID(text)
			if err != nil {
				t.Fatalf("ParseULID(%q): %v", text, err)
			}
			if parsed != original {
				t.Errorf("round-trip mismatch: original=%x parsed=%x text=%s", original, parsed, text)
			}
			// Timestamp must round-trip too
			if parsed.Timestamp().UnixMilli() != tc.ms {
				t.Errorf("timestamp mismatch: got %d, want %d", parsed.Timestamp().UnixMilli(), tc.ms)
			}
		})
	}
	// Known ULID test vectors. The timestamp for 01ARZ3NDEKTSV4RRFFQ69G5FAV
	// is verified against the reference Crockford base32 decoding algorithm.
	known := []struct {
		text string
		ms   int64
	}{
		{"01ARZ3NDEKTSV4RRFFQ69G5FAV", 1469922850259},
		{"00000000000000000000000000", 0},
		{"7ZZZZZZZZZZZZZZZZZZZZZZZZZ", 1<<48 - 1},
		{"01KDVDNA000000000000000000", 1767225600000}, // 2026-01-01T00:00:00Z
	}
	for _, kv := range known {
		u, err := ParseULID(kv.text)
		if err != nil {
			t.Errorf("ParseULID(%q): %v", kv.text, err)
			continue
		}
		if u.String() != kv.text {
			t.Errorf("String() = %q, want %q", u.String(), kv.text)
		}
		if u.Timestamp().UnixMilli() != kv.ms {
			t.Errorf("Timestamp() = %d, want %d for %s", u.Timestamp().UnixMilli(), kv.ms, kv.text)
		}
	}
}
