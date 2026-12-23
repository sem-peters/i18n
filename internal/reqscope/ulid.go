package reqscope

import (
	"crypto/rand"
	"fmt"
	"time"
)

// ulidAlphabet is the Crockford base32 alphabet used for ULIDs. The format
// is the standard ULID encoding shared by internal/identity and
// internal/idempotency; this package keeps a private copy of the tiny
// encoder (P2-005 round-1 quality minor 5) because a request-correlation ID
// is not an idempotency key and the HTTP middleware deliberately does not
// depend on the idempotency package's key-validation semantics — the three
// copies are byte-compatible by construction and pinned by their packages'
// own round-trip tests.
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID returns a canonical 26-character ULID for one error-envelope
// requestId (ADR-0010: a server ULID independent of the client's idempotency
// key). It mirrors the identity package's generator.
func newULID(now time.Time) (string, error) {
	var id [16]byte
	ms := now.UnixMilli()
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	if _, err := rand.Read(id[6:]); err != nil {
		return "", fmt.Errorf("reqscope: generate ULID entropy: %w", err)
	}
	return encodeULID(id), nil
}

func encodeULID(id [16]byte) string {
	var out [26]byte
	position := -2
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
