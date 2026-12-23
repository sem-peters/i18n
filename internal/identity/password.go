package identity

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Password length bounds from ADR-0018 section 4: 12-1024 bytes of exact
// UTF-8 with no trimming or normalization.
const (
	MinPasswordBytes = 12
	MaxPasswordBytes = 1024
)

// pepperDomain separates the password-hash pepper from every other key use
// (session, audit, backup, and API-key keys are separate by ADR-0018
// section 4).
const pepperDomain = "i18n/local-password-v1\x00"

// argon2idVersion is the Argon2 version 1.3 (0x13) required by ADR-0018
// section 4.
const argon2idVersion = 0x13

// Parsed-parameter ceilings defend verification against a corrupted or
// hostile PHC string: the database is trusted, but a parameter field must
// never be able to allocate unbounded memory or run unbounded iterations.
// The ceilings sit just above the ADR-0018 production parameters (64 MiB,
// 3 iterations, parallelism 2, 16-byte salt, 32-byte key) so a future
// ADR-approved parameter bump still verifies while hostile values fail.
const (
	maxParsedMemoryKiB   = 262144 // 256 MiB (4x production)
	maxParsedIterations  = 10     // production is 3
	maxParsedParallelism = 8      // production is 2
	maxParsedSaltBytes   = 32     // production is 16
	maxParsedKeyBytes    = 64     // production is 32
)

// DeriveFunc is one Argon2id key derivation. It matches argon2.IDKey's
// shape; the parameter names avoid shadowing the time package. Tests inject
// a counting or recording function through WithDeriveFunc.
type DeriveFunc func(password, salt []byte, iterations, memoryKiB uint32, parallelism uint8, keyBytes uint32) []byte

// defaultDeriveFunc is the production Argon2id derivation.
func defaultDeriveFunc(password, salt []byte, iterations, memoryKiB uint32, parallelism uint8, keyBytes uint32) []byte {
	return argon2.IDKey(password, salt, iterations, memoryKiB, parallelism, keyBytes)
}

// HashParams selects the Argon2id parameters for newly created hashes.
// Verification always uses the parameters encoded in the stored PHC string,
// so a future parameter change (which requires a new ADR and login
// benchmarking per ADR-0018 section 4) does not invalidate existing hashes.
type HashParams struct {
	MemoryKiB   uint32
	Iterations  uint32
	Parallelism uint8
	SaltBytes   int
	KeyBytes    int
}

// DefaultHashParams returns the ADR-0018 section 4 parameters: 64 MiB memory,
// 3 iterations, parallelism 2, 16-byte salt, 32-byte derived key.
func DefaultHashParams() HashParams {
	return HashParams{
		MemoryKiB:   65536,
		Iterations:  3,
		Parallelism: 2,
		SaltBytes:   16,
		KeyBytes:    32,
	}
}

// valid reports whether the parameters are within accepted bounds.
func (p HashParams) valid() bool {
	return p.MemoryKiB >= 8 && p.MemoryKiB <= maxParsedMemoryKiB &&
		p.Iterations >= 1 && p.Iterations <= maxParsedIterations &&
		p.Parallelism >= 1 && p.Parallelism <= maxParsedParallelism &&
		p.SaltBytes >= 8 && p.SaltBytes <= maxParsedSaltBytes &&
		p.KeyBytes >= 16 && p.KeyBytes <= maxParsedKeyBytes
}

// Hasher hashes and verifies local passwords with Argon2id and a keyed
// pepper. The pepper key is constructor-injected, is separate from session,
// audit, backup, and API-key keys (ADR-0018 section 4), and is never stored
// in the database: only the versioned PHC string is persisted.
//
// Every derivation — real or dummy — runs under a DerivationLimiter so
// concurrent logins cannot exhaust memory (Perf: each derivation allocates
// params.MemoryKiB). When every slot is held, Hash, Verify, and VerifyDummy
// fail fast with ErrDerivationSaturated.
//
// The zero value is not usable; construct one with NewHasher.
type Hasher struct {
	params  HashParams
	pepper  []byte
	dummy   string
	kdf     DeriveFunc
	limiter *DerivationLimiter
}

// HasherOption customizes a Hasher.
type HasherOption func(*Hasher)

// WithDeriveFunc overrides the key-derivation function (tests inject a
// counting or recording KDF to prove derivation counts structurally instead
// of asserting wall-clock timing).
func WithDeriveFunc(fn DeriveFunc) HasherOption {
	return func(h *Hasher) {
		if fn != nil {
			h.kdf = fn
		}
	}
}

