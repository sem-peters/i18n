package identity

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// mustLimiter builds a limiter or fails the test.
func mustLimiter(t testing.TB, cfg LoginRateLimitConfig, now func() time.Time) *LoginRateLimiter {
	t.Helper()
	limiter, err := NewLoginRateLimiter(cfg, now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	return limiter
}

func TestTokenBucketStartsFullAndCharges(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	// 60/min = 1/second, burst 3.
	bucket := NewTokenBucket(60, 3, clock.Now)
	for i := 0; i < 3; i++ {
		if allowed, _ := bucket.Allow(); !allowed {
			t.Fatalf("request %d rejected; bucket starts full", i+1)
		}
	}
	if allowed, retry := bucket.Allow(); allowed {
		t.Error("fourth immediate request allowed; burst is 3")
	} else if retry != 1 {
		t.Errorf("Retry-After = %d, want 1 (one token missing at 1/second)", retry)
	}
}

func TestTokenBucketRefillsContinuously(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	bucket := NewTokenBucket(60, 3, clock.Now) // 1 token/second
	bucket.Allow()
	bucket.Allow()
	bucket.Allow()
	if allowed, _ := bucket.Allow(); allowed {
		t.Fatal("bucket allowed a request while empty")
	}
	// Fractional refill: half a second gives half a token — not enough.
	clock.Set(clock.Now().Add(500 * time.Millisecond))
	if allowed, _ := bucket.Allow(); allowed {
		t.Error("bucket allowed a request on a fractional token")
	}
	// A full second refills one token.
	clock.Set(clock.Now().Add(500 * time.Millisecond))
	if allowed, _ := bucket.Allow(); !allowed {
		t.Error("bucket did not refill one token after one second")
	}
}

func TestTokenBucketRetryAfterCeiling(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	// 30/min = 0.5/second, burst 1.
	bucket := NewTokenBucket(30, 1, clock.Now)
	bucket.Allow()
	// Empty: missing 1 token at 0.5/second -> ceil(1/0.5) = 2 seconds.
	if allowed, retry := bucket.Allow(); allowed || retry != 2 {
		t.Errorf("Allow = (%t, %d), want (false, 2)", allowed, retry)
	}
	// Half-refilled: missing 0.5 tokens -> ceil(0.5/0.5) = 1 second.
	clock.Set(clock.Now().Add(time.Second))
	if allowed, retry := bucket.Allow(); allowed || retry != 1 {
		t.Errorf("Allow = (%t, %d), want (false, 1)", allowed, retry)
	}
}

func TestTokenBucketCapsAtBurst(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	bucket := NewTokenBucket(60, 2, clock.Now)
	clock.Set(clock.Now().Add(time.Hour))
	// After a long idle the bucket holds exactly the burst, not more.
	if allowed, _ := bucket.Allow(); !allowed {
		t.Error("first request after idle rejected")
	}
	if allowed, _ := bucket.Allow(); !allowed {
		t.Error("second request after idle rejected")
	}
	if allowed, _ := bucket.Allow(); allowed {
		t.Error("bucket held more than the burst after idle")
	}
}

func TestLoginRateLimiterPerIP(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, LoginRateLimitConfig{
		PerIPPerMinute:      60, // 1/second
		PerIPBurst:          2,
		PerAccountPerMinute: 60,
		PerAccountBurst:     100,
	}, clock.Now)
	if allowed, _ := limiter.AllowIP("203.0.113.1"); !allowed {
		t.Fatal("first request rejected")
	}
	if allowed, _ := limiter.AllowIP("203.0.113.1"); !allowed {
		t.Fatal("second request rejected")
	}
	if allowed, retry := limiter.AllowIP("203.0.113.1"); allowed || retry < 1 {
		t.Errorf("third request = (%t, %d), want rejected with Retry-After", allowed, retry)
	}
	// A different IP has an independent bucket.
	if allowed, _ := limiter.AllowIP("203.0.113.2"); !allowed {
		t.Error("different IP shared the bucket")
	}
}

