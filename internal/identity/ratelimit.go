package identity

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// TokenBucket is an ADR-0012 token bucket: it starts full, refills
// continuously at the configured rate, holds fractional tokens, and charges
// one token per request. When a bucket lacks tokens the caller returns 429
// rate_limited with Retry-After = max(1, ceil(missingTokens /
// refillRatePerSecond)).
//
// The zero value is not usable; construct one with NewTokenBucket.
type TokenBucket struct {
	mu            sync.Mutex
	ratePerSecond float64
	burst         float64
	tokens        float64
	last          time.Time
	now           func() time.Time
}

// NewTokenBucket builds a bucket that refills at perMinute requests per
// minute and holds at most burst tokens. now supplies the clock (tests inject
// a manual clock).
func NewTokenBucket(perMinute, burst int, now func() time.Time) *TokenBucket {
	if now == nil {
		now = realClock
	}
	rate := float64(perMinute) / 60.0
	return &TokenBucket{
		ratePerSecond: rate,
		burst:         float64(burst),
		tokens:        float64(burst),
		last:          now(),
		now:           now,
	}
}

// Allow charges one token. It reports whether the request is allowed and,
// when it is not, the Retry-After seconds: max(1, ceil(missingTokens /
// refillRatePerSecond)) per ADR-0012.
func (b *TokenBucket) Allow() (allowed bool, retryAfterSeconds int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = math.Min(b.burst, b.tokens+elapsed.Seconds()*b.ratePerSecond)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	missing := 1 - b.tokens
	retry := int(math.Ceil(missing / b.ratePerSecond))
	if retry < 1 {
		retry = 1
	}
	return false, retry
}

// LoginRateLimitConfig holds the login throttle buckets (ADR-0012, P1-001
// configuration): per-IP and per-account limits.
type LoginRateLimitConfig struct {
	PerIPPerMinute      int
	PerIPBurst          int
	PerAccountPerMinute int
	PerAccountBurst     int
}

// DefaultLoginRateLimitConfig returns the documented defaults: 30/min per IP
// (burst 10) and 10/min per account (burst 5).
// DefaultOIDCStartPerIPPerMinute and DefaultOIDCStartPerIPBurst are the
// contract defaults for the OIDC start route's dedicated per-IP bucket
// (docs/contract/defaults-v1.json rateLimits.oidcStartPerIp). Starting a flow
// is cheaper than a password verification, so the bucket is more generous
// than the login bucket and tracked separately from it; the OIDC callback
// charges the shared login per-IP bucket instead.
const (
	DefaultOIDCStartPerIPPerMinute = 60
	DefaultOIDCStartPerIPBurst     = 20
)

// NewIPRateLimiter builds a limiter that is only ever charged through
// AllowIP: endpoints that throttle by client IP alone (the OIDC start route)
// construct one with the contract's oidcStartPerIp values. The account
// buckets are inert — AllowAccount and Allow must not be called on the
// returned limiter — and mirror the per-IP values only to satisfy
// NewLoginRateLimiter's all-positive validation.
func NewIPRateLimiter(perIPPerMinute, perIPBurst int, now func() time.Time) (*LoginRateLimiter, error) {
	if perIPPerMinute <= 0 || perIPBurst <= 0 {
		return nil, fmt.Errorf("identity: invalid per-IP rate-limit config %d per minute, burst %d", perIPPerMinute, perIPBurst)
	}
	return NewLoginRateLimiter(LoginRateLimitConfig{
		PerIPPerMinute:      perIPPerMinute,
		PerIPBurst:          perIPBurst,
		PerAccountPerMinute: perIPPerMinute,
		PerAccountBurst:     perIPBurst,
	}, now)
}

func DefaultLoginRateLimitConfig() LoginRateLimitConfig {
	return LoginRateLimitConfig{
		PerIPPerMinute:      30,
		PerIPBurst:          10,
		PerAccountPerMinute: 10,
		PerAccountBurst:     5,
	}
}

