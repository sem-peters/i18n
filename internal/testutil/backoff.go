package testutil

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"
)

// BackoffPolicy is an explicitly low-level fixture for reconnects and algorithm
// tests. It is NOT the ADR-0012 provider retry contract: it has no provider
// attempt/overall deadlines, no full-jitter default, and its Retry-After
// behavior is intentionally simple. Use RetryPolicy and DoWithRetry for provider
// acceptance behavior.
type BackoffPolicy struct {
	MaxAttempts       int
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	BackoffMultiplier float64
	DisableBackoff    bool
	Jitter            func(attempt int, delay time.Duration) time.Duration
	Classify          RetryClassifier
}

// DoWithLowLevelRetry preserves the original small backoff fixture for tests
// that explicitly name it. New provider tests must use DoWithRetry instead.
func DoWithLowLevelRetry(ctx context.Context, clock Clock, policy BackoffPolicy, operation func(context.Context) error) error {
	if operation == nil {
		return fmt.Errorf("retry operation is nil")
	}
	if clock == nil {
		clock = RealClock{}
	}
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = 3 // fixture default, not a provider contract default
	}
	if policy.MaxAttempts < 0 {
		return fmt.Errorf("retry MaxAttempts must not be negative")
	}
	if policy.InitialBackoff < 0 || policy.MaxBackoff < 0 {
		return fmt.Errorf("retry backoff durations must not be negative")
	}
	if policy.DisableBackoff {
		policy.InitialBackoff = 0
		policy.MaxBackoff = 0
	} else {
		if policy.InitialBackoff == 0 {
			policy.InitialBackoff = 100 * time.Millisecond // fixture default
		}
		if policy.MaxBackoff == 0 {
			policy.MaxBackoff = 2 * time.Second // fixture default
		}
	}
	if policy.BackoffMultiplier == 0 {
		policy.BackoffMultiplier = 2
	}
	if policy.BackoffMultiplier < 0 {
		return fmt.Errorf("retry BackoffMultiplier must not be negative")
	}
	classify := policy.Classify
	if classify == nil {
		classify = ClassifyRetryError
	}
	backoff := policy.InitialBackoff
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = operation(ctx)
		if lastErr == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt == policy.MaxAttempts {
			break
		}
		classification := classify(lastErr)
		if !classification.Retry {
			return lastErr
		}
		var delay time.Duration
		serverDelay := false
		if classification.DelaySet {
			delay = classification.Delay
			serverDelay = true
		} else if retryAfter, ok := retryAfterDelay(lastErr, clock.Now()); ok {
			delay = retryAfter
			serverDelay = true
		} else {
			delay = cappedBackoff(backoff, policy.MaxBackoff)
		}
		if policy.Jitter != nil {
			delay = policy.Jitter(attempt, delay)
		}
		if delay < 0 {
			delay = 0
		}
		if !serverDelay {
			delay = cappedBackoff(delay, policy.MaxBackoff)
		}
		if err := clock.Sleep(ctx, delay); err != nil {
			return err
		}
		backoff = nextBackoff(backoff, policy.BackoffMultiplier, policy.MaxBackoff)
	}
	return &RetryExhaustedError{Attempts: policy.MaxAttempts, Err: lastErr}
}

// SeededJitter is the low-level ratio-jitter fixture, not provider full jitter.
func SeededJitter(seed int64, ratio float64) func(int, time.Duration) time.Duration {
	if ratio < 0 {
		ratio = 0
	}
	random := rand.New(rand.NewSource(seed))
	var mu sync.Mutex
	return func(_ int, delay time.Duration) time.Duration {
		mu.Lock()
		factor := 1 - ratio + random.Float64()*(2*ratio)
		mu.Unlock()
		jittered := time.Duration(float64(delay) * factor)
		if jittered < 0 {
			return 0
		}
		return jittered
	}
}
