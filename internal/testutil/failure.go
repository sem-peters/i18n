package testutil

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

const (
	CrashBeforeBegin    = "tx.before_begin"
	CrashAfterBegin     = "tx.after_begin"
	CrashBeforeCommit   = "tx.before_commit"
	CrashAfterCommit    = "tx.after_commit"
	CrashBeforeRollback = "tx.before_rollback"
	CrashAfterRollback  = "tx.after_rollback"
)

var ErrInjectedFailure = errors.New("injected test failure")

// InjectedError identifies the crash point that produced a failure.
type InjectedError struct {
	Point string
	Err   error
}

func (e *InjectedError) Error() string {
	return fmt.Sprintf("crash point %s: %v", e.Point, e.Err)
}
func (e *InjectedError) Unwrap() error { return e.Err }

// CrashPanic is a safe, recoverable simulation of a process crash. It never
// calls os.Exit, so a test runner retains control and can inspect state.
type CrashPanic struct {
	Point string
	Value any
}

func (p CrashPanic) Error() string {
	return fmt.Sprintf("simulated crash at %s: %v", p.Point, p.Value)
}

type crashPoint struct {
	remaining  int // negative means always; zero means disarmed
	err        error
	panicValue any
	panic      bool
}

// CrashPoints is a concurrency-safe named failure injector. Arm(name, n, err)
// fails the next n hits; n < 0 fails every hit; n == 0 disables the point.
// Hits are counted even when a point is not armed.
type CrashPoints struct {
	mu     sync.Mutex
	points map[string]*crashPoint
	hits   map[string]int
}

// FailureInjector is an alias that reads naturally at storage call sites.
type FailureInjector = CrashPoints

func NewCrashPoints() *CrashPoints {
	return &CrashPoints{points: make(map[string]*crashPoint), hits: make(map[string]int)}
}

func NewFailureInjector() *FailureInjector { return NewCrashPoints() }

func (c *CrashPoints) ensureMaps() {
	if c.points == nil {
		c.points = make(map[string]*crashPoint)
	}
	if c.hits == nil {
		c.hits = make(map[string]int)
	}
}

func (c *CrashPoints) Arm(name string, failures int, err error) {
	if name == "" {
		panic("crash point name must not be empty")
	}
	if err == nil {
		err = ErrInjectedFailure
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureMaps()
	c.points[name] = &crashPoint{remaining: failures, err: err}
}

func (c *CrashPoints) FailOnce(name string, err error)   { c.Arm(name, 1, err) }
func (c *CrashPoints) FailAlways(name string, err error) { c.Arm(name, -1, err) }

func (c *CrashPoints) ArmPanic(name string, failures int, value any) {
	if name == "" {
		panic("crash point name must not be empty")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureMaps()
	c.points[name] = &crashPoint{remaining: failures, panic: true, panicValue: value}
}

func (c *CrashPoints) Disarm(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.points, name)
}

// Hit triggers a configured point. A configured panic is raised after the hit
// is recorded and after one-shot state is consumed.
func (c *CrashPoints) Hit(name string) error {
	c.mu.Lock()
	c.ensureMaps()
	c.hits[name]++
	point := c.points[name]
	if point == nil || point.remaining == 0 {
		c.mu.Unlock()
		return nil
	}
	if point.remaining > 0 {
		point.remaining--
	}
	err := point.err
	panicValue := point.panicValue
	shouldPanic := point.panic
	c.mu.Unlock()
	if shouldPanic {
		panic(CrashPanic{Point: name, Value: panicValue})
	}
	if err == nil {
		err = ErrInjectedFailure
	}
	return &InjectedError{Point: name, Err: err}
}

func (c *CrashPoints) HitContext(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Hit(name)
}

func (c *CrashPoints) Hits(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[name]
}

func (c *CrashPoints) Remaining(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if point := c.points[name]; point != nil {
		return point.remaining
	}
	return 0
}

func (c *CrashPoints) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.points = make(map[string]*crashPoint)
	c.hits = make(map[string]int)
}

// Wrap runs fn only when the named point does not fail.
func (c *CrashPoints) Wrap(name string, fn func() error) error {
	if err := c.Hit(name); err != nil {
		return err
	}
	return fn()
}

// TxHooks implementation for storage.WithTx.
func (c *CrashPoints) BeforeBegin(ctx context.Context) error {
	return c.HitContext(ctx, CrashBeforeBegin)
}
func (c *CrashPoints) AfterBegin(ctx context.Context) error {
	return c.HitContext(ctx, CrashAfterBegin)
}
func (c *CrashPoints) BeforeCommit(ctx context.Context) error {
	return c.HitContext(ctx, CrashBeforeCommit)
}
func (c *CrashPoints) AfterCommit(ctx context.Context) error {
	return c.HitContext(ctx, CrashAfterCommit)
}
func (c *CrashPoints) BeforeRollback(ctx context.Context) error {
	return c.HitContext(ctx, CrashBeforeRollback)
}
func (c *CrashPoints) AfterRollback(ctx context.Context) error {
	return c.HitContext(ctx, CrashAfterRollback)
}
