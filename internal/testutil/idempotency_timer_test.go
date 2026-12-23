package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type timerTestClock struct {
	now   time.Time
	sleep func(context.Context, time.Duration) error
}

func (c *timerTestClock) Now() time.Time { return c.now }
func (c *timerTestClock) Sleep(ctx context.Context, delay time.Duration) error {
	return c.sleep(ctx, delay)
}

func newImmediateTimerTestClock(now time.Time) *timerTestClock {
	return &timerTestClock{
		now: now,
		sleep: func(ctx context.Context, _ time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
				return nil
			}
		},
	}
}

type timerTestOutcome struct {
	result IdempotencyResult
	err    error
}

type timerTestTrace struct {
	delay time.Duration
	err   error
	now   time.Time
}

type tracingTimerTestClock struct {
	*ManualClock
	results chan timerTestTrace
}

func (c *tracingTimerTestClock) Sleep(ctx context.Context, delay time.Duration) error {
	err := c.ManualClock.Sleep(ctx, delay)
	c.results <- timerTestTrace{delay: delay, err: err, now: c.Now()}
	return err
}

func TestWaitForEntryReadyVersusTimeoutRace(t *testing.T) {
	start := time.Unix(1000, 0).UTC()

	t.Run("completed_outcome_wins", func(t *testing.T) {
		clock := newImmediateTimerTestClock(start)
		recorder := newTimerTestRecorder(t, clock)
		request := newTimerTestRequest(t, clock, 21)
		entry := newTimerTestEntry(request, idempotencyCompleted)
		close(entry.ready)
		recorder.waiters = 1

		result, err := recorder.waitForEntry(context.Background(), entry, entry.ready, DefaultSingleFlightWait)
		if err != nil {
			t.Fatalf("completed entry returned timer-race error: %v", err)
		}
		if !result.Replayed || result.Status != 200 || string(result.Summary) != `{"ok":true}` {
			t.Fatalf("completed entry result = %+v, want known replay", result)
		}
		if got := recorder.WaiterCount(); got != 0 {
			t.Fatalf("waiters after completed race = %d, want 0", got)
		}
	})

	t.Run("running_entry_still_times_out", func(t *testing.T) {
		clock := newImmediateTimerTestClock(start)
		recorder := newTimerTestRecorder(t, clock)
		request := newTimerTestRequest(t, clock, 22)
		entry := newTimerTestEntry(request, idempotencyRunning)
		recorder.waiters = 1

		result, err := recorder.waitForEntry(context.Background(), entry, entry.ready, DefaultSingleFlightWait)
		assertTimerTestContractError(t, err, 503, "idempotency_wait_timeout")
		if !errors.Is(err, ErrSingleFlightTimeout) {
			t.Fatalf("running entry error = %v, want ErrSingleFlightTimeout", err)
		}
		if !reflect.DeepEqual(result, IdempotencyResult{}) {
			t.Fatalf("running entry result = %+v, want zero", result)
		}
		if got := recorder.WaiterCount(); got != 0 {
			t.Fatalf("waiters after running timeout = %d, want 0", got)
		}
	})
}

func TestWaitForEntryChecksTimerResults(t *testing.T) {
	start := time.Unix(1000, 0).UTC()
	stopErr := errors.New("timer stop failed")

	t.Run("ready_cleanup", func(t *testing.T) {
		clock := &timerTestClock{
			now: start,
			sleep: func(ctx context.Context, _ time.Duration) error {
				<-ctx.Done()
				return stopErr
			},
		}
		recorder := newTimerTestRecorder(t, clock)
		request := newTimerTestRequest(t, clock, 23)
		entry := newTimerTestEntry(request, idempotencyCompleted)
		close(entry.ready)
		recorder.waiters = 1

		result, err := recorder.waitForEntry(context.Background(), entry, entry.ready, DefaultSingleFlightWait)
		if !errors.Is(err, stopErr) {
			t.Fatalf("ready cleanup error = %v, want timer stop error", err)
		}
		if !reflect.DeepEqual(result, IdempotencyResult{}) {
			t.Fatalf("ready cleanup result = %+v, want zero on timer failure", result)
		}
		if got := recorder.WaiterCount(); got != 0 {
			t.Fatalf("waiters after ready cleanup = %d, want 0", got)
		}
	})

	t.Run("caller_cancellation_cleanup", func(t *testing.T) {
		clock := &timerTestClock{
			now: start,
			sleep: func(ctx context.Context, _ time.Duration) error {
				<-ctx.Done()
				return stopErr
			},
		}
		recorder := newTimerTestRecorder(t, clock)
		request := newTimerTestRequest(t, clock, 24)
		entry := newTimerTestEntry(request, idempotencyRunning)
		recorder.waiters = 1
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := recorder.waitForEntry(ctx, entry, entry.ready, DefaultSingleFlightWait)
		if !errors.Is(err, context.Canceled) || !errors.Is(err, stopErr) {
			t.Fatalf("cancellation cleanup error = %v, want cancellation and timer stop error", err)
		}
		if got := recorder.WaiterCount(); got != 0 {
			t.Fatalf("waiters after cancellation cleanup = %d, want 0", got)
		}
	})

	t.Run("timer_failure", func(t *testing.T) {
		clock := &timerTestClock{
			now: start,
			sleep: func(context.Context, time.Duration) error {
				return stopErr
			},
		}
		recorder := newTimerTestRecorder(t, clock)
		request := newTimerTestRequest(t, clock, 25)
		entry := newTimerTestEntry(request, idempotencyRunning)
		recorder.waiters = 1

		_, err := recorder.waitForEntry(context.Background(), entry, entry.ready, DefaultSingleFlightWait)
		if !errors.Is(err, stopErr) {
			t.Fatalf("timer failure error = %v, want timer stop error", err)
		}
		if got := recorder.WaiterCount(); got != 0 {
			t.Fatalf("waiters after timer failure = %d, want 0", got)
		}
	})
}

