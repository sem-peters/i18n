package harness

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestLowLevelBackoffDeterministicRetry_FixtureOnly(t *testing.T) {
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	provider := testutil.NewFakeGoogleProvider()
	provider.SetClock(clock)
	attempts := make(chan int, 3)
	provider.SetHandler(func(_ context.Context, request testutil.TranslationRequest, attempt int) (testutil.TranslationResponse, error) {
		attempts <- attempt
		switch attempt {
		case 0:
			return testutil.TranslationResponse{}, &testutil.ProviderError{Kind: testutil.ProviderNetworkError, Message: "temporary network failure"}
		case 1:
			return testutil.TranslationResponse{}, &testutil.ProviderError{Kind: testutil.ProviderRateLimit, StatusCode: 429, RetryAfterDelay: 250 * time.Millisecond, HasRetryAfter: true}
		default:
			return testutil.TranslationResponse{Translations: []string{"translated"}}, nil
		}
	})
	policy := testutil.BackoffPolicy{MaxAttempts: 3, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, BackoffMultiplier: 2}
	result := make(chan error, 1)
	go func() {
		result <- testutil.DoWithLowLevelRetry(context.Background(), clock, policy, func(ctx context.Context) error {
			response, err := provider.Translate(ctx, testutil.TranslationRequest{SourceLocale: "en", TargetLocale: "fr", Texts: []string{"hello"}})
			if err != nil {
				return err
			}
			return testutil.ValidateTranslationResponse(testutil.TranslationRequest{Texts: []string{"hello"}}, response)
		})
	}()

	waitAttempt(t, attempts, 0)
	waitSleepers(t, clock, 1)
	clock.Advance(99 * time.Millisecond)
	assertNoAttempt(t, attempts)
	clock.Advance(time.Millisecond)
	waitAttempt(t, attempts, 1)
	waitSleepers(t, clock, 1)
	// This explicitly low-level fixture retains replacement semantics. The
	// normative provider later-of rule is tested separately under TR-007.
	clock.Advance(249 * time.Millisecond)
	assertNoAttempt(t, attempts)
	clock.Advance(time.Millisecond)
	waitAttempt(t, attempts, 2)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("retry returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not finish")
	}
	if got := provider.CallCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3", got)
	}
}

func TestLowLevelBackoffPermanentErrorAndCeiling_FixtureOnly(t *testing.T) {
	clock := testutil.NewManualClock(time.Unix(100, 0))
	permanent := &testutil.ProviderError{Kind: testutil.ProviderPermanent, StatusCode: 400}
	calls := 0
	err := testutil.DoWithLowLevelRetry(context.Background(), clock, testutil.BackoffPolicy{MaxAttempts: 4, InitialBackoff: time.Millisecond}, func(context.Context) error {
		calls++
		return permanent
	})
	if !errors.Is(err, permanent) || calls != 1 {
		t.Fatalf("permanent error = %v, calls = %d; want one call", err, calls)
	}

	alwaysFails := &testutil.ProviderError{Kind: testutil.ProviderServerError, StatusCode: 503}
	calls = 0
	result := make(chan error, 1)
	go func() {
		result <- testutil.DoWithLowLevelRetry(context.Background(), clock, testutil.BackoffPolicy{MaxAttempts: 2, InitialBackoff: time.Second, MaxBackoff: time.Second}, func(context.Context) error {
			calls++
			return alwaysFails
		})
	}()
	waitSleepers(t, clock, 1)
	clock.Advance(time.Second)
	select {
	case err := <-result:
		var exhausted *testutil.RetryExhaustedError
		if !errors.As(err, &exhausted) || exhausted.Attempts != 2 || !errors.Is(err, alwaysFails) {
			t.Fatalf("retry ceiling error = %#v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retry ceiling did not finish")
	}
	if calls != 2 {
		t.Fatalf("retry ceiling calls = %d, want 2", calls)
	}
}

func waitAttempt(t *testing.T, attempts <-chan int, want int) {
	t.Helper()
	select {
	case got := <-attempts:
		if got != want {
			t.Fatalf("attempt = %d, want %d", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for attempt %d", want)
	}
}

func assertNoAttempt(t *testing.T, attempts <-chan int) {
	t.Helper()
	select {
	case got := <-attempts:
		t.Fatalf("unexpected attempt %d before clock advanced", got)
	default:
	}
}

func waitSleepers(t *testing.T, clock *testutil.ManualClock, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clock.WaitForSleepers(ctx, count); err != nil {
		t.Fatalf("wait for %d sleepers: %v", count, err)
	}
}