// WithDerivationLimiter overrides the concurrency limiter (tests and
// deployments sizing the bound to available memory).
func WithDerivationLimiter(limiter *DerivationLimiter) HasherOption {
	return func(h *Hasher) {
		if limiter != nil {
			h.limiter = limiter
		}
	}
}

// NewHasher builds a Hasher for params and pepperKey. The pepper key must be
// at least 32 bytes of independent key material. NewHasher precomputes a
// dummy hash so VerifyDummy can equalize login timing for unknown accounts
// without a per-call hash computation.
func NewHasher(params HashParams, pepperKey []byte, options ...HasherOption) (*Hasher, error) {
	if !params.valid() {
		return nil, fmt.Errorf("identity: invalid Argon2id parameters %+v", params)
	}
	if len(pepperKey) < 32 {
		return nil, fmt.Errorf("identity: pepper key must be at least 32 bytes; got %d", len(pepperKey))
	}
	limiter, err := NewDerivationLimiter(DefaultMaxConcurrentDerivations)
	if err != nil {
		return nil, err
	}
	h := &Hasher{
		params:  params,
		pepper:  append([]byte(nil), pepperKey...),
		kdf:     defaultDeriveFunc,
		limiter: limiter,
	}
	for _, option := range options {
		option(h)
	}
	dummy, err := h.Hash("dummy-password-for-timing-equalization")
	if err != nil {
		return nil, fmt.Errorf("identity: precompute dummy hash: %w", err)
	}
	h.dummy = dummy
	return h, nil
}

// Params returns the parameters used for newly created hashes.
func (h *Hasher) Params() HashParams { return h.params }

// Limiter returns the derivation concurrency limiter.
func (h *Hasher) Limiter() *DerivationLimiter { return h.limiter }

// peppered applies the keyed pepper: HMAC-SHA256 over a domain-separated
// password. Argon2id then runs over the fixed-size MAC output, so password
// length never reaches the KDF directly.
func (h *Hasher) peppered(password string) []byte {
	mac := hmac.New(sha256.New, h.pepper)
	mac.Write([]byte(pepperDomain))
	mac.Write([]byte(password))
	return mac.Sum(nil)
}

// derive runs one key derivation under the concurrency limiter. When every
// slot is held it fails fast with ErrDerivationSaturated instead of
// allocating another memory block.
func (h *Hasher) derive(peppered, salt []byte, params HashParams) ([]byte, error) {
	if !h.limiter.TryAcquire() {
		return nil, ErrDerivationSaturated
	}
	defer h.limiter.Release()
	return h.kdf(peppered, salt, params.Iterations, params.MemoryKiB, params.Parallelism, uint32(params.KeyBytes)), nil
}

// ValidPasswordLength reports whether password is within the ADR-0018
// bounds: 12-1024 bytes of exact UTF-8, no trimming or normalization.
func ValidPasswordLength(password string) bool {
	return len(password) >= MinPasswordBytes && len(password) <= MaxPasswordBytes
}

// Hash derives a new versioned PHC string for password with a fresh random
// salt. The password length bounds are enforced here; login verification of
// out-of-bounds passwords fails closed through Verify.
func (h *Hasher) Hash(password string) (string, error) {
	if !ValidPasswordLength(password) {
		return "", fmt.Errorf("%w: got %d bytes, want %d-%d", ErrInvalidPassword, len(password), MinPasswordBytes, MaxPasswordBytes)
	}
	salt := make([]byte, h.params.SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("identity: generate salt: %w", err)
	}
	key, err := h.derive(h.peppered(password), salt, h.params)
	if err != nil {
		return "", err
	}
	return encodePHC(h.params, salt, key), nil
}

