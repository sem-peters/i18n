package harness

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestProviderRetryDefaultsAndCeiling_TR_007(t *testing.T) {
	policy := testutil.DefaultRetryPolicy()
	if policy.MaxAttempts != 4 || policy.InitialBackoff != 250*time.Millisecond || policy.MaxBackoff != 4*time.Second || policy.BackoffMultiplier != 2 || policy.RetryAfterMax != 60*time.Second || policy.AttemptTimeout != 15*time.Second || policy.OverallTimeout != 60*time.Second {
		t.Fatalf("provider defaults drifted: %+v", policy)
	}
	clock := testutil.NewManualClock(time.Unix(1000, 0))
	policy.Jitter = func(int, time.Duration) time.Duration { return 0 }
	providerErr := &testutil.ProviderError{Kind: testutil.ProviderServerError, StatusCode: 503}
	var calls atomic.Int32
	err := testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
		calls.Add(1)
		return providerErr
	})
	var exhausted *testutil.RetryExhaustedError
	if !errors.As(err, &exhausted) || exhausted.Attempts != 4 || calls.Load() != 4 || !errors.Is(err, providerErr) {
		t.Fatalf("three-retry ceiling = %#v, calls %d", err, calls.Load())
	}
}

func TestProviderRetryFullJitterCeilings_TR_007(t *testing.T) {
	clock := testutil.NewManualClock(time.Unix(1000, 0))
	policy := testutil.DefaultRetryPolicy()
	type jitterEvent struct {
		index   int
		ceiling time.Duration
		delay   time.Duration
	}
	events := make(chan jitterEvent, 2)
	policy.Jitter = func(index int, ceiling time.Duration) time.Duration {
		delay := ceiling / 2
		events <- jitterEvent{index: index, ceiling: ceiling, delay: delay}
		return delay
	}
	providerErr := &testutil.ProviderError{Kind: testutil.ProviderNetworkError}
	var calls atomic.Int32
	result := make(chan error, 1)
	go func() {
		result <- testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
			if calls.Add(1) < 3 {
				return providerErr
			}
			return nil
		})
	}()
	for index, wantCeiling := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond} {
		var event jitterEvent
		select {
		case event = <-events:
		case <-time.After(2 * time.Second):
			t.Fatal("provider jitter was not reached")
		}
		if event.index != index || event.ceiling != wantCeiling {
			t.Fatalf("jitter event = %+v, want index %d ceiling %s", event, index, wantCeiling)
		}
		waitSleepers(t, clock, 1)
		clock.Advance(event.delay - time.Millisecond)
		if got := calls.Load(); got != int32(index+1) {
			t.Fatalf("call %d started before full-jitter delay elapsed", got)
		}
		clock.Advance(time.Millisecond)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("provider retry: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("provider retry did not finish")
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("provider calls = %d, want 3", got)
	}

	jitter := testutil.SeededFullJitter(99)
	seen := make(map[time.Duration]bool)
	for i := 0; i < 100; i++ {
		value := jitter(i, 250*time.Millisecond)
		if value < 0 || value > 250*time.Millisecond {
			t.Fatalf("full jitter %s outside bounds", value)
		}
		seen[value] = true
	}
	if len(seen) < 2 {
		t.Fatal("seeded full jitter did not vary")
	}
}

