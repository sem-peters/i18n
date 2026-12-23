package testutil

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sync"
	"time"
)

const (
	DefaultRetryMaxRetries        = 3
	DefaultRetryMaxAttempts       = DefaultRetryMaxRetries + 1
	DefaultRetryInitialBackoff    = 250 * time.Millisecond
	DefaultRetryMaxBackoff        = 4 * time.Second
	DefaultRetryBackoffMultiplier = 2.0
	DefaultRetryAfterMax          = 60 * time.Second
	DefaultRetryAttemptTimeout    = 15 * time.Second
	DefaultRetryOverallTimeout    = 60 * time.Second
)

// RetryClassification tells the retry loop whether an error is retryable and,
// optionally, supplies a server-requested delay. Provider retries always take
// the later of this delay and the full-jitter backoff.
type RetryClassification struct {
	Retry    bool
	Delay    time.Duration
	DelaySet bool
}

type RetryClassifier func(error) RetryClassification

// RetryPolicy is the ADR-0012 provider retry contract. MaxAttempts includes
// the initial call; the default is four attempts (three retries). Jitter is
// full jitter in [0, ceiling] when nil. A custom Jitter is an injection point
// for deterministic contract tests and is clamped to the same interval.
type RetryPolicy struct {
	MaxAttempts       int
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	BackoffMultiplier float64
	RetryAfterMax     time.Duration
	AttemptTimeout    time.Duration
	OverallTimeout    time.Duration
	Jitter            func(retryIndex int, ceiling time.Duration) time.Duration
	Classify          RetryClassifier
}

func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:       DefaultRetryMaxAttempts,
		InitialBackoff:    DefaultRetryInitialBackoff,
		MaxBackoff:        DefaultRetryMaxBackoff,
		BackoffMultiplier: DefaultRetryBackoffMultiplier,
		RetryAfterMax:     DefaultRetryAfterMax,
		AttemptTimeout:    DefaultRetryAttemptTimeout,
		OverallTimeout:    DefaultRetryOverallTimeout,
	}
}

type RetryExhaustedError struct {
	Attempts int
	Err      error
}

func (e *RetryExhaustedError) Error() string {
	return fmt.Sprintf("retry exhausted after %d attempts: %v", e.Attempts, e.Err)
}
func (e *RetryExhaustedError) Unwrap() error { return e.Err }

type RetryDeadlineScope string

const (
	RetryAttemptDeadline RetryDeadlineScope = "attempt"
	RetryOverallDeadline RetryDeadlineScope = "overall"
)

// RetryDeadlineError is a final 15-second attempt or 60-second overall
// deadline failure. It always matches context.DeadlineExceeded through errors.Is.
type RetryDeadlineError struct {
	Scope   RetryDeadlineScope
	Attempt int
	Err     error
}