func TestIdempotencyDefaultSingleFlightTimeoutTimerTrace(t *testing.T) {
	start := time.Unix(1000, 0).UTC()
	clock := &tracingTimerTestClock{
		ManualClock: NewManualClock(start),
		results:     make(chan timerTestTrace, 4),
	}
	recorder := newTimerTestRecorder(t, clock)
	request := newTimerTestRequest(t, clock, 26)
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	releaseLeader := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseLeader()
	var handlerCalls atomic.Int64
	handler := func(context.Context) (IdempotencyResponse, error) {
		handlerCalls.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		return IdempotencyResponse{Status: 200, Summary: json.RawMessage(`{"ok":true}`)}, nil
	}

	leaderResult := make(chan error, 1)
	go func() {
		_, err := recorder.Do(context.Background(), request, handler)
		leaderResult <- err
	}()
	waitForTimerTestSignal(t, started, "idempotency leader")
	waiterResult := make(chan timerTestOutcome, 1)
	go func() {
		result, err := recorder.Do(context.Background(), request, handler)
		waiterResult <- timerTestOutcome{result: result, err: err}
	}()
	waitForTimerTestRecorderWaiters(t, recorder, 1)
	waitForTimerTestSleepers(t, clock.ManualClock, 1)

	mapKey := makeIdempotencyMapKey(request)
	recorder.mu.Lock()
	entry := recorder.records[mapKey]
	if entry == nil {
		recorder.mu.Unlock()
		t.Fatal("running idempotency entry is missing")
	}
	beforeState := entry.state
	beforeReadyClosed := timerTestChannelClosed(entry.ready)
	beforeWaiters := recorder.waiters
	recorder.mu.Unlock()
	clock.mu.Lock()
	beforeNow := clock.now
	beforeSleepers := len(clock.waiters)
	var deadline time.Time
	for _, waiter := range clock.waiters {
		deadline = waiter.deadline
	}
	clock.mu.Unlock()
	select {
	case trace := <-clock.results:
		t.Fatalf("timerResult fired before Advance: %+v", trace)
	default:
	}
	t.Logf("before Advance: now=%s recorder_waiters=%d sleepers=%d deadline=%s state=%d entry.ready_closed=%t timerResult=pending",
		beforeNow, beforeWaiters, beforeSleepers, deadline, beforeState, beforeReadyClosed)
	if beforeWaiters != 1 || beforeSleepers != 1 || beforeState != idempotencyRunning || beforeReadyClosed {
		t.Fatalf("unexpected pre-Advance state: waiters=%d sleepers=%d state=%d ready_closed=%t",
			beforeWaiters, beforeSleepers, beforeState, beforeReadyClosed)
	}
	if want := beforeNow.Add(DefaultSingleFlightWait); !deadline.Equal(want) {
		t.Fatalf("timer deadline = %s, want %s", deadline, want)
	}

	clock.Advance(DefaultSingleFlightWait)
	var trace timerTestTrace
	select {
	case trace = <-clock.results:
	case <-time.After(2 * time.Second):
		t.Fatal("timerResult did not fire after Advance")
	}
	t.Logf("after Advance: timerResult={delay:%s err:%v now:%s}", trace.delay, trace.err, trace.now)
	if trace.err != nil || trace.delay != DefaultSingleFlightWait {
		t.Fatalf("timerResult = %+v, want nil error after %s", trace, DefaultSingleFlightWait)
	}

	var outcome timerTestOutcome
	select {
	case outcome = <-waiterResult:
	case <-time.After(2 * time.Second):
		t.Fatal("waiterResult did not arrive after Advance")
	}
	recorder.mu.Lock()
	afterState := entry.state
	afterReadyClosed := timerTestChannelClosed(entry.ready)
	afterWaiters := recorder.waiters
	recorder.mu.Unlock()
	afterSleepers := clock.SleeperCount()
	t.Logf("after waiterResult: result=%+v err=%v recorder_waiters=%d sleepers=%d state=%d entry.ready_closed=%t",
		outcome.result, outcome.err, afterWaiters, afterSleepers, afterState, afterReadyClosed)
	assertTimerTestContractError(t, outcome.err, 503, "idempotency_wait_timeout")
	var contractErr *ContractError
	if !errors.As(outcome.err, &contractErr) || contractErr.RetryAfter != time.Second {
		t.Fatalf("timeout Retry-After = %#v, want 1s", outcome.err)
	}
	if !errors.Is(outcome.err, ErrSingleFlightTimeout) {
		t.Fatalf("timeout error = %v, want ErrSingleFlightTimeout", outcome.err)
	}
	if afterWaiters != 0 || afterSleepers != 0 || afterState != idempotencyRunning || afterReadyClosed {
		t.Fatalf("unexpected post-timeout state: waiters=%d sleepers=%d state=%d ready_closed=%t",
			afterWaiters, afterSleepers, afterState, afterReadyClosed)
	}
	if got := recorder.ExecutionCount(request); got != 1 || handlerCalls.Load() != 1 {
		t.Fatalf("timeout reexecuted work: executions=%d handler_calls=%d", got, handlerCalls.Load())
	}

	releaseLeader()
	select {
	case err := <-leaderResult:
		if err != nil {
			t.Fatalf("leader completion: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not complete")
	}
	replayed, err := recorder.Do(context.Background(), request, handler)
	if err != nil || !replayed.Replayed || replayed.Status != 200 {
		t.Fatalf("post-timeout known-outcome replay = %+v, %v", replayed, err)
	}
	if got := recorder.ExecutionCount(request); got != 1 || handlerCalls.Load() != 1 {
		t.Fatalf("replay reexecuted work: executions=%d handler_calls=%d", got, handlerCalls.Load())
	}
	if got := recorder.WaiterCount(); got != 0 || clock.SleeperCount() != 0 {
		t.Fatalf("timer resources leaked: waiters=%d sleepers=%d", got, clock.SleeperCount())
	}
}

func newTimerTestRecorder(t *testing.T, clock Clock) *IdempotencyRecorder {
	t.Helper()
	recorder, err := NewIdempotencyRecorderWithPolicy(clock, DefaultRetentionPolicy())
	if err != nil {
		t.Fatalf("new idempotency recorder: %v", err)
	}
	return recorder
}

func newTimerTestRequest(t *testing.T, clock Clock, seed uint64) IdempotencyRequest {
	t.Helper()
	generator := NewDeterministicULIDGenerator(clock, seed)
	key, err := generator.NewULID()
	if err != nil {
		t.Fatalf("new test ULID: %v", err)
	}
	scope := IdempotencyScope{Subject: "user:timer", Operation: "putTranslation", Application: "application:acme"}
	envelope := IdempotencyEnvelope{
		Operation:        scope.Operation,
		ApplicationScope: scope.Application,
		Target: IdempotencyTarget{
			Method: "PUT",
			Route:  "/v1/fixtures",
			Path:   map[string]string{"applicationSlug": "acme"},
			Query:  map[string][]string{},
		},
		Body: IdempotencyBody{MediaType: "none", PayloadSHA256: EmptySHA256},
	}
	request, err := NewIdempotencyRequest(scope, key.String(), envelope)
	if err != nil {
		t.Fatalf("new idempotency request: %v", err)
	}
	return request
}

func newTimerTestEntry(request IdempotencyRequest, state idempotencyState) *idempotencyEntry {
	return &idempotencyEntry{
		payloadHash: request.PayloadHash,
		expiresAt:   request.Key.Timestamp().Add(DefaultIdempotencyRetention),
		ready:       make(chan struct{}),
		state:       state,
		response: IdempotencyResponse{
			Status:  200,
			Summary: json.RawMessage(`{"ok":true}`),
		},
		operation: request.Scope.Operation,
		key:       request.Key,
	}
}

func assertTimerTestContractError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var contractErr *ContractError
	if !errors.As(err, &contractErr) || contractErr.Status != status || contractErr.Code != code {
		t.Fatalf("contract error = %#v, want HTTP %d %s", err, status, code)
	}
	if status == 503 && code == "idempotency_wait_timeout" && contractErr.RetryAfter != time.Second {
		t.Fatalf("Retry-After = %s, want 1s", contractErr.RetryAfter)
	}
}

func waitForTimerTestRecorderWaiters(t *testing.T, recorder *IdempotencyRecorder, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := recorder.WaitForWaiters(ctx, count); err != nil {
		t.Fatalf("wait for %d recorder waiters: %v", count, err)
	}
}

func timerTestChannelClosed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}
