package runner

import (
	"crypto/sha256"
	"encoding/binary"
)

const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ValidULID reports whether value is a canonical 26-character Crockford
// Base32 ULID with the required two leading zero bits.
func ValidULID(value string) bool {
	if len(value) != 26 || value[0] > '7' {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'H') || (c >= 'J' && c <= 'K') || (c >= 'M' && c <= 'N') || (c >= 'P' && c <= 'T') || (c >= 'V' && c <= 'Z') {
			continue
		}
		return false
	}
	return true
}

// SyntheticULID returns a deterministic, format-valid identifier for smoke
// doubles only. It is not a timestamp-valid product idempotency key; real
// request factories must use the product's ULID generator and a fresh run ID.
func SyntheticULID(seed string, sequence uint64) string {
	h := sha256.New()
	_, _ = h.Write([]byte("i18n-benchmark-smoke-ulid/v1\x00"))
	_, _ = h.Write([]byte(seed))
	var encodedSequence [8]byte
	binary.BigEndian.PutUint64(encodedSequence[:], sequence)
	_, _ = h.Write(encodedSequence[:])
	digest := h.Sum(nil)
	var output [26]byte
	// ULID encodes 128 bits into 130 bits with two leading zero bits.
	for character := 0; character < 26; character++ {
		value := byte(0)
		for bit := 0; bit < 5; bit++ {
			streamBit := character*5 + bit
			if streamBit < 2 {
				continue
			}
			sourceBit := streamBit - 2
			byteIndex := sourceBit / 8
			bitIndex := 7 - sourceBit%8
			value |= ((digest[byteIndex] >> bitIndex) & 1) << (4 - bit)
		}
		output[character] = ulidAlphabet[value]
	}
	return string(output[:])
}