func (e *RetryDeadlineError) Error() string {
	return fmt.Sprintf("provider %s deadline exceeded on attempt %d: %v", e.Scope, e.Attempt, e.Err)
}
func (e *RetryDeadlineError) Unwrap() error { return e.Err }
func (e *RetryDeadlineError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// RetryAfterTooLargeError is a final failure, not a sleep-and-retry directive.
type RetryAfterTooLargeError struct {
	Requested time.Duration
	Maximum   time.Duration
	Err       error
}

func (e *RetryAfterTooLargeError) Error() string {
	return fmt.Sprintf("Retry-After %s exceeds maximum %s: %v", e.Requested, e.Maximum, e.Err)
}
func (e *RetryAfterTooLargeError) Unwrap() error { return e.Err }

// RetryAfterProvider supplies relative Retry-After seconds.
type RetryAfterProvider interface {
	RetryAfter() (delay time.Duration, ok bool)
}

// RetryAfterHTTPDateProvider supplies an HTTP-date Retry-After value.
type RetryAfterHTTPDateProvider interface {
	RetryAfterHTTPDate() (date time.Time, ok bool)
}

type HTTPStatusCoder interface {
	HTTPStatusCode() int
}

// DoWithRetry implements the normative provider retry policy, including full
// jitter, later-of Retry-After, and logical attempt/overall deadlines. The
// operation must honor its context; a late result after a deadline is ignored.
func DoWithRetry(ctx context.Context, clock Clock, policy RetryPolicy, operation func(context.Context) error) error {
	if operation == nil {
		return fmt.Errorf("retry operation is nil")
	}
	if clock == nil {
		clock = RealClock{}
	}
	policy = normalizeProviderRetryPolicy(policy)
	if policy.MaxAttempts < 1 {
		return fmt.Errorf("retry MaxAttempts must be positive")
	}
	if policy.InitialBackoff < 0 || policy.MaxBackoff < 0 || policy.RetryAfterMax < 0 || policy.AttemptTimeout <= 0 || policy.OverallTimeout <= 0 {
		return fmt.Errorf("invalid provider retry durations")
	}
	if policy.BackoffMultiplier < 0 {
		return fmt.Errorf("retry BackoffMultiplier must not be negative")
	}
	classify := policy.Classify
	if classify == nil {
		classify = ClassifyRetryError
	}

	started := clock.Now()
	overallDeadline := started.Add(policy.OverallTimeout)
	backoff := policy.InitialBackoff
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		now := clock.Now()
		if !now.Before(overallDeadline) {
			return &RetryDeadlineError{Scope: RetryOverallDeadline, Attempt: attempt, Err: context.DeadlineExceeded}
		}
		attemptDeadline := now.Add(policy.AttemptTimeout)
		deadlineScope := RetryAttemptDeadline
		if overallDeadline.Before(attemptDeadline) {
			attemptDeadline = overallDeadline
			deadlineScope = RetryOverallDeadline
		}
		attemptErr, completed := runProviderAttempt(ctx, clock, operation, now, attemptDeadline)
		if !completed {
			cause := attemptErr
			if cause == nil {
				cause = context.DeadlineExceeded
			} else {
				cause = errors.Join(context.DeadlineExceeded, cause)
			}
			return &RetryDeadlineError{Scope: deadlineScope, Attempt: attempt, Err: cause}
		}
		if attemptErr == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = attemptErr
		if attempt == policy.MaxAttempts {
			break
		}
		classification := classify(attemptErr)
		if !classification.Retry {
			return attemptErr
		}

		ceiling := cappedBackoff(backoff, policy.MaxBackoff)
		jittered := fullJitterDuration(ceiling)
		if policy.Jitter != nil {
			jittered = policy.Jitter(attempt-1, ceiling)
		}
		jittered = clampDuration(jittered, 0, ceiling)
		now = clock.Now()
		serverDelay, hasServerDelay := retryAfterDelay(attemptErr, now)
		if !hasServerDelay && classification.DelaySet {
			serverDelay, hasServerDelay = classification.Delay, true
		}
		if hasServerDelay && serverDelay < 0 {
			return fmt.Errorf("negative Retry-After delay %s", serverDelay)
		}
		if hasServerDelay && serverDelay > policy.RetryAfterMax {
			return &RetryAfterTooLargeError{Requested: serverDelay, Maximum: policy.RetryAfterMax, Err: attemptErr}
		}
		delay := jittered
		if hasServerDelay && serverDelay > delay {
			delay = serverDelay
		}
		remaining := overallDeadline.Sub(now)
		if remaining <= 0 {
			return &RetryDeadlineError{Scope: RetryOverallDeadline, Attempt: attempt, Err: attemptErr}
		}
		if delay > remaining {
			return &RetryDeadlineError{Scope: RetryOverallDeadline, Attempt: attempt, Err: attemptErr}
		}
		if err := clock.Sleep(ctx, delay); err != nil {
			return err
		}
		backoff = nextBackoff(backoff, policy.BackoffMultiplier, policy.MaxBackoff)
	}
	return &RetryExhaustedError{Attempts: policy.MaxAttempts, Err: lastErr}
}

func normalizeProviderRetryPolicy(policy RetryPolicy) RetryPolicy {
	defaults := DefaultRetryPolicy()
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = defaults.MaxAttempts
	}
	if policy.InitialBackoff == 0 {
		policy.InitialBackoff = defaults.InitialBackoff
	}
	if policy.MaxBackoff == 0 {
		policy.MaxBackoff = defaults.MaxBackoff
	}
	if policy.BackoffMultiplier == 0 {
		policy.BackoffMultiplier = defaults.BackoffMultiplier
	}
	if policy.RetryAfterMax == 0 {
		policy.RetryAfterMax = defaults.RetryAfterMax
	}
	if policy.AttemptTimeout == 0 {
		policy.AttemptTimeout = defaults.AttemptTimeout
	}
	if policy.OverallTimeout == 0 {
		policy.OverallTimeout = defaults.OverallTimeout
	}
	return policy
}