func TestLoginRateLimiterPerAccount(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, LoginRateLimitConfig{
		PerIPPerMinute:      6000,
		PerIPBurst:          100,
		PerAccountPerMinute: 60, // 1/second
		PerAccountBurst:     2,
	}, clock.Now)
	for i := 0; i < 2; i++ {
		if allowed, _ := limiter.AllowAccount("user@example.test"); !allowed {
			t.Fatalf("request %d rejected", i+1)
		}
	}
	if allowed, retry := limiter.AllowAccount("user@example.test"); allowed || retry < 1 {
		t.Errorf("third account request = (%t, %d), want rejected with Retry-After", allowed, retry)
	}
	// A different account has an independent bucket.
	if allowed, _ := limiter.AllowAccount("other@example.test"); !allowed {
		t.Error("different account shared the bucket")
	}
}

func TestLoginRateLimiterCombinedtakesMaxRetryAfter(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, LoginRateLimitConfig{
		PerIPPerMinute:      60, // 1/second
		PerIPBurst:          1,
		PerAccountPerMinute: 30, // 0.5/second
		PerAccountBurst:     1,
	}, clock.Now)
	// Drain both buckets.
	if allowed, _ := limiter.Allow("203.0.113.1", "user@example.test"); !allowed {
		t.Fatal("first combined request rejected")
	}
	// Both buckets are empty: IP needs 1s, account needs 2s; the response
	// carries the maximum.
	allowed, retry := limiter.Allow("203.0.113.1", "user@example.test")
	if allowed {
		t.Fatal("second combined request allowed")
	}
	if retry != 2 {
		t.Errorf("Retry-After = %d, want max(1, 2) = 2", retry)
	}
}

func TestLoginRateLimiterEvictsIdleBuckets(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, LoginRateLimitConfig{
		PerIPPerMinute:      60,
		PerIPBurst:          1,
		PerAccountPerMinute: 60,
		PerAccountBurst:     1,
	}, clock.Now)
	if allowed, _ := limiter.AllowIP("203.0.113.1"); !allowed {
		t.Fatal("first request rejected")
	}
	if allowed, _ := limiter.AllowIP("203.0.113.1"); allowed {
		t.Fatal("empty bucket allowed a request")
	}
	// Idle past the eviction horizon (2x the refill time): the bucket is
	// evicted and the next request starts from a full bucket again.
	clock.Set(clock.Now().Add(10 * time.Second))
	if allowed, _ := limiter.AllowIP("203.0.113.1"); !allowed {
		t.Error("request after idle eviction rejected; bucket should be full again")
	}
	if len(limiter.ip) != 1 {
		t.Errorf("tracked IP buckets = %d, want 1 after eviction", len(limiter.ip))
	}
}

func TestDefaultLoginRateLimitConfigMatchesContract(t *testing.T) {
	t.Parallel()
	cfg := DefaultLoginRateLimitConfig()
	// docs/contract/defaults-v1.json rateLimits.loginPerIp/loginPerAccount.
	if cfg.PerIPPerMinute != 30 || cfg.PerIPBurst != 10 {
		t.Errorf("per-IP = %d/%d, want 30/min burst 10", cfg.PerIPPerMinute, cfg.PerIPBurst)
	}
	if cfg.PerAccountPerMinute != 10 || cfg.PerAccountBurst != 5 {
		t.Errorf("per-account = %d/%d, want 10/min burst 5", cfg.PerAccountPerMinute, cfg.PerAccountBurst)
	}
	if !cfg.valid() {
		t.Error("default login rate-limit config is invalid")
	}
}

func TestNewLoginRateLimiterRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	cases := map[string]LoginRateLimitConfig{
		"zero":              {},
		"negative per-IP":   {PerIPPerMinute: -1, PerIPBurst: 1, PerAccountPerMinute: 1, PerAccountBurst: 1},
		"zero IP burst":     {PerIPPerMinute: 1, PerIPBurst: 0, PerAccountPerMinute: 1, PerAccountBurst: 1},
		"zero account rate": {PerIPPerMinute: 1, PerIPBurst: 1, PerAccountPerMinute: 0, PerAccountBurst: 1},
	}
	for name, cfg := range cases {
		if limiter, err := NewLoginRateLimiter(cfg, nil); err == nil {
			t.Errorf("%s: NewLoginRateLimiter succeeded with %+v, want error (limiter %v)", name, cfg, limiter)
		}
	}
}

