package client

import (
	"crypto/rand"
	"errors"
	"fmt"
	"time"
)

// ULIDLength is the canonical 26-character ULID length.
const ULIDLength = 26

// ulidAlphabet is the Crockford base32 alphabet used for ULIDs. It matches
// the server-side alphabet (internal/idempotency, internal/domain) byte for
// byte; the public client keeps its own copy because ADR-0002 prohibits
// cmd/i18nctl and the public client packages from importing internal/
// server packages ("the CLI must use public client contracts, not server
// internals").
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ulidDecodeTable maps one canonical uppercase Crockford character to its
// 5-bit value, or 0xff when the character is not in the alphabet. Lookalikes
// and lowercase are deliberately absent: API-008 keys are never normalized.
var ulidDecodeTable = func() [256]byte {
	var table [256]byte
	for i := range table {
		table[i] = 0xff
	}
	for i := 0; i < len(ulidAlphabet); i++ {
		table[ulidAlphabet[i]] = byte(i)
	}
	return table
}()

// ErrInvalidULID is returned when a string is not a canonical uppercase ULID.
var ErrInvalidULID = errors.New("client: invalid ULID")

// NewULID returns a canonical 26-character uppercase ULID for the given
// instant: 48 bits of Unix milliseconds followed by 80 bits of CSPRNG
// entropy. It is used for API-008 Idempotency-Key values, which the server
// validates as strict canonical uppercase ULIDs (ADR-0011); the timestamp
// component also drives the server's retention-expiry computation, so the
// caller's clock must be reasonably synchronized.
func NewULID(now time.Time) (string, error) {
	var id [16]byte
	ms := now.UnixMilli()
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	if _, err := rand.Read(id[6:]); err != nil {
		return "", fmt.Errorf("client: generate ULID entropy: %w", err)
	}
	return encodeULID(id), nil
}

// encodeULID renders the 128-bit value as 26 Crockford-base32 characters,
// most-significant character first (the standard ULID text form). It is
// byte-compatible with the server-side encoders.
func encodeULID(id [16]byte) string {
	var out [ULIDLength]byte
	position := -2 // the first character carries only 3 bits (value <= 7)
	for index := range out {
		var group int
		for bit := 0; bit < 5; bit++ {
			group <<= 1
			if position >= 0 {
				group |= (int(id[position/8]) >> (7 - uint(position%8))) & 1
			}
			position++
		}
		out[index] = ulidAlphabet[group]
	}
	return string(out[:])
}

// ValidateULID strictly validates one canonical uppercase ULID (ADR-0011):
// exactly 26 characters from the Crockford alphabet with the first character
// at most 7 (the 128-bit bound). Lowercase, I/L/O lookalikes, and other
// lengths are rejected rather than normalized, matching the server's own
// ParseULID so a client-side validation failure predicts a server 400
// invalid_idempotency_key exactly.
func ValidateULID(value string) error {
	if len(value) != ULIDLength {
		return fmt.Errorf("%w: got length %d, want %d", ErrInvalidULID, len(value), ULIDLength)
	}
	for i := 0; i < len(value); i++ {
		if ulidDecodeTable[value[i]] == 0xff {
			return fmt.Errorf("%w: non-canonical character %q at position %d", ErrInvalidULID, value[i], i)
		}
	}
	if value[0] > '7' {
		return fmt.Errorf("%w: first character %q exceeds the 128-bit bound", ErrInvalidULID, value[0])
	}
	return nil
}

// ULIDTimestamp extracts the Unix-millisecond timestamp encoded in a canonical
// ULID. It is used to display idempotency-key age and to predict the server's
// retention-expiry behavior; the input must already be validated.
//
// Round-1 (Perf minor 6): only the first 10 characters are decoded — they
// carry exactly the 48 timestamp bits (the first character contributes 3
// bits, the next nine contribute 5 each: 3 + 9×5 = 48) — instead of walking
// all 26 characters for the full 128-bit value.
func ULIDTimestamp(value string) (time.Time, error) {
	if err := ValidateULID(value); err != nil {
		return time.Time{}, err
	}
	// Decode the leading 48 bits (10 characters) into the 6 timestamp bytes.
	var timestampBytes [6]byte
	bitPos := -2 // mirrors the encoder: the first character starts at bit -2
	for index := 0; index < 10; index++ {
		digit := ulidDecodeTable[value[index]]
		for bit := 4; bit >= 0; bit-- {
			if bitPos >= 0 && bitPos < 48 {
				timestampBytes[bitPos>>3] |= byte((digit>>uint(bit))&1) << (7 - uint(bitPos&7))
			}
			bitPos++
		}
	}
	milliseconds := uint64(timestampBytes[0])<<40 | uint64(timestampBytes[1])<<32 |
		uint64(timestampBytes[2])<<24 | uint64(timestampBytes[3])<<16 |
		uint64(timestampBytes[4])<<8 | uint64(timestampBytes[5])
	return time.UnixMilli(int64(milliseconds)).UTC(), nil
}