// runProviderAttempt returns completed=false when the logical deadline wins.
// The result channel is buffered so an operation that ignores cancellation can
// finish without blocking the retry goroutine.
func runProviderAttempt(ctx context.Context, clock Clock, operation func(context.Context) error, now, deadline time.Time) (returnErr error, completed bool) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- operation(attemptCtx) }()

	timerCtx, stopTimer := context.WithCancel(context.Background())
	defer stopTimer()
	timerResult := make(chan error, 1)
	go func() { timerResult <- clock.Sleep(timerCtx, deadline.Sub(now)) }()
	timerFired := false
	defer func() {
		if !timerFired {
			stopTimer()
			timerErr := <-timerResult
			if err := unexpectedTimerStopError(timerErr); err != nil {
				returnErr = errors.Join(returnErr, err)
				completed = true
			}
		}
	}()

	select {
	case err := <-result:
		if ctx.Err() != nil {
			return ctx.Err(), true
		}
		if !clock.Now().Before(deadline) {
			return nil, false
		}
		return err, true
	case err := <-timerResult:
		timerFired = true
		cancel()
		if err != nil {
			return err, true
		}
		return nil, false
	case <-ctx.Done():
		return ctx.Err(), true
	}
}

// Retry is an alias for the normative provider retry function.
func Retry(ctx context.Context, clock Clock, policy RetryPolicy, operation func(context.Context) error) error {
	return DoWithRetry(ctx, clock, policy, operation)
}

func ClassifyRetryError(err error) RetryClassification {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return RetryClassification{}
	}
	classification := RetryClassification{}
	if delay, ok := retryAfterDelay(err, time.Now()); ok {
		classification.Delay = delay
		classification.DelaySet = true
	}
	var retryable interface{ Retryable() bool }
	if errors.As(err, &retryable) {
		classification.Retry = retryable.Retryable()
		return classification
	}
	var status HTTPStatusCoder
	if errors.As(err, &status) {
		code := status.HTTPStatusCode()
		classification.Retry = code == 429 || code >= 500
		return classification
	}
	var temporary interface{ Temporary() bool }
	if errors.As(err, &temporary) && temporary.Temporary() {
		classification.Retry = true
		return classification
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		classification.Retry = true
	}
	return classification
}

func retryAfterDelay(err error, now time.Time) (time.Duration, bool) {
	var delay time.Duration
	found := false
	var relative RetryAfterProvider
	if errors.As(err, &relative) {
		if value, ok := relative.RetryAfter(); ok {
			delay, found = value, true
		}
	}
	var httpDate RetryAfterHTTPDateProvider
	if errors.As(err, &httpDate) {
		if value, ok := httpDate.RetryAfterHTTPDate(); ok {
			dateDelay := value.Sub(now)
			if dateDelay < 0 {
				dateDelay = 0
			}
			if !found || dateDelay > delay {
				delay = dateDelay
			}
			found = true
		}
	}
	return delay, found
}

func fullJitterDuration(ceiling time.Duration) time.Duration {
	if ceiling <= 0 {
		return 0
	}
	if ceiling == time.Duration(1<<63-1) {
		return time.Duration(rand.Int63())
	}
	return time.Duration(rand.Int63n(int64(ceiling) + 1))
}

// SeededFullJitter supplies repeatable full-jitter values in [0, ceiling].
func SeededFullJitter(seed int64) func(int, time.Duration) time.Duration {
	random := rand.New(rand.NewSource(seed))
	var mu sync.Mutex
	return func(_ int, ceiling time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		if ceiling <= 0 {
			return 0
		}
		if ceiling == time.Duration(1<<63-1) {
			return time.Duration(random.Int63())
		}
		return time.Duration(random.Int63n(int64(ceiling) + 1))
	}
}

func clampDuration(value, minimum, maximum time.Duration) time.Duration {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func cappedBackoff(delay, maximum time.Duration) time.Duration {
	if maximum > 0 && delay > maximum {
		return maximum
	}
	return delay
}

func nextBackoff(current time.Duration, multiplier float64, maximum time.Duration) time.Duration {
	if multiplier <= 0 {
		multiplier = 1
	}
	next := time.Duration(float64(current) * multiplier)
	if next < current {
		next = maximum
	}
	return cappedBackoff(next, maximum)
}

// unexpectedTimerStopError distinguishes expected timer cancellation from a
// clock/timer implementation failure that must not be discarded during cleanup.
func unexpectedTimerStopError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
