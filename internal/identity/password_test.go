package identity

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestDefaultHashParamsMatchADR0018(t *testing.T) {
	t.Parallel()
	params := DefaultHashParams()
	// ADR-0018 section 4: memory = 65,536 KiB (64 MiB), iterations = 3,
	// parallelism = 2, salt = 16 random bytes, derived key = 32 bytes.
	if params.MemoryKiB != 65536 {
		t.Errorf("MemoryKiB = %d, want 65536 (64 MiB)", params.MemoryKiB)
	}
	if params.Iterations != 3 {
		t.Errorf("Iterations = %d, want 3", params.Iterations)
	}
	if params.Parallelism != 2 {
		t.Errorf("Parallelism = %d, want 2", params.Parallelism)
	}
	if params.SaltBytes != 16 {
		t.Errorf("SaltBytes = %d, want 16", params.SaltBytes)
	}
	if params.KeyBytes != 32 {
		t.Errorf("KeyBytes = %d, want 32", params.KeyBytes)
	}
}

func TestHashVerifyRoundTrip(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	const password = "correct-horse-42"
	phc, err := hasher.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Errorf("PHC string has unexpected prefix: %q", phc)
	}
	if !mustVerify(t, hasher, phc, password) {
		t.Error("Verify rejected the correct password")
	}
	if mustVerify(t, hasher, phc, "wrong-password-1") {
		t.Error("Verify accepted a wrong password")
	}
}

func TestHashProducesUniqueSalts(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	const password = "correct-horse-42"
	first, err := hasher.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	second, err := hasher.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if first == second {
		t.Error("two hashes of the same password are identical; salt is not random")
	}
	if !mustVerify(t, hasher, first, password) || !mustVerify(t, hasher, second, password) {
		t.Error("Verify failed for a freshly salted hash")
	}
}

func TestHashEnforcesPasswordLengthBounds(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	if _, err := hasher.Hash("short"); err == nil {
		t.Error("Hash accepted a password shorter than 12 bytes")
	}
	tooLong := strings.Repeat("a", MaxPasswordBytes+1)
	if _, err := hasher.Hash(tooLong); err == nil {
		t.Error("Hash accepted a password longer than 1024 bytes")
	}
	// Exact boundary values are accepted.
	if _, err := hasher.Hash(strings.Repeat("a", MinPasswordBytes)); err != nil {
		t.Errorf("Hash rejected a 12-byte password: %v", err)
	}
	if _, err := hasher.Hash(strings.Repeat("a", MaxPasswordBytes)); err != nil {
		t.Errorf("Hash rejected a 1024-byte password: %v", err)
	}
}

func TestHashPreservesExactUTF8NoNormalization(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	// No trimming: leading/trailing spaces are significant.
	withSpaces := "  padded-password  "
	phc, err := hasher.Hash(withSpaces)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !mustVerify(t, hasher, phc, withSpaces) {
		t.Error("Verify failed for the exact padded password")
	}
	if mustVerify(t, hasher, phc, "padded-password") {
		t.Error("Verify ignored significant whitespace (trimming detected)")
	}
	// No Unicode normalization: composed (NFC) and decomposed (NFD) forms
	// are byte-different and must verify differently. Explicit escapes keep
	// the byte sequences unambiguous.
	composed := "p\u00e4ssw\u00f6rd-12345"     // precomposed: a-umlaut=U+00E4, o-umlaut=U+00F6
	decomposed := "pa\u0308sswo\u0308rd-12345" // decomposed: a+U+0308, o+U+0308
	if composed == decomposed {
		t.Fatal("test passwords must differ")
	}
	composedPHC, err := hasher.Hash(composed)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if mustVerify(t, hasher, composedPHC, decomposed) {
		t.Error("Verify accepted a canonically equivalent but byte-different password")
	}
}

func TestVerifyUsesPHCParameters(t *testing.T) {
	t.Parallel()
	// A hash created with different parameters still verifies: verification
	// reads the parameters from the PHC string, so a future parameter change
	// does not invalidate existing hashes.
	weak, err := NewHasher(HashParams{MemoryKiB: 512, Iterations: 1, Parallelism: 1, SaltBytes: 16, KeyBytes: 32}, testPepper())
	if err != nil {
		t.Fatalf("NewHasher(weak): %v", err)
	}
	strong := newTestHasher(t)
	const password = "correct-horse-42"
	phc, err := weak.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !mustVerify(t, strong, phc, password) {
		t.Error("Verify did not honor the parameters encoded in the PHC string")
	}
}

