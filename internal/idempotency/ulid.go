package idempotency

import (
	"errors"
	"fmt"
	"time"
)

// ULIDLength is the canonical 26-character ULID length.
const ULIDLength = 26

// ulidAlphabet is the Crockford base32 alphabet used for ULIDs.
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ulidDecodeTable maps one canonical uppercase Crockford character to its
// 5-bit value, or 0xff when the character is not in the alphabet. Lookalikes
// and lowercase are deliberately absent: API-008 keys are never normalized.
// The table is initialized once at package load.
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

// ULID is the 128-bit value represented by the canonical 26-character ULID
// string: 48 bits of Unix milliseconds followed by 80 bits of entropy.
type ULID [16]byte

// String returns the canonical uppercase Crockford base32 rendering. It uses
// the same allocation-free byte-oriented bit walk as internal/domain's
// encodeULID (P2-001 review round 1, F6), replacing the former math/big codec.
// Measured on the development machine (linux/arm64, Go 1.27): String ~89
// ns/op and ParseULID ~94 ns/op, both 0 allocs/op (BenchmarkULIDString /
// BenchmarkParseULID in ulid_bench_test.go). The former math/big codec allocated
// heavily per call; the exact old figures were not benchmarked before removal.
func (u ULID) String() string {
	var out [ULIDLength]byte
	position := -2 // the first character carries only 3 bits (value <= 7)
	for index := range out {
		var group int
		for bit := 0; bit < 5; bit++ {
			group <<= 1
			if position >= 0 {
				group |= (int(u[position/8]) >> (7 - uint(position%8))) & 1
			}
			position++
		}
		out[index] = ulidAlphabet[group]
	}
	return string(out[:])
}

// Timestamp returns the Unix-millisecond timestamp encoded in the ULID.
func (u ULID) Timestamp() time.Time {
	milliseconds := uint64(u[0])<<40 | uint64(u[1])<<32 | uint64(u[2])<<24 |
		uint64(u[3])<<16 | uint64(u[4])<<8 | uint64(u[5])
	return time.UnixMilli(int64(milliseconds)).UTC()
}

// ParseULID strictly parses one canonical uppercase ULID (ADR-0011 section
// 1): exactly 26 characters from the Crockford alphabet, first character at
// most 7 (128-bit bound). Lowercase, I/L/O lookalikes, and other lengths are
// rejected rather than normalized. The decoder is the byte-oriented inverse
// of String (P2-001 review round 1, F6), replacing the former math/big codec.
func ParseULID(value string) (ULID, error) {
	var result ULID
	if len(value) != ULIDLength {
		return result, fmt.Errorf("%w: got length %d, want %d", ErrInvalidKey, len(value), ULIDLength)
	}
	position := -2 // mirrors the encoder: the first character starts at bit -2
	for i := 0; i < len(value); i++ {
		digit := ulidDecodeTable[value[i]]
		if digit == 0xff {
			return result, fmt.Errorf("%w: non-canonical character %q at position %d", ErrInvalidKey, value[i], i)
		}
		if i == 0 && digit > 7 {
			return result, fmt.Errorf("%w: value exceeds 128 bits", ErrInvalidKey)
		}
		for bit := 4; bit >= 0; bit-- {
			if position >= 0 && position < 128 {
				if (int(digit)>>uint(bit))&1 == 1 {
					result[position/8] |= 1 << (7 - uint(position%8))
				}
			}
			position++
		}
	}
	return result, nil
}

// NewULID renders a ULID from a Unix-millisecond timestamp and 80 bits of
// entropy (the production key shape; tests use deterministic entropy).
func NewULID(timestampMs int64, entropy [10]byte) (ULID, error) {
	var result ULID
	if timestampMs < 0 {
		return result, fmt.Errorf("%w: timestamp before the Unix epoch", ErrInvalidKey)
	}
	if timestampMs > int64(1<<48-1) {
		return result, fmt.Errorf("%w: timestamp exceeds 48 bits", ErrInvalidKey)
	}
	ms := uint64(timestampMs)
	result[0] = byte(ms >> 40)
	result[1] = byte(ms >> 32)
	result[2] = byte(ms >> 24)
	result[3] = byte(ms >> 16)
	result[4] = byte(ms >> 8)
	result[5] = byte(ms)
	copy(result[6:], entropy[:])
	return result, nil
}

// validateFutureSkew rejects a ULID timestamp more than MaxULIDFutureSkew
// ahead of now (400 idempotency_clock_skew). Past timestamps are not skew;
// normal expiry rules apply to them.
func validateFutureSkew(key ULID, now time.Time) error {
	if key.Timestamp().After(now.Add(MaxULIDFutureSkew)) {
		return newError(400, "idempotency_clock_skew", 0,
			fmt.Errorf("%w: timestamp %s", ErrClockSkew, key.Timestamp().UTC().Format(time.RFC3339Nano)))
	}
	return nil
}

// errExpired maps to 410 idempotency_key_expired.
func errExpired(key ULID, expiry time.Time) error {
	return newError(410, "idempotency_key_expired", 0,
		fmt.Errorf("%w: key %s expiry %s", ErrExpired, key.String(), expiry.UTC().Format(time.RFC3339Nano)))
}

// errPayloadMismatch maps to 409 idempotency_payload_mismatch.
func errPayloadMismatch() error {
	return newError(409, "idempotency_payload_mismatch", 0, ErrPayloadMismatch)
}

// errWaitTimeout maps to 503 idempotency_wait_timeout with Retry-After: 1.
func errWaitTimeout() error {
	return newError(503, "idempotency_wait_timeout", WaitTimeoutRetryAfterSeconds, ErrWaitTimeout)
}

// errRecoveryRequired maps to 503 idempotency_recovery_required.
func errRecoveryRequired(cause error) error {
	if cause == nil {
		cause = ErrRecoveryRequired
	}
	return newError(503, "idempotency_recovery_required", 0, errors.Join(ErrRecoveryRequired, cause))
}
