// Package overload implements the configurable bulk overload controls of
// implementation plan P3-008 (requirements SEC-004, PERF-002): bounded
// concurrency semaphores and per-subject token-bucket rate limiters that the
// HTTP layer uses to shed load before it reaches the storage layer.
//
// # Scope
//
// SEC-004 requires "separate limits for expensive exports/writes/jobs" and
// "429 or 503 with Retry-After where appropriate", with defaults that still
// permit PERF-002's sustained mixed load. This package owns ONLY the
// in-process enforcement primitives — the counting semaphore that bounds
// concurrent expensive operations and the token bucket that bounds per-subject
// request rates — so the HTTP handlers (internal/api/translationapi) and the
// composition root (cmd/server) share one audited implementation instead of
// each growing their own.
//
// The package is standard-library only (ADR-0002). All exported types are
// safe for concurrent use.
//
// # Semaphore
//
// Semaphore is a counting semaphore with a fixed capacity. Acquire takes one
// slot, returning false when the semaphore is saturated so the caller can
// answer 503 overloaded with Retry-After instead of queueing unboundedly.
// Release returns the slot. The zero value is NOT usable; construct one with
// NewSemaphore.
//
// # TokenBucket
//
// TokenBucket is a per-subject rate limiter using the classic
// token-bucket algorithm: tokens accrue at a fixed rate up to a burst
// ceiling, and each Allow call consumes one token. When no token is
// available the call is denied so the caller can answer 429 rate_limited
// with Retry-After. A BucketManager keeps one bucket per subject key,
// lazily created, with idle buckets reaped to bound memory.
//
// # Capacity ceiling (P3-008 round-2 accepted tradeoff)
//
// BucketManager is designed for up to ~10k tracked subjects with <400ns/call
// overhead. The idle-reap scan is amortized to once per 256 Allow calls, so
// the amortized per-call cost is O(N/256) where N is the number of tracked
// subjects — NOT O(1). At 100k+ tracked subjects (requiring ~167 distinct
// authenticated subjects/second sustained for 10 minutes — an extreme edge
// case for a self-hosted single-node tool), per-call cost rises to ~3.4µs.
// This is an accepted tradeoff for the amortized reaping design: the subject
// space is operator-bounded (authenticated user/API-key IDs), not
// attacker-mintable, and a time-wheel/heap redesign adds complexity
// disproportionate to the residual risk. Operators expecting >10k distinct
// subjects should raise the idle timeout or accept the overhead.
package overload

import (
	"sync"
	"time"
)

// Semaphore is a counting semaphore bounding concurrent expensive operations
// (P3-008, SEC-004). A saturated semaphore sheds load immediately (Acquire
// returns false) rather than queueing, so a flood of expensive requests
// answers 503 overloaded instead of exhausting memory or database
// connections while waiting.
type Semaphore struct {
	slots chan struct{}
}

// NewSemaphore returns a Semaphore with the given positive capacity. A
// non-positive capacity is a programmer error and panics, matching the
// make(chan) behavior the implementation delegates to.
func NewSemaphore(capacity int) *Semaphore {
	if capacity <= 0 {
		panic("overload: NewSemaphore requires a positive capacity")
	}
	return &Semaphore{slots: make(chan struct{}, capacity)}
}

