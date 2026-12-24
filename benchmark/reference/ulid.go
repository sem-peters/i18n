package reference

import (
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

// ulidAlphabet is the Crockford base32 alphabet of canonical ULIDs (the same
// alphabet the idempotency primitive's ParseULID decodes).
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ULIDGenerator mints real, timestamped, cryptographically random canonical
// uppercase ULIDs — the API-008 idempotency keys of the benchmark runs. Unlike
// the deterministic test generators, these carry genuine wall-clock
// timestamps and fresh randomness, so every run's keys are fresh and auditable
// (the runner's run_fresh_product_ulid evidence boundary). The encoding is the
// standard ULID layout (48-bit big-endian milliseconds + 80-bit entropy,
// Crockford base32, first character ≤ 7) that idempotency.ParseULID round-trips.
type ULIDGenerator struct {
	mu      sync.Mutex
	lastMS  uint64
	entropy [10]byte
	started bool
}

// NewULIDGenerator returns a real ULID generator.
func NewULIDGenerator() *ULIDGenerator {
	return &ULIDGenerator{}
}

// NewULIDString returns one canonical 26-character uppercase ULID string.
func (g *ULIDGenerator) NewULIDString() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := uint64(time.Now().UnixMilli())
	if g.started && now <= g.lastMS {
		// Same or earlier millisecond: keep the timestamp and increment the
		// 80-bit entropy big-endian (the ULID monotonicity rule).
		now = g.lastMS
		for i := len(g.entropy) - 1; i >= 0; i-- {
			g.entropy[i]++
			if g.entropy[i] != 0 {
				break
			}
		}
	} else {
		if _, err := rand.Read(g.entropy[:]); err != nil {
			return "", fmt.Errorf("reference: ULID entropy: %w", err)
		}
		g.lastMS = now
		g.started = true
	}
	var enc [26]byte
	ms := now
	enc[0] = ulidAlphabet[(ms>>45)&0x1F]
	enc[1] = ulidAlphabet[(ms>>40)&0x1F]
	enc[2] = ulidAlphabet[(ms>>35)&0x1F]
	enc[3] = ulidAlphabet[(ms>>30)&0x1F]
	enc[4] = ulidAlphabet[(ms>>25)&0x1F]
	enc[5] = ulidAlphabet[(ms>>20)&0x1F]
	enc[6] = ulidAlphabet[(ms>>15)&0x1F]
	enc[7] = ulidAlphabet[(ms>>10)&0x1F]
	enc[8] = ulidAlphabet[(ms>>5)&0x1F]
	enc[9] = ulidAlphabet[ms&0x1F]
	e := g.entropy
	enc[10] = ulidAlphabet[(e[0]>>3)&0x1F]
	enc[11] = ulidAlphabet[((e[0]<<2)|(e[1]>>6))&0x1F]
	enc[12] = ulidAlphabet[(e[1]>>1)&0x1F]
	enc[13] = ulidAlphabet[((e[1]<<4)|(e[2]>>4))&0x1F]
	enc[14] = ulidAlphabet[((e[2]<<1)|(e[3]>>7))&0x1F]
	enc[15] = ulidAlphabet[(e[3]>>2)&0x1F]
	enc[16] = ulidAlphabet[((e[3]<<3)|(e[4]>>5))&0x1F]
	enc[17] = ulidAlphabet[e[4]&0x1F]
	enc[18] = ulidAlphabet[(e[5]>>3)&0x1F]
	enc[19] = ulidAlphabet[((e[5]<<2)|(e[6]>>6))&0x1F]
	enc[20] = ulidAlphabet[(e[6]>>1)&0x1F]
	enc[21] = ulidAlphabet[((e[6]<<4)|(e[7]>>4))&0x1F]
	enc[22] = ulidAlphabet[((e[7]<<1)|(e[8]>>7))&0x1F]
	enc[23] = ulidAlphabet[(e[8]>>2)&0x1F]
	enc[24] = ulidAlphabet[((e[8]<<3)|(e[9]>>5))&0x1F]
	enc[25] = ulidAlphabet[e[9]&0x1F]
	return string(enc[:]), nil
}
