package memory

import "time"

// Clock is the injectable time source used by Sampler. Tests can provide a
// manual clock and timers, so collection tests never sleep.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

// Timer is the injectable timer used by Clock.
type Timer interface {
	C() <-chan time.Time
	Stop()
}

// RealClock delegates to the standard-library time package.
type RealClock struct{}

// Now returns the current local time. Sampler normalizes recorded timestamps to
// UTC.
func (RealClock) Now() time.Time {
	return time.Now()
}

// NewTimer constructs a standard-library timer.
func (RealClock) NewTimer(d time.Duration) Timer {
	return &realTimer{timer: time.NewTimer(d)}
}

type realTimer struct {
	timer *time.Timer
}

func (t *realTimer) C() <-chan time.Time {
	return t.timer.C
}

func (t *realTimer) Stop() {
	t.timer.Stop()
}
