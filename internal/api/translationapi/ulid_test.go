package translationapi

import (
	"strings"
	"testing"
	"time"
)

// TestNewRequestULIDFormat pins the request-correlation ULID shape: 26
// Crockford-base32 characters, a deterministic timestamp prefix for a fixed
// clock, and distinct entropy across calls.
func TestNewRequestULIDFormat(t *testing.T) {
	fixed := time.Date(2026, 3, 14, 12, 0, 0, 0, time.UTC)
	first, err := newRequestULID(fixed)
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	if len(first) != 26 {
		t.Fatalf("ULID length = %d, want 26 (%q)", len(first), first)
	}
	for _, r := range first {
		if !strings.ContainsRune(ulidAlphabet, r) {
			t.Fatalf("ULID %q contains %q outside the Crockford alphabet", first, r)
		}
	}
	// The first 10 characters encode the 48-bit timestamp; a fixed clock must
	// produce a fixed prefix.
	second, err := newRequestULID(fixed)
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	if first[:10] != second[:10] {
		t.Errorf("timestamp prefix %q != %q for the same clock instant", first[:10], second[:10])
	}
	if first == second {
		t.Errorf("two calls returned the identical ULID %q; entropy is not random", first)
	}
	// A later instant moves the timestamp prefix forward.
	later, err := newRequestULID(fixed.Add(time.Second))
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	if later[:10] <= first[:10] {
		t.Errorf("later timestamp prefix %q does not exceed earlier %q", later[:10], first[:10])
	}
}

// TestNewRequestULIDTimestampRoundTrip decodes the first 10 characters back
// into milliseconds and proves they encode the clock instant (the standard
// ULID timestamp layout, byte-compatible with the identity/reqscope
// generators).
func TestNewRequestULIDTimestampRoundTrip(t *testing.T) {
	instant := time.Date(2026, 1, 2, 3, 4, 5, 678000000, time.UTC)
	id, err := newRequestULID(instant)
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	var ms int64
	for _, r := range id[:10] {
		ms = ms*32 + int64(strings.IndexRune(ulidAlphabet, r))
	}
	if ms != instant.UnixMilli() {
		t.Errorf("decoded timestamp %d ms, want %d ms", ms, instant.UnixMilli())
	}
}

// TestEncodeULIDDeterministic pins the bit-layout encoder: identical input
// bytes render identical text, and the all-zero value renders all zero
// characters.
func TestEncodeULIDDeterministic(t *testing.T) {
	var zero [16]byte
	if got := encodeULID(zero); got != strings.Repeat("0", 26) {
		t.Errorf("encodeULID(zero) = %q, want 26 zero characters", got)
	}
	var id [16]byte
	for i := range id {
		id[i] = byte(i * 7)
	}
	if encodeULID(id) != encodeULID(id) {
		t.Errorf("encodeULID is not deterministic for %x", id)
	}
	if len(encodeULID(id)) != 26 {
		t.Errorf("encodeULID length = %d, want 26", len(encodeULID(id)))
	}
}
