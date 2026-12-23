// Package testutil provides deterministic, domain-independent test doubles.
// None of these types is intended to replace production security, randomness,
// or persistence implementations.
package testutil

import (
	"context"
	"sync"
	"time"
)

// Clock is the time source used by retries, retention checks, and generators.
// Sleep is part of the interface so a manual clock can deterministically
// release retry backoff without real waiting.
type Clock interface {
	Now() time.Time
	Sleep(context.Context, time.Duration) error
}

// RealClock uses the system clock and timers.
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }
func (RealClock) Sleep(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ManualClock is a concurrency-safe controllable clock. Advance releases all
// sleepers whose deadlines are at or before the new time. Sleepers are
// registered before blocking, and WaitForSleepers lets tests coordinate
// without arbitrary sleeps.
type ManualClock struct {
	mu      sync.Mutex
	now     time.Time
	nextID  uint64
	waiters map[uint64]*clockWaiter
	changed chan struct{}
}

type clockWaiter struct {
	deadline time.Time
	ready    chan struct{}
}

func NewManualClock(start time.Time) *ManualClock {
	if start.IsZero() {
		start = time.Unix(0, 0).UTC()
	}
	return &ManualClock{
		now:     start,
		waiters: make(map[uint64]*clockWaiter),
		changed: make(chan struct{}),
	}
}

func (c *ManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set changes the current time and releases newly due sleepers. It may move
// time backwards for clock-skew tests; existing future deadlines are retained.
func (c *ManualClock) Set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	c.now = now
	c.releaseDueLocked()
	c.signalChangedLocked()
}

// Advance moves time forward by delay and returns the new time.
func (c *ManualClock) Advance(delay time.Duration) time.Time {
	if delay < 0 {
		panic("manual clock cannot advance backwards; use Set for clock-skew tests")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLocked()
	c.now = c.now.Add(delay)
	c.releaseDueLocked()
	c.signalChangedLocked()
	return c.now
}

// AdvanceBy is a descriptive alias for Advance.
func (c *ManualClock) AdvanceBy(delay time.Duration) time.Time {
	return c.Advance(delay)
}

func (c *ManualClock) Sleep(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	c.ensureLocked()
	id := c.nextID
	c.nextID++
	waiter := &clockWaiter{deadline: c.now.Add(delay), ready: make(chan struct{})}
	c.waiters[id] = waiter
	c.signalChangedLocked()
	c.mu.Unlock()

	select {
	case <-waiter.ready:
		return nil
	case <-ctx.Done():
		cancelErr := ctx.Err()
		c.mu.Lock()
		// Advance removes a due waiter and closes ready while holding c.mu.
		// Recheck ready under that same lock so a deadline that won the race
		// cannot be overwritten by a concurrently selected cancellation.
		select {
		case <-waiter.ready:
			c.mu.Unlock()
			return nil
		default:
			delete(c.waiters, id)
			c.signalChangedLocked()
			c.mu.Unlock()
			return cancelErr
		}
	}
}

// SleeperCount returns the number of currently blocked Sleep calls.
func (c *ManualClock) SleeperCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// WaitForSleepers waits until at least count sleepers are registered.
func (c *ManualClock) WaitForSleepers(ctx context.Context, count int) error {
	if count <= 0 {
		return nil
	}
	for {
		c.mu.Lock()
		c.ensureLocked()
		if len(c.waiters) >= count {
			c.mu.Unlock()
			return nil
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *ManualClock) ensureLocked() {
	if c.waiters == nil {
		c.waiters = make(map[uint64]*clockWaiter)
	}
	if c.changed == nil {
		c.changed = make(chan struct{})
	}
}

func (c *ManualClock) releaseDueLocked() {
	for id, waiter := range c.waiters {
		if !waiter.deadline.After(c.now) {
			delete(c.waiters, id)
			close(waiter.ready)
		}
	}
}

func (c *ManualClock) signalChangedLocked() {
	c.ensureLocked()
	close(c.changed)
	c.changed = make(chan struct{})
}