func TestVerifyRejectsMalformedPHC(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	for _, phc := range []string{
		"",
		"not-a-phc-string",
		"$argon2i$v=19$m=1024,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=16$m=1024,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=99999999,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=1024,t=99,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=1024,t=1,p=257$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=1024,t=1,p=1$!!!invalid-base64!!!$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=1024,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA",
	} {
		if mustVerify(t, hasher, phc, "correct-horse-42") {
			t.Errorf("Verify accepted malformed PHC %q", phc)
		}
	}
}

func TestVerifyOutOfBoundsPasswordFailsClosed(t *testing.T) {
	t.Parallel()
	// Counting KDF: the length check must run AFTER the derivation, so an
	// out-of-bounds password costs exactly one derivation like any other
	// verification and cannot become a timing oracle (round-2 F8).
	kdf := &countingKDF{}
	hasher := newCountingHasher(t, kdf)
	phc, err := hasher.Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	kdf.Reset()
	if mustVerify(t, hasher, phc, "short") {
		t.Error("Verify accepted a too-short password")
	}
	if got := kdf.Count(); got != 1 {
		t.Errorf("Verify(too-short) ran %d derivations, want exactly 1 (length check must not skip the derivation)", got)
	}
	kdf.Reset()
	if mustVerify(t, hasher, phc, strings.Repeat("a", MaxPasswordBytes+1)) {
		t.Error("Verify accepted a too-long password")
	}
	if got := kdf.Count(); got != 1 {
		t.Errorf("Verify(too-long) ran %d derivations, want exactly 1", got)
	}
}

// TestDeriveDummyPanicsOnCorruptDummy proves round-2 F9: a corrupt dummy PHC
// string (a programming error — NewHasher self-produces it) panics instead of
// silently skipping the derivation and opening a timing oracle.
func TestDeriveDummyPanicsOnCorruptDummy(t *testing.T) {
	t.Parallel()
	hasher := newTestHasher(t)
	hasher.dummy = "not-a-valid-phc-string"
	defer func() {
		if r := recover(); r == nil {
			t.Error("VerifyDummy did not panic on a corrupt dummy PHC string")
		}
	}()
	_ = hasher.VerifyDummy("correct-horse-42")
}

func TestPepperKeyIsRequired(t *testing.T) {
	t.Parallel()
	if _, err := NewHasher(fastHashParams(), []byte("short")); err == nil {
		t.Error("NewHasher accepted a pepper key shorter than 32 bytes")
	}
	if _, err := NewHasher(fastHashParams(), nil); err == nil {
		t.Error("NewHasher accepted a nil pepper key")
	}
}