// valid reports whether every bucket setting is positive.
func (c LoginRateLimitConfig) valid() bool {
	return c.PerIPPerMinute > 0 && c.PerIPBurst > 0 && c.PerAccountPerMinute > 0 && c.PerAccountBurst > 0
}

// bucketEntry pairs a bucket with its last-use time for idle eviction.
type bucketEntry struct {
	bucket *TokenBucket
	last   time.Time
}

// F9 bounds on the limiter's memory and sweep cost:
//
//   - maxBucketEntries caps each bucket map. At the cap, inserting a new key
//     evicts one arbitrary existing entry in O(1) — Go map iteration begins
//     at a random bucket, so taking the first entry encountered is a random
//     eviction (ADR-0026 D3). An evicted client simply gets a fresh bucket
//     on its next request; the cap is a memory-safety bound, and random
//     eviction keeps the endpoint available under spray attacks instead of
//     failing closed on every new client.
//   - maxAccountKeyBytes bounds a stored account key; longer account
//     identifiers are stored as their SHA-256 hash (hashToken form), so an
//     oversized email cannot bloat every entry.
//   - Eviction of idle buckets is amortized: a full sweep runs at most once
//     per sweepEvery, not on every Allow, so the global mutex never holds an
//     O(n) scan on the hot path.
const (
	maxBucketEntries   = 100_000
	maxAccountKeyBytes = 254
)

// LoginRateLimiter throttles login attempts with independent per-IP and
// per-account token buckets. A request must pass every applicable bucket
// (ADR-0012). Buckets idle long enough to have refilled completely are
// evicted by a periodic sweep, which bounds memory without changing
// behavior: an evicted bucket would have been full anyway.
//
// The zero value is not usable; construct one with NewLoginRateLimiter.
type LoginRateLimiter struct {
	mu         sync.Mutex
	now        func() time.Time
	perIP      LoginRateLimitConfig
	ip         map[string]*bucketEntry
	account    map[string]*bucketEntry
	idleFor    time.Duration
	sweepEvery time.Duration
	lastSweep  time.Time
}

// NewLoginRateLimiter builds the limiter for cfg, validating the
// configuration first. now supplies the clock (tests inject a manual clock).
func NewLoginRateLimiter(cfg LoginRateLimitConfig, now func() time.Time) (*LoginRateLimiter, error) {
	if !cfg.valid() {
		return nil, fmt.Errorf("identity: invalid login rate-limit config %+v", cfg)
	}
	if now == nil {
		now = realClock
	}
	// A bucket refills from empty to full in burst/rate; evicting entries
	// idle for twice that long is behavior-preserving.
	ipRefill := time.Duration(float64(cfg.PerIPBurst) / (float64(cfg.PerIPPerMinute) / 60.0) * float64(time.Second))
	accountRefill := time.Duration(float64(cfg.PerAccountBurst) / (float64(cfg.PerAccountPerMinute) / 60.0) * float64(time.Second))
	idleFor := 2 * ipRefill
	if 2*accountRefill > idleFor {
		idleFor = 2 * accountRefill
	}
	sweepEvery := idleFor / 2
	if sweepEvery <= 0 {
		sweepEvery = time.Second
	}
	return &LoginRateLimiter{
		now:        now,
		perIP:      cfg,
		ip:         make(map[string]*bucketEntry),
		account:    make(map[string]*bucketEntry),
		idleFor:    idleFor,
		sweepEvery: sweepEvery,
		lastSweep:  now(),
	}, nil
}

// AllowIP checks and charges only the per-IP bucket for one login attempt.
// The HTTP layer calls it before parsing the body so endpoint load is
// throttled even for malformed requests.
func (l *LoginRateLimiter) AllowIP(ip string) (allowed bool, retryAfterSeconds int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.maybeSweepLocked(now)
	return l.bucketLocked(l.ip, ip, l.perIP.PerIPPerMinute, l.perIP.PerIPBurst, now).Allow()
}