func TestProviderRetryAfterLaterOfAndLimits_TR_007(t *testing.T) {
	t.Run("server_delay_wins", func(t *testing.T) {
		start := time.Unix(1000, 0)
		clock := testutil.NewManualClock(start)
		policy := testutil.DefaultRetryPolicy()
		jitterCalled := notifyProviderJitter(&policy, 100*time.Millisecond)
		var calls atomic.Int32
		result := make(chan error, 1)
		go func() {
			result <- testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
				if calls.Add(1) == 1 {
					return &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDelay: 250 * time.Millisecond, HasRetryAfter: true}
				}
				return nil
			})
		}()
		waitProviderJitter(t, jitterCalled)
		waitSleepers(t, clock, 1)
		clock.Advance(249 * time.Millisecond)
		if calls.Load() != 1 {
			t.Fatal("Retry-After later-of rule fired early")
		}
		clock.Advance(time.Millisecond)
		if err := <-result; err != nil || calls.Load() != 2 {
			t.Fatalf("Retry-After retry = %v, calls %d", err, calls.Load())
		}
	})

	t.Run("jitter_wins", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		policy := testutil.DefaultRetryPolicy()
		jitterCalled := notifyProviderJitter(&policy, 500*time.Millisecond)
		var calls atomic.Int32
		result := make(chan error, 1)
		go func() {
			result <- testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
				if calls.Add(1) == 1 {
					return &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDelay: 100 * time.Millisecond, HasRetryAfter: true}
				}
				return nil
			})
		}()
		waitProviderJitter(t, jitterCalled)
		waitSleepers(t, clock, 1)
		clock.Advance(499 * time.Millisecond)
		if calls.Load() != 1 {
			t.Fatal("jittered later-of delay fired early")
		}
		clock.Advance(time.Millisecond)
		if err := <-result; err != nil || calls.Load() != 2 {
			t.Fatalf("jitter later-of retry = %v, calls %d", err, calls.Load())
		}
	})

	t.Run("http_date", func(t *testing.T) {
		start := time.Unix(1000, 0)
		clock := testutil.NewManualClock(start)
		policy := testutil.DefaultRetryPolicy()
		jitterCalled := notifyProviderJitter(&policy, 100*time.Millisecond)
		var calls atomic.Int32
		result := make(chan error, 1)
		go func() {
			result <- testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
				if calls.Add(1) == 1 {
					return &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDate: start.Add(300 * time.Millisecond), HasRetryAfterDate: true}
				}
				return nil
			})
		}()
		waitProviderJitter(t, jitterCalled)
		waitSleepers(t, clock, 1)
		clock.Advance(299 * time.Millisecond)
		if calls.Load() != 1 {
			t.Fatal("HTTP-date Retry-After fired early")
		}
		clock.Advance(time.Millisecond)
		if err := <-result; err != nil || calls.Load() != 2 {
			t.Fatalf("HTTP-date retry = %v, calls %d", err, calls.Load())
		}
	})

	t.Run("above_retry_after_max_is_final", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		policy := testutil.DefaultRetryPolicy()
		policy.RetryAfterMax = time.Second
		policy.Jitter = func(int, time.Duration) time.Duration { return 0 }
		var calls atomic.Int32
		err := testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
			calls.Add(1)
			return &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDelay: 2 * time.Second, HasRetryAfter: true}
		})
		var tooLarge *testutil.RetryAfterTooLargeError
		if !errors.As(err, &tooLarge) || calls.Load() != 1 {
			t.Fatalf("oversized Retry-After = %#v, calls %d", err, calls.Load())
		}
	})

	t.Run("overall_deadline_rejects_long_server_delay", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		policy := testutil.DefaultRetryPolicy()
		policy.OverallTimeout = 500 * time.Millisecond
		policy.Jitter = func(int, time.Duration) time.Duration { return 0 }
		var calls atomic.Int32
		err := testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
			calls.Add(1)
			return &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDelay: 600 * time.Millisecond, HasRetryAfter: true}
		})
		var deadline *testutil.RetryDeadlineError
		if !errors.As(err, &deadline) || deadline.Scope != testutil.RetryOverallDeadline || calls.Load() != 1 {
			t.Fatalf("overall Retry-After deadline = %#v, calls %d", err, calls.Load())
		}
	})
}

func notifyProviderJitter(policy *testutil.RetryPolicy, delay time.Duration) <-chan struct{} {
	called := make(chan struct{}, 1)
	policy.Jitter = func(int, time.Duration) time.Duration {
		called <- struct{}{}
		return delay
	}
	return called
}

func waitProviderJitter(t *testing.T, called <-chan struct{}) {
	t.Helper()
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("provider jitter was not reached")
	}
}

func TestProviderAttemptDeadlineAndPermanentError_TR_007(t *testing.T) {
	t.Run("attempt_deadline", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		policy := testutil.DefaultRetryPolicy()
		policy.AttemptTimeout = 100 * time.Millisecond
		policy.OverallTimeout = time.Second
		result := make(chan error, 1)
		go func() {
			result <- testutil.DoWithRetry(context.Background(), clock, policy, func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			})
		}()
		waitSleepers(t, clock, 1)
		clock.Advance(100 * time.Millisecond)
		select {
		case err := <-result:
			var deadline *testutil.RetryDeadlineError
			if !errors.As(err, &deadline) || deadline.Scope != testutil.RetryAttemptDeadline || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("attempt deadline = %#v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("attempt deadline did not fire")
		}
	})

	t.Run("permanent_error_is_not_retried", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		policy := testutil.DefaultRetryPolicy()
		policy.Jitter = func(int, time.Duration) time.Duration { return 0 }
		permanent := &testutil.ProviderError{Kind: testutil.ProviderPermanent, StatusCode: 400}
		var calls atomic.Int32
		err := testutil.DoWithRetry(context.Background(), clock, policy, func(context.Context) error {
			calls.Add(1)
			return permanent
		})
		if !errors.Is(err, permanent) || calls.Load() != 1 {
			t.Fatalf("permanent provider error = %v, calls %d", err, calls.Load())
		}
	})
}
