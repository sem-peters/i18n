package harness

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

type failingStopClock struct {
	now      time.Time
	stopErr  error
	started  chan struct{}
	finished chan struct{}
	once     sync.Once
}

func newFailingStopClock(stopErr error) *failingStopClock {
	return &failingStopClock{now: time.Unix(1000, 0), stopErr: stopErr, started: make(chan struct{}), finished: make(chan struct{})}
}

func (c *failingStopClock) Now() time.Time { return c.now }
func (c *failingStopClock) Sleep(ctx context.Context, _ time.Duration) error {
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	close(c.finished)
	return c.stopErr
}

func TestProviderTimerStopErrors_TimerCleanup_TR_007(t *testing.T) {
	stopFailure := errors.New("timer stop failed")
	for _, test := range []struct {
		name    string
		stopErr error
		wantErr error
	}{
		{name: "cancellation_is_expected", stopErr: context.Canceled},
		{name: "deadline_is_expected", stopErr: context.DeadlineExceeded},
		{name: "unexpected_stop_error_is_returned", stopErr: stopFailure, wantErr: stopFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newFailingStopClock(test.stopErr)
			var calls atomic.Int32
			err := testutil.DoWithRetry(context.Background(), clock, testutil.DefaultRetryPolicy(), func(context.Context) error {
				calls.Add(1)
				return nil
			})
			if test.wantErr == nil && err != nil {
				t.Fatalf("expected timer cancellation was returned: %v", err)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("timer stop error = %v, want %v", err, test.wantErr)
			}
			if calls.Load() != 1 {
				t.Fatalf("operation calls = %d, want 1", calls.Load())
			}
			select {
			case <-clock.finished:
			case <-time.After(2 * time.Second):
				t.Fatal("timer goroutine leaked")
			}
		})
	}
}
