package identity

import "fmt"

// DefaultMaxConcurrentDerivations bounds the number of Argon2id derivations
// that may run concurrently in one process. Every derivation allocates
// HashParams.MemoryKiB (64 MiB at the ADR-0018 production parameters), so
// unbounded concurrency is a memory-exhaustion denial-of-service vector: 128
// concurrent logins would otherwise allocate 8 GiB. The default of 4 keeps the
// worst case at 256 MiB on the 2-vCPU/4-GiB reference node while still
// allowing parallel logins. Dummy derivations for unknown accounts run at
// full price and are bounded by the same limiter.
const DefaultMaxConcurrentDerivations = 4

// DerivationLimiter is a counting semaphore bounding concurrent password
// derivations. Acquisition is non-blocking: when every slot is held the
// caller fails fast with ErrDerivationSaturated instead of queueing unbounded
// work (and unbounded memory) behind the limiter.
//
// The zero value is not usable; construct one with NewDerivationLimiter.
type DerivationLimiter struct {
	sem chan struct{}
}

// NewDerivationLimiter builds a limiter holding at most maxConcurrent
// derivation slots. maxConcurrent must be at least 1.
func NewDerivationLimiter(maxConcurrent int) (*DerivationLimiter, error) {
	if maxConcurrent < 1 {
		return nil, fmt.Errorf("identity: derivation limit must be at least 1; got %d", maxConcurrent)
	}
	return &DerivationLimiter{sem: make(chan struct{}, maxConcurrent)}, nil
}

// TryAcquire takes one derivation slot without blocking. It reports whether a
// slot was acquired; when false the caller must fail fast rather than derive.
func (l *DerivationLimiter) TryAcquire() bool {
	select {
	case l.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release returns one derivation slot. It must be called exactly once after a
// successful TryAcquire.
func (l *DerivationLimiter) Release() {
	<-l.sem
}

// MaxConcurrent returns the configured slot count.
func (l *DerivationLimiter) MaxConcurrent() int {
	return cap(l.sem)
}