func TestLoginRateLimiterSweepIsAmortized(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, LoginRateLimitConfig{
		PerIPPerMinute:      60,
		PerIPBurst:          1,
		PerAccountPerMinute: 60,
		PerAccountBurst:     1,
	}, clock.Now)
	// First Allow runs a sweep (the initial lastSweep is the zero-ish
	// construction time and the clock has not advanced, so force one).
	clock.Set(clock.Now().Add(limiter.sweepEvery))
	if allowed, _ := limiter.AllowIP("203.0.113.1"); !allowed {
		t.Fatal("first request rejected")
	}
	sweptAt := limiter.lastSweep
	// A second Allow inside the same sweepEvery window must NOT sweep.
	clock.Set(clock.Now().Add(limiter.sweepEvery / 2))
	if allowed, _ := limiter.AllowIP("203.0.113.2"); !allowed {
		t.Fatal("second request rejected")
	}
	if !limiter.lastSweep.Equal(sweptAt) {
		t.Error("sweep ran twice within one sweepEvery window; eviction is not amortized")
	}
	// Once sweepEvery has elapsed, the next Allow sweeps again.
	clock.Set(clock.Now().Add(limiter.sweepEvery))
	if allowed, _ := limiter.AllowIP("203.0.113.3"); !allowed {
		t.Fatal("third request rejected")
	}
	if !limiter.lastSweep.After(sweptAt) {
		t.Error("no sweep ran after sweepEvery elapsed")
	}
}

func TestLoginRateLimiterCardinalityCap(t *testing.T) {
	t.Parallel()
	clock := newManualClock()
	limiter := mustLimiter(t, DefaultLoginRateLimitConfig(), clock.Now)
	// Insert at the cap with distinct keys; the map must never exceed it.
	// The clock stays frozen so no idle sweep interferes.
	for i := 0; i < maxBucketEntries; i++ {
		limiter.AllowIP("198.51.100." + strconv.Itoa(i))
	}
	if len(limiter.ip) != maxBucketEntries {
		t.Fatalf("tracked IP buckets = %d, want cap %d", len(limiter.ip), maxBucketEntries)
	}
	// One more distinct key forces an eviction; the cap still holds and
	// exactly one of the original keys was dropped.
	limiter.AllowIP("203.0.113.99")
	if len(limiter.ip) != maxBucketEntries {
		t.Errorf("tracked IP buckets = %d after overflow, want cap %d", len(limiter.ip), maxBucketEntries)
	}
	if _, ok := limiter.ip["203.0.113.99"]; !ok {
		t.Error("new key was not inserted under saturation")
	}
	remaining := 0
	for key := range limiter.ip {
		if strings.HasPrefix(key, "198.51.100.") {
			remaining++
		}
	}
	if remaining != maxBucketEntries-1 {
		t.Errorf("original keys remaining = %d, want %d (exactly one evicted)", remaining, maxBucketEntries-1)
	}
}

func TestAccountKeyBoundsSize(t *testing.T) {
	t.Parallel()
	short := "user@example.test"
	if got := accountKey(short); got != short {
		t.Errorf("accountKey(short) = %q, want unchanged", got)
	}
	long := strings.Repeat("a", maxAccountKeyBytes+1) + "@example.test"
	got := accountKey(long)
	if len(got) > maxAccountKeyBytes {
		t.Errorf("accountKey(long) length = %d, want <= %d", len(got), maxAccountKeyBytes)
	}
	if got == long {
		t.Error("accountKey(long) returned the raw oversized key")
	}
	// Hashing is deterministic: the same account maps to the same bucket.
	if accountKey(long) != got {
		t.Error("accountKey is not deterministic")
	}
}

// BenchmarkLoginRateLimiterAtCap measures insertion cost while the bucket map
// is at its cardinality cap (ADR-0026 D3). Every measured Allow inserts a new
// key, so each one performs an eviction; the eviction is O(1) (single random
// entry), so ns/op stays flat instead of scaling with the 100k-entry map.
// Run: go test ./internal/identity/ -run XXX -bench AtCap -benchtime 10000x
func BenchmarkLoginRateLimiterAtCap(b *testing.B) {
	clock := newManualClock()
	limiter := mustLimiter(b, DefaultLoginRateLimitConfig(), clock.Now)
	for i := 0; i < maxBucketEntries; i++ {
		limiter.AllowIP("198.51.100." + strconv.Itoa(i))
	}
	if len(limiter.ip) != maxBucketEntries {
		b.Fatalf("setup: tracked IPs = %d, want cap %d", len(limiter.ip), maxBucketEntries)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		limiter.AllowIP("203.0.113." + strconv.Itoa(i))
	}
}