// Acquire takes one slot, returning false when the semaphore is saturated.
// It never blocks: load shedding must be immediate so the caller can answer
// 503 with Retry-After without holding a connection open while waiting.
func (s *Semaphore) Acquire() bool {
	select {
	case s.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release returns one slot. It must be called exactly once for every
// successful Acquire. An unbalanced Release (more Releases than Acquires)
// blocks forever on the channel receive — a goroutine leak, not a panic —
// so callers must pair every successful Acquire with exactly one Release
// (typically via defer).
func (s *Semaphore) Release() {
	<-s.slots
}

// Available returns the number of currently free slots.
func (s *Semaphore) Available() int {
	return cap(s.slots) - len(s.slots)
}

// Capacity returns the semaphore's total capacity.
func (s *Semaphore) Capacity() int {
	return cap(s.slots)
}

// TokenBucket is one subject's rate limiter (P3-008, SEC-004). Tokens accrue
// at perSecond tokens per second up to burst tokens; each Allow consumes one
// token and reports whether the request may proceed. The zero value is NOT
// usable; construct one with NewTokenBucket.
type TokenBucket struct {
	mu         sync.Mutex
	perSecond  float64
	burst      float64
	tokens     float64
	lastRefill time.Time
	now        func() time.Time
}

// NewTokenBucket returns a TokenBucket that accrues perSecond tokens per
// second up to burst tokens, starting full. perSecond and burst must be
// positive; a non-positive value panics (programmer error). The now function
// overrides the time source (tests); nil uses time.Now.
func NewTokenBucket(perSecond, burst int, now func() time.Time) *TokenBucket {
	if perSecond <= 0 || burst <= 0 {
		panic("overload: NewTokenBucket requires positive perSecond and burst")
	}
	if now == nil {
		now = time.Now
	}
	return &TokenBucket{
		perSecond:  float64(perSecond),
		burst:      float64(burst),
		tokens:     float64(burst),
		lastRefill: now(),
		now:        now,
	}
}

// Allow consumes one token if available and reports whether the request may
// proceed. When no token is available the request is denied so the caller
// can answer 429 rate_limited with Retry-After.
func (b *TokenBucket) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * b.perSecond
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.lastRefill = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// Available returns the current number of tokens (for tests and diagnostics).
func (b *TokenBucket) Available() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	tokens := b.tokens + elapsed*b.perSecond
	if tokens > b.burst {
		tokens = b.burst
	}
	return tokens
}

// bucketEntry is one subject's bucket plus its last-access time for idle
// reaping.
type bucketEntry struct {
	bucket     *TokenBucket
	lastAccess time.Time
}

// bucketManagerReapInterval is the number of Allow calls between idle-reap
// scans (P3-008 round-1 PERF MAJOR: the original code scanned the entire
// buckets map on EVERY call when len > 64, holding the global mutex — an
// O(n) per-call cost that became an O(n²) CPU-amplification DoS vector under
// a distinct-subject flood: 10,000 subjects measured 600-1000× slower than
// the no-scan baseline, and 100k subjects took 32s CPU vs ~15ms). Amortizing
// the scan to once per reapInterval calls reduces the amortized per-call cost
// to O(n/reapInterval) — a 256× improvement — while still bounding memory
// growth from idle subjects.
const bucketManagerReapInterval = 256

// bucketManagerReapMinEntries is the minimum map size before a reap scan
// runs. Below this threshold the scan cost is negligible and skipping it
// keeps the common case (a small stable subject set) at pure O(1) per call —
// no scan ever runs, so there is no amortized cost to pay.
const bucketManagerReapMinEntries = 64

// BucketManager keeps one TokenBucket per subject key, lazily created on
// first use. Idle buckets — those not accessed within the manager's idle
// timeout — are reaped amortized every bucketManagerReapInterval Allow
// calls (when the map exceeds bucketManagerReapMinEntries entries) so a
// flood of distinct subjects cannot grow memory without bound, without
// turning the reaping scan itself into a CPU-amplification vector. The
// amortized per-call cost is O(N/bucketManagerReapInterval) where N is the
// number of tracked subjects — see the package-level capacity-ceiling
// documentation. The zero value is NOT usable; construct one with
// NewBucketManager.
type BucketManager struct {
	mu             sync.Mutex
	perSecond      int
	burst          int
	idleTimeout    time.Duration
	now            func() time.Time
	buckets        map[string]*bucketEntry
	callsSinceReap int
}

// NewBucketManager returns a BucketManager whose buckets accrue perSecond
// tokens per second up to burst tokens. Idle buckets (not accessed within
// idleTimeout) are reaped amortized every bucketManagerReapInterval Allow
// calls; a non-positive idleTimeout disables reaping. perSecond and burst
// must be positive. The now function overrides the time source (tests); nil
// uses time.Now.
func NewBucketManager(perSecond, burst int, idleTimeout time.Duration, now func() time.Time) *BucketManager {
	if perSecond <= 0 || burst <= 0 {
		panic("overload: NewBucketManager requires positive perSecond and burst")
	}
	if now == nil {
		now = time.Now
	}
	return &BucketManager{
		perSecond:   perSecond,
		burst:       burst,
		idleTimeout: idleTimeout,
		now:         now,
		buckets:     make(map[string]*bucketEntry),
	}
}

// Allow reports whether the subject identified by key may proceed, consuming
// one token from its bucket. A subject's first call creates its bucket
// (starting full, so the burst is available immediately).
//
// P3-008 round-1 PERF MAJOR fix: the idle-reap scan is amortized to once per
// bucketManagerReapInterval calls (and only when the map exceeds
// bucketManagerReapMinEntries entries). The amortized per-call cost is
// O(N/bucketManagerReapInterval) where N is the number of tracked subjects —
// NOT O(1). At the design target of ~10k tracked subjects this is <400ns/call;
// at 100k+ subjects it rises to ~3.4µs/call (P3-008 round-2 accepted capacity
// ceiling — see the package-level documentation). The common case (map at or
// below bucketManagerReapMinEntries entries) never scans and is pure O(1).
func (m *BucketManager) Allow(key string) bool {
	m.mu.Lock()
	now := m.now()
	entry, ok := m.buckets[key]
	if !ok {
		entry = &bucketEntry{
			bucket:     NewTokenBucket(m.perSecond, m.burst, m.now),
			lastAccess: now,
		}
		m.buckets[key] = entry
	}
	entry.lastAccess = now
	// Amortized idle reaping: scan at most once per bucketManagerReapInterval
	// calls, and only when the map has grown past bucketManagerReapMinEntries.
	// The amortized per-call scan cost is O(N/bucketManagerReapInterval)
	// where N is the tracked subject count — NOT O(1). See the method-level
	// and package-level documentation for the accepted capacity ceiling.
	m.callsSinceReap++
	if m.idleTimeout > 0 && m.callsSinceReap >= bucketManagerReapInterval && len(m.buckets) > bucketManagerReapMinEntries {
		m.callsSinceReap = 0
		for k, e := range m.buckets {
			if now.Sub(e.lastAccess) > m.idleTimeout {
				delete(m.buckets, k)
			}
		}
	}
	m.mu.Unlock()
	return entry.bucket.Allow()
}

// Subjects returns the number of currently tracked subject buckets (for tests
// and diagnostics).
func (m *BucketManager) Subjects() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buckets)
}