func TestDifferentPeppersAreIncompatible(t *testing.T) {
	t.Parallel()
	first := newTestHasher(t)
	second, err := NewHasher(fastHashParams(), []byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	const password = "correct-horse-42"
	phc, err := first.Hash(password)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if mustVerify(t, second, phc, password) {
		t.Error("Verify succeeded with a different pepper key")
	}
}

// TestVerifyDummyRunsDerivation proves STRUCTURALLY (F4) that the dummy path
// runs exactly one derivation — the same count as a real verification — via
// an injected counting KDF. The previous wall-clock timing assertion was
// flaky under CI load in both directions; derivation counts are deterministic.
func TestVerifyDummyRunsDerivation(t *testing.T) {
	t.Parallel()
	kdf := &countingKDF{}
	hasher := newCountingHasher(t, kdf)
	phc, err := hasher.Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	kdf.Reset()

	if err := hasher.VerifyDummy("correct-horse-42"); err != nil {
		t.Fatalf("VerifyDummy: %v", err)
	}
	if got := kdf.Count(); got != 1 {
		t.Errorf("VerifyDummy ran %d derivations, want exactly 1", got)
	}

	kdf.Reset()
	if !mustVerify(t, hasher, phc, "correct-horse-42") {
		t.Fatal("Verify rejected the correct password")
	}
	if got := kdf.Count(); got != 1 {
		t.Errorf("Verify ran %d derivations, want exactly 1", got)
	}

	// A malformed PHC string also runs exactly one (dummy) derivation, so
	// corrupted storage is not a timing oracle either.
	kdf.Reset()
	if mustVerify(t, hasher, "not-a-phc-string", "correct-horse-42") {
		t.Fatal("Verify accepted a malformed PHC string")
	}
	if got := kdf.Count(); got != 1 {
		t.Errorf("Verify(malformed) ran %d derivations, want exactly 1", got)
	}
}

func TestDerivationLimiterBoundsConcurrency(t *testing.T) {
	t.Parallel()
	if _, err := NewDerivationLimiter(0); err == nil {
		t.Error("NewDerivationLimiter(0) succeeded, want error")
	}
	if _, err := NewDerivationLimiter(-1); err == nil {
		t.Error("NewDerivationLimiter(-1) succeeded, want error")
	}
	limiter, err := NewDerivationLimiter(2)
	if err != nil {
		t.Fatalf("NewDerivationLimiter: %v", err)
	}
	if limiter.MaxConcurrent() != 2 {
		t.Errorf("MaxConcurrent = %d, want 2", limiter.MaxConcurrent())
	}
	if !limiter.TryAcquire() || !limiter.TryAcquire() {
		t.Fatal("first two acquisitions rejected")
	}
	if limiter.TryAcquire() {
		t.Error("third acquisition succeeded while both slots were held")
	}
	limiter.Release()
	if !limiter.TryAcquire() {
		t.Error("acquisition after Release rejected")
	}
	limiter.Release()
	limiter.Release()
}

// TestHasherFailsFastWhenSaturated proves every derivation entry point
// (Hash, Verify, VerifyDummy) returns ErrDerivationSaturated instead of
// allocating another memory block when all slots are held (F1).
func TestHasherFailsFastWhenSaturated(t *testing.T) {
	t.Parallel()
	limiter, err := NewDerivationLimiter(1)
	if err != nil {
		t.Fatalf("NewDerivationLimiter: %v", err)
	}
	hasher, err := NewHasher(fastHashParams(), testPepper(), WithDerivationLimiter(limiter))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	phc, err := hasher.Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	// Hold the only slot.
	if !limiter.TryAcquire() {
		t.Fatal("could not hold the only derivation slot")
	}
	defer limiter.Release()
	if _, err := hasher.Hash("correct-horse-42"); !errors.Is(err, ErrDerivationSaturated) {
		t.Errorf("Hash error = %v, want ErrDerivationSaturated", err)
	}
	if _, err := hasher.Verify(phc, "correct-horse-42"); !errors.Is(err, ErrDerivationSaturated) {
		t.Errorf("Verify error = %v, want ErrDerivationSaturated", err)
	}
	if err := hasher.VerifyDummy("correct-horse-42"); !errors.Is(err, ErrDerivationSaturated) {
		t.Errorf("VerifyDummy error = %v, want ErrDerivationSaturated", err)
	}
}

// TestConcurrentDerivationsNeverExceedLimit proves the semaphore bound under
// real goroutine contention (F1): five goroutines race for two slots, the
// KDF blocks until released, and the high-water mark of concurrent
// derivations must never exceed two. The three losers fail fast with
// ErrDerivationSaturated rather than queueing.
func TestConcurrentDerivationsNeverExceedLimit(t *testing.T) {
	t.Parallel()
	const maxConcurrent = 2
	limiter, err := NewDerivationLimiter(maxConcurrent)
	if err != nil {
		t.Fatalf("NewDerivationLimiter: %v", err)
	}
	// Build the hasher and the reference hash BEFORE arming the blocking
	// KDF: construction precomputes the dummy hash through the same KDF.
	kdf := &countingKDF{}
	hasher := newCountingHasher(t, kdf, WithDerivationLimiter(limiter))
	phc, err := hasher.Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	kdf.Reset()
	release := make(chan struct{})
	var entered sync.WaitGroup
	entered.Add(maxConcurrent)
	kdf.block = release
	kdf.entered = &entered

	const goroutines = 5
	results := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			_, err := hasher.Verify(phc, "correct-horse-42")
			results <- err
		}()
	}
	// Wait until both slots are occupied inside the KDF.
	waitDone := make(chan struct{})
	go func() { entered.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("derivations did not occupy both slots")
	}
	// The remaining three goroutines must already have failed fast.
	saturated := 0
	for i := 0; i < goroutines-maxConcurrent; i++ {
		select {
		case err := <-results:
			if !errors.Is(err, ErrDerivationSaturated) {
				t.Errorf("loser error = %v, want ErrDerivationSaturated", err)
			}
			saturated++
		case <-time.After(10 * time.Second):
			t.Fatal("saturated callers did not fail fast")
		}
	}
	if saturated != goroutines-maxConcurrent {
		t.Fatalf("saturated callers = %d, want %d", saturated, goroutines-maxConcurrent)
	}
	close(release)
	for i := 0; i < maxConcurrent; i++ {
		if err := <-results; err != nil {
			t.Errorf("slot holder error = %v, want nil", err)
		}
	}
	if got := kdf.MaxConcurrent(); got > maxConcurrent {
		t.Errorf("max concurrent derivations = %d, want <= %d", got, maxConcurrent)
	}
}