// AllowAccount checks and charges only the per-account bucket for one login
// attempt. The HTTP layer calls it once the email is known.
func (l *LoginRateLimiter) AllowAccount(account string) (allowed bool, retryAfterSeconds int) {
	if account == "" {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.maybeSweepLocked(now)
	return l.bucketLocked(l.account, accountKey(account), l.perIP.PerAccountPerMinute, l.perIP.PerAccountBurst, now).Allow()
}

// Allow checks and charges the per-IP and per-account buckets for one login
// attempt. It reports whether the attempt is allowed and, when it is not,
// the largest Retry-After across the limiting buckets.
func (l *LoginRateLimiter) Allow(ip, account string) (allowed bool, retryAfterSeconds int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.maybeSweepLocked(now)

	allowed = true
	ipAllowed, ipRetry := l.bucketLocked(l.ip, ip, l.perIP.PerIPPerMinute, l.perIP.PerIPBurst, now).Allow()
	if !ipAllowed {
		allowed = false
		retryAfterSeconds = ipRetry
	}
	if account != "" {
		accountAllowed, accountRetry := l.bucketLocked(l.account, accountKey(account), l.perIP.PerAccountPerMinute, l.perIP.PerAccountBurst, now).Allow()
		if !accountAllowed {
			allowed = false
			if accountRetry > retryAfterSeconds {
				retryAfterSeconds = accountRetry
			}
		}
	}
	return allowed, retryAfterSeconds
}

// accountKey bounds the stored per-account key size (F9): identifiers longer
// than maxAccountKeyBytes are stored as their SHA-256 hash instead of the
// raw value.
func accountKey(account string) string {
	if len(account) <= maxAccountKeyBytes {
		return account
	}
	return hashToken(account)
}

// bucketLocked returns the bucket for key, creating it full on first use.
// The caller holds l.mu. Bucket.Allow takes the bucket's own lock, so the
// per-bucket charge is atomic even though the map lock is held. At the
// cardinality cap a single arbitrary entry is evicted in O(1) (ADR-0026 D3);
// idle eviction is left to the amortized sweep in maybeSweepLocked.
func (l *LoginRateLimiter) bucketLocked(buckets map[string]*bucketEntry, key string, perMinute, burst int, now time.Time) *TokenBucket {
	entry, ok := buckets[key]
	if !ok {
		if len(buckets) >= maxBucketEntries {
			evictOneLocked(buckets)
		}
		entry = &bucketEntry{bucket: NewTokenBucket(perMinute, burst, l.now), last: now}
		buckets[key] = entry
	}
	entry.last = now
	return entry.bucket
}

// maybeSweepLocked runs the idle eviction sweep at most once per sweepEvery
// (F9): the O(n) scan is amortized instead of paid on every Allow. The
// caller holds l.mu.
func (l *LoginRateLimiter) maybeSweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < l.sweepEvery {
		return
	}
	l.lastSweep = now
	l.evictLocked(l.ip, now)
	l.evictLocked(l.account, now)
}

// evictLocked removes buckets idle long enough to have refilled completely.
// It runs only from the amortized sweep. The caller holds l.mu.
func (l *LoginRateLimiter) evictLocked(buckets map[string]*bucketEntry, now time.Time) {
	for key, entry := range buckets {
		if now.Sub(entry.last) > l.idleFor {
			delete(buckets, key)
		}
	}
}

// evictOneLocked removes one arbitrary entry in O(1) average time: Go map
// iteration starts at a random bucket, so the first entry encountered is a
// random choice. Used at the cardinality cap so insertion never degenerates
// into an O(n) scan under the global mutex (ADR-0026 D3).
func evictOneLocked(buckets map[string]*bucketEntry) {
	for key := range buckets {
		delete(buckets, key)
		return
	}
}
