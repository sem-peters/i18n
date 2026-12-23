package memory

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type manualClock struct {
	mu           sync.Mutex
	now          time.Time
	timers       []*manualTimer
	timerCreated chan time.Duration
}

type manualTimer struct {
	clock    *manualClock
	deadline time.Time
	ch       chan time.Time
	stopped  bool
	fired    bool
}

func newManualClock(start time.Time) *manualClock {
	return &manualClock{now: start, timerCreated: make(chan time.Duration, 128)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	timer := &manualTimer{
		clock:    c,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	c.timerCreated <- d
	return timer
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*manualTimer
	for _, timer := range c.timers {
		if !timer.stopped && !timer.fired && !timer.deadline.After(c.now) {
			timer.fired = true
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.ch <- timer.deadline
	}
}

func (t *manualTimer) C() <-chan time.Time {
	return t.ch
}

func (t *manualTimer) Stop() {
	t.clock.mu.Lock()
	t.stopped = true
	t.clock.mu.Unlock()
}

func awaitTimer(t *testing.T, clock *manualClock) time.Duration {
	t.Helper()
	select {
	case d := <-clock.timerCreated:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a fake timer; test would otherwise hang")
		return 0
	}
}

type collectionResult struct {
	collection Collection
	err        error
}

func awaitCollection(t *testing.T, results <-chan collectionResult) collectionResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for collection; test would otherwise hang")
		return collectionResult{}
	}
}

func testBoundaries() []Boundary {
	return []Boundary{
		{Component: ComponentApplication, CgroupPath: "/cgroup/application"},
		{Component: ComponentDatabase, CgroupPath: "/cgroup/database"},
	}
}

func successfulReader(application, database uint64) ReaderFunc {
	return func(_ context.Context, boundaries []Boundary) (Reading, error) {
		values := map[string]uint64{
			ComponentApplication: application,
			ComponentDatabase:    database,
		}
		reading := Reading{Components: make([]ComponentReading, 0, len(boundaries))}
		for _, boundary := range boundaries {
			value, ok := values[boundary.Component]
			if !ok {
				return Reading{}, fmt.Errorf("unexpected boundary %q", boundary.Component)
			}
			reading.Components = append(reading.Components, ComponentReading{
				Component:  boundary.Component,
				CgroupPath: boundary.CgroupPath,
				Bytes:      value,
			})
		}
		return reading, nil
	}
}

func makeCollection(phase Phase, provenance Provenance, started time.Time, expected int, values []uint64) Collection {
	interval := LoadInterval
	cooldown := time.Duration(0)
	samplingStarted := started
	if phase == PhaseIdle {
		interval = IdleInterval
		cooldown = IdleCooldown
		samplingStarted = started.Add(IdleCooldown)
	}
	collection := Collection{
		Phase:             phase,
		Provenance:        provenance,
		Boundaries:        testBoundaries(),
		IntervalNanos:     int64(interval),
		CooldownNanos:     int64(cooldown),
		ExpectedSamples:   expected,
		StartedAt:         started,
		SamplingStartedAt: samplingStarted,
		Samples:           make([]Sample, 0, len(values)),
	}
	for i, total := range values {
		application := total / 2
		database := total - application
		scheduled := samplingStarted.Add(time.Duration(i+1) * interval)
		collection.Samples = append(collection.Samples, Sample{
			Timestamp:    scheduled,
			ScheduledFor: scheduled,
			Phase:        phase,
			Provenance:   provenance,
			Components: []ComponentSample{
				{Component: ComponentApplication, CgroupPath: "/cgroup/application", Bytes: uint64Pointer(application)},
				{Component: ComponentDatabase, CgroupPath: "/cgroup/database", Bytes: uint64Pointer(database)},
			},
			TotalBytes: uint64Pointer(total),
		})
	}
	return collection
}

func repeatedValues(count int, value uint64) []uint64 {
	values := make([]uint64, count)
	for i := range values {
		values[i] = value
	}
	return values
}
