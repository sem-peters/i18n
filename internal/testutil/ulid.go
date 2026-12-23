package testutil

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

const ULIDLength = 26

const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var ulidDecode = func() [256]byte {
	var table [256]byte
	for i := range table {
		table[i] = 0xff
	}
	for i := 0; i < len(ulidAlphabet); i++ {
		table[ulidAlphabet[i]] = byte(i)
	}
	// Crockford Base32 commonly accepts these look-alike characters.
	table['I'] = 1
	table['L'] = 1
	table['O'] = 0
	for i := 0; i < len(ulidAlphabet); i++ {
		ch := ulidAlphabet[i]
		if ch >= 'A' && ch <= 'Z' {
			table[ch+'a'-'A'] = byte(i)
		}
	}
	table['i'] = 1
	table['l'] = 1
	table['o'] = 0
	return table
}()

// ULID is the 128-bit value represented by the canonical 26-character ULID
// string: 48 bits of Unix milliseconds followed by 80 bits of entropy.
type ULID [16]byte

var (
	ErrInvalidULID          = errors.New("invalid ULID")
	ErrULIDEntropyExhausted = errors.New("ULID entropy exhausted")
)

func (u ULID) String() string {
	n := new(big.Int).SetBytes(u[:])
	mask := big.NewInt(31)
	var encoded [ULIDLength]byte
	for i := len(encoded) - 1; i >= 0; i-- {
		value := new(big.Int).And(n, mask).Uint64()
		encoded[i] = ulidAlphabet[value]
		n.Rsh(n, 5)
	}
	return string(encoded[:])
}

// ParseULID accepts only canonical uppercase Crockford Base32. Lowercase and
// I/L/O lookalikes are rejected rather than normalized. ParseULIDLiberal is the
// separate, explicitly non-API-008 generic helper.
func ParseULID(value string) (ULID, error) {
	return parseULID(value, false)
}

// ParseAPI008ULID is the strict public idempotency-key parser.
func ParseAPI008ULID(value string) (ULID, error) {
	return ParseULID(value)
}

// ParseULIDLiberal accepts lowercase and Crockford lookalikes for generic
// fixtures only. It must never be used for API-008 keys.
func ParseULIDLiberal(value string) (ULID, error) {
	return parseULID(value, true)
}

func parseULID(value string, liberal bool) (ULID, error) {
	var result ULID
	if len(value) != ULIDLength {
		return result, fmt.Errorf("%w: got length %d, want %d", ErrInvalidULID, len(value), ULIDLength)
	}
	n := new(big.Int)
	base := big.NewInt(32)
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if !liberal && !strings.ContainsRune(ulidAlphabet, rune(ch)) {
			return result, fmt.Errorf("%w: non-canonical character %q at position %d", ErrInvalidULID, ch, i)
		}
		digit := ulidDecode[ch]
		if digit == 0xff {
			return result, fmt.Errorf("%w: invalid character %q at position %d", ErrInvalidULID, ch, i)
		}
		if i == 0 && digit > 7 {
			return result, fmt.Errorf("%w: value exceeds 128 bits", ErrInvalidULID)
		}
		n.Mul(n, base)
		n.Add(n, new(big.Int).SetUint64(uint64(digit)))
	}
	decoded := n.Bytes()
	if len(decoded) > len(result) {
		return result, fmt.Errorf("%w: value exceeds 128 bits", ErrInvalidULID)
	}
	copy(result[len(result)-len(decoded):], decoded)
	return result, nil
}

// Timestamp returns the Unix-millisecond timestamp encoded in the ULID.
func (u ULID) Timestamp() time.Time {
	milliseconds := uint64(u[0])<<40 | uint64(u[1])<<32 | uint64(u[2])<<24 |
		uint64(u[3])<<16 | uint64(u[4])<<8 | uint64(u[5])
	return time.UnixMilli(int64(milliseconds)).UTC()
}

// Time is an alias for Timestamp.
func (u ULID) Time() time.Time { return u.Timestamp() }

func (u ULID) IsZero() bool { return u == ULID{} }

func (u ULID) Compare(other ULID) int { return bytes.Compare(u[:], other[:]) }

func (u ULID) MarshalText() ([]byte, error) { return []byte(u.String()), nil }
func (u *ULID) UnmarshalText(text []byte) error {
	parsed, err := ParseULID(string(text))
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}
func (u ULID) MarshalJSON() ([]byte, error) { return json.Marshal(u.String()) }
func (u *ULID) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidULID, err)
	}
	return u.UnmarshalText([]byte(value))
}

// ULIDGenerator is the small port used by idempotency and fixture code.
type ULIDGenerator interface {
	NewULID() (ULID, error)
}

// DeterministicULIDGenerator produces monotonic ULIDs from a Clock and a
// seed. Entropy increases for equal or backwards timestamps; advancing the
// clock changes the timestamp without consuming randomness.
type DeterministicULIDGenerator struct {
	mu          sync.Mutex
	clock       Clock
	entropy     [10]byte
	lastMillis  int64
	initialized bool
}

func NewDeterministicULIDGenerator(clock Clock, seed uint64) *DeterministicULIDGenerator {
	var entropy [10]byte
	binary.BigEndian.PutUint64(entropy[2:], seed)
	return NewDeterministicULIDGeneratorWithEntropy(clock, entropy)
}

func NewDeterministicULIDGeneratorWithEntropy(clock Clock, entropy [10]byte) *DeterministicULIDGenerator {
	if clock == nil {
		clock = RealClock{}
	}
	return &DeterministicULIDGenerator{clock: clock, entropy: entropy}
}

func (g *DeterministicULIDGenerator) NewULID() (ULID, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var result ULID
	nowMillis := g.clock.Now().UnixMilli()
	if nowMillis < 0 {
		return result, fmt.Errorf("%w: timestamp is before the Unix epoch", ErrInvalidULID)
	}
	if nowMillis > int64(1<<48-1) {
		return result, fmt.Errorf("%w: timestamp exceeds 48 bits", ErrInvalidULID)
	}
	if !g.initialized || nowMillis > g.lastMillis {
		g.lastMillis = nowMillis
		g.initialized = true
	} else if err := incrementEntropy(&g.entropy); err != nil {
		return result, err
	}
	milliseconds := uint64(g.lastMillis)
	result[0] = byte(milliseconds >> 40)
	result[1] = byte(milliseconds >> 32)
	result[2] = byte(milliseconds >> 24)
	result[3] = byte(milliseconds >> 16)
	result[4] = byte(milliseconds >> 8)
	result[5] = byte(milliseconds)
	copy(result[6:], g.entropy[:])
	return result, nil
}

// NewULIDString is a convenience for APIs whose idempotency key is a string.
func (g *DeterministicULIDGenerator) NewULIDString() (string, error) {
	value, err := g.NewULID()
	if err != nil {
		return "", err
	}
	return value.String(), nil
}

func (g *DeterministicULIDGenerator) Entropy() [10]byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.entropy
}

func incrementEntropy(entropy *[10]byte) error {
	allMaximum := true
	for _, value := range entropy {
		if value != 0xff {
			allMaximum = false
			break
		}
	}
	if allMaximum {
		return ErrULIDEntropyExhausted
	}
	for i := len(entropy) - 1; i >= 0; i-- {
		if entropy[i] != 0xff {
			entropy[i]++
			return nil
		}
		entropy[i] = 0
	}
	return nil
}

// MustULID parses a fixture constant and panics on invalid test data.
func MustULID(value string) ULID {
	parsed, err := ParseAPI008ULID(value)
	if err != nil {
		panic(err)
	}
	return parsed
}
