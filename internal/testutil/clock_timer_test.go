package testutil

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// pauseCancelErrContext lets a test pause the Sleep cancellation path after
// ctx.Done closes but before it resolves the waiter against the clock mutex.
type pauseCancelErrContext struct {
	context.Context
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *pauseCancelErrContext) Err() error {
	err := c.Context.Err()
	if err != nil && c.armed.CompareAndSwap(true, false) {
		close(c.entered)
		<-c.release
	}
	return err
}

func TestManualClockSleepDeadlineVersusCancellation(t *testing.T) {
	const delay = time.Second
	start := time.Unix(1000, 0).UTC()

	t.Run("cancellation_before_deadline", func(t *testing.T) {
		clock := NewManualClock(start)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- clock.Sleep(ctx, delay) }()
		waitForTimerTestSleepers(t, clock, 1)

		cancel()
		if err := receiveTimerTestSleepResult(t, result); !errors.Is(err, context.Canceled) {
			t.Fatalf("Sleep error = %v, want context.Canceled", err)
		}
		clock.Advance(delay)
		if got := clock.SleeperCount(); got != 0 {
			t.Fatalf("sleepers after cancellation and Advance = %d, want 0", got)
		}
	})

	t.Run("deadline_before_cancellation", func(t *testing.T) {
		clock := NewManualClock(start)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- clock.Sleep(ctx, delay) }()
		waitForTimerTestSleepers(t, clock, 1)

		clock.mu.Lock()
		registered := len(clock.waiters)
		if registered != 1 {
			clock.mu.Unlock()
			t.Fatalf("registered sleepers = %d, want 1", registered)
		}
		for _, waiter := range clock.waiters {
			deadline := waiter.deadline
			if want := start.Add(delay); !deadline.Equal(want) {
				clock.mu.Unlock()
				t.Fatalf("deadline = %s, want %s", deadline, want)
			}
		}
		clock.mu.Unlock()

		clock.Advance(delay)
		if err := receiveTimerTestSleepResult(t, result); err != nil {
			t.Fatalf("Sleep error after deadline = %v, want nil", err)
		}
		cancel()
		if got := clock.SleeperCount(); got != 0 {
			t.Fatalf("sleepers after deadline = %d, want 0", got)
		}
	})

	t.Run("deadline_release_before_cancellation_cleanup", func(t *testing.T) {
		clock := NewManualClock(start)
		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx := &pauseCancelErrContext{
			Context: baseCtx,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		result := make(chan error, 1)
		go func() { result <- clock.Sleep(ctx, delay) }()
		waitForTimerTestSleepers(t, clock, 1)

		ctx.armed.Store(true)
		cancel()
		waitForTimerTestSignal(t, ctx.entered, "cancellation Err call")
		// The cancellation path is paused in Err. Release the deadline before
		// allowing it to remove the waiter; the closed ready channel must win.
		clock.Advance(delay)
		close(ctx.release)
		if err := receiveTimerTestSleepResult(t, result); err != nil {
			t.Fatalf("Sleep error after deadline won cleanup race = %v, want nil", err)
		}
		if got := clock.SleeperCount(); got != 0 {
			t.Fatalf("sleepers after joined deadline/cancellation = %d, want 0", got)
		}
	})

	t.Run("cancellation_cleanup_before_deadline_release", func(t *testing.T) {
		clock := NewManualClock(start)
		baseCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx := &pauseCancelErrContext{
			Context: baseCtx,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		result := make(chan error, 1)
		go func() { result <- clock.Sleep(ctx, delay) }()
		waitForTimerTestSleepers(t, clock, 1)

		ctx.armed.Store(true)
		cancel()
		waitForTimerTestSignal(t, ctx.entered, "cancellation Err call")
		close(ctx.release)
		if err := receiveTimerTestSleepResult(t, result); !errors.Is(err, context.Canceled) {
			t.Fatalf("Sleep error = %v, want context.Canceled", err)
		}
		clock.Advance(delay)
		if got := clock.SleeperCount(); got != 0 {
			t.Fatalf("sleepers after cancellation won cleanup race = %d, want 0", got)
		}
	})
}

func waitForTimerTestSleepers(t *testing.T, clock *ManualClock, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clock.WaitForSleepers(ctx, count); err != nil {
		t.Fatalf("wait for %d sleepers: %v", count, err)
	}
}

func receiveTimerTestSleepResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Sleep did not return")
		return nil
	}
}

func waitForTimerTestSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}