func TestNewULIDFormat(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	first, err := newULID(now)
	if err != nil {
		t.Fatalf("newULID: %v", err)
	}
	second, err := newULID(now)
	if err != nil {
		t.Fatalf("newULID: %v", err)
	}
	if len(first) != 26 {
		t.Errorf("ULID length = %d, want 26", len(first))
	}
	for _, char := range first {
		if !strings.ContainsRune(ulidAlphabet, char) {
			t.Errorf("ULID %q contains non-Crockford character %q", first, char)
		}
	}
	if first == second {
		t.Error("two ULIDs are identical; entropy is not random")
	}
	// The timestamp prefix encodes Unix milliseconds in the first 10 chars.
	zero, err := newULID(time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatalf("newULID: %v", err)
	}
	if !strings.HasPrefix(zero, "0000000000") {
		t.Errorf("zero-timestamp ULID = %q, want 10 leading zeros", zero)
	}
}

// TestEncodeULIDMatchesReference cross-checks the local encoder against the
// harness's independent big.Int-based ULID implementation for fixed inputs.
func TestEncodeULIDMatchesReference(t *testing.T) {
	t.Parallel()
	for _, raw := range [][16]byte{
		{}, // all zero
		{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		{0x01, 0x56, 0x3F, 0x2D, 0x38, 0x5A, 0xAB, 0xCD, 0xEF, 0x01, 0x23, 0x45, 0x67, 0x89, 0xAB, 0xCD},
	} {
		reference := testutil.ULID(raw)
		if got := encodeULID(raw); got != reference.String() {
			t.Errorf("encodeULID(%x) = %q, want %q", raw, got, reference.String())
		}
	}
}

func TestHashTokenMatchesPublishedFixtureScheme(t *testing.T) {
	t.Parallel()
	// docs/contract/fixtures/identity/csrf-cases-v1.json pins the stored hash
	// form: "sha256:" + lowercase hex of the raw value.
	if got := hashToken("session-id-A"); got != "sha256:47f8f0cfbbf87cdec77b215ff525889ea6eda8bb376b8b4a2eb0bf7edce86483" {
		t.Errorf("hashToken(session-id-A) = %q, want the published fixture hash", got)
	}
	if got := hashToken("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); got != "sha256:0f007385b6f9d4b7eeb2748605afe1a984a0a3bfa3f014d09e2a784ce9e5cd1a" {
		t.Errorf("hashToken(43xA) = %q, want the published fixture hash", got)
	}
}

func TestNewRandomTokenFormat(t *testing.T) {
	t.Parallel()
	token, err := newRandomToken()
	if err != nil {
		t.Fatalf("newRandomToken: %v", err)
	}
	// 256 bits as 43 unpadded base64url characters (csrf-token-v1 schema
	// pattern ^[A-Za-z0-9_-]{43}$).
	if len(token) != 43 {
		t.Errorf("token length = %d, want 43", len(token))
	}
	for _, char := range token {
		if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-", char) {
			t.Errorf("token contains non-base64url character %q", char)
		}
	}
	other, err := newRandomToken()
	if err != nil {
		t.Fatalf("newRandomToken: %v", err)
	}
	if token == other {
		t.Error("two random tokens are identical")
	}
}