// Verify reports whether password matches the stored PHC string. The
// comparison is constant-time. Verification uses the parameters encoded in
// the PHC string so older hashes remain valid after a parameter change.
//
// Exactly one derivation runs on every non-saturated path — a malformed PHC
// string runs the dummy derivation, and the password length check happens
// after the real derivation — so neither malformed storage nor password
// length becomes a timing oracle. The peppered input is a fixed-size HMAC
// output, so the derivation cost is independent of the password length.
//
// The returned error is ErrDerivationSaturated when every derivation slot is
// held; infrastructure callers must not collapse that into a credential
// failure.
func (h *Hasher) Verify(phc, password string) (bool, error) {
	params, salt, expected, err := parsePHC(phc)
	if err != nil {
		if derr := h.deriveDummy(password); derr != nil {
			return false, derr
		}
		return false, nil
	}
	actual, err := h.derive(h.peppered(password), salt, params)
	if err != nil {
		return false, err
	}
	if !ValidPasswordLength(password) {
		return false, nil
	}
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

// deriveDummy runs one Argon2id derivation with the dummy hash's parameters
// and discards the result. Login calls it for unknown accounts so account
// enumeration cannot rely on response timing (ADR-0018 section 4). It does
// not recurse through Verify: the derivation runs directly under the same
// concurrency limiter.
func (h *Hasher) deriveDummy(password string) error {
	params, salt, _, err := parsePHC(h.dummy)
	if err != nil {
		// The dummy is self-produced by NewHasher, so a parse failure here
		// is a programming error, not a runtime condition. Fail loudly
		// rather than silently skipping the derivation, which would open a
		// timing oracle on the unknown-account path (round-2 F9).
		panic(fmt.Sprintf("identity: dummy PHC string is unparsable: %v", err))
	}
	_, err = h.derive(h.peppered(password), salt, params)
	return err
}

// VerifyDummy runs one dummy derivation and discards the result. It returns
// ErrDerivationSaturated when every derivation slot is held.
func (h *Hasher) VerifyDummy(password string) error {
	return h.deriveDummy(password)
}

// encodePHC renders the versioned PHC string
// "$argon2id$v=19$m=...,t=...,p=...$<salt>$<key>" with unpadded base64
// fields.
func encodePHC(params HashParams, salt, key []byte) string {
	var builder strings.Builder
	builder.WriteString("$argon2id$v=")
	builder.WriteString(strconv.Itoa(argon2idVersion))
	builder.WriteString("$m=")
	builder.WriteString(strconv.FormatUint(uint64(params.MemoryKiB), 10))
	builder.WriteString(",t=")
	builder.WriteString(strconv.FormatUint(uint64(params.Iterations), 10))
	builder.WriteString(",p=")
	builder.WriteString(strconv.FormatUint(uint64(params.Parallelism), 10))
	builder.WriteByte('$')
	builder.WriteString(base64.RawStdEncoding.EncodeToString(salt))
	builder.WriteByte('$')
	builder.WriteString(base64.RawStdEncoding.EncodeToString(key))
	return builder.String()
}

// parsePHC parses and validates a PHC string produced by encodePHC. The
// parameters are bounds-checked before any derivation can use them.
func parsePHC(phc string) (params HashParams, salt, key []byte, err error) {
	if !strings.HasPrefix(phc, "$argon2id$") {
		return params, nil, nil, fmt.Errorf("identity: unsupported PHC algorithm")
	}
	parts := strings.Split(phc, "$")
	// "$argon2id$v=19$m=..$salt$key" splits into ["", "argon2id", "v=19",
	// "m=..", "salt", "key"].
	if len(parts) != 6 {
		return params, nil, nil, fmt.Errorf("identity: malformed PHC string")
	}
	if !strings.HasPrefix(parts[2], "v=") {
		return params, nil, nil, fmt.Errorf("identity: malformed PHC version")
	}
	version, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || version != argon2idVersion {
		return params, nil, nil, fmt.Errorf("identity: unsupported PHC version")
	}
	paramParts := strings.Split(parts[3], ",")
	if len(paramParts) != 3 {
		return params, nil, nil, fmt.Errorf("identity: malformed PHC parameters")
	}
	values := make(map[string]uint64, 3)
	for _, part := range paramParts {
		name, value, found := strings.Cut(part, "=")
		if !found {
			return params, nil, nil, fmt.Errorf("identity: malformed PHC parameter %q", part)
		}
		parsed, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return params, nil, nil, fmt.Errorf("identity: malformed PHC parameter %q", part)
		}
		values[name] = parsed
	}
	memory, okMemory := values["m"]
	iterations, okIterations := values["t"]
	parallelism, okParallelism := values["p"]
	if !okMemory || !okIterations || !okParallelism {
		return params, nil, nil, fmt.Errorf("identity: incomplete PHC parameters")
	}
	// Bounds are checked on the parsed integers before any narrowing
	// conversion so an out-of-range field can never wrap into an accepted
	// value.
	if memory > maxParsedMemoryKiB || iterations > maxParsedIterations ||
		parallelism > maxParsedParallelism || parallelism > 255 {
		return params, nil, nil, fmt.Errorf("identity: PHC parameters out of bounds")
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return params, nil, nil, fmt.Errorf("identity: malformed PHC salt: %w", err)
	}
	key, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return params, nil, nil, fmt.Errorf("identity: malformed PHC key: %w", err)
	}
	params = HashParams{
		MemoryKiB:   uint32(memory),
		Iterations:  uint32(iterations),
		Parallelism: uint8(parallelism),
		SaltBytes:   len(salt),
		KeyBytes:    len(key),
	}
	if !params.valid() {
		return params, nil, nil, fmt.Errorf("identity: PHC parameters out of bounds")
	}
	return params, salt, key, nil
}
