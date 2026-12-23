package harness

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestCrashPointsAreCountedOneShotAndRecoverable_DFF_005_RT_003(t *testing.T) {
	points := testutil.NewCrashPoints()
	injected := errors.New("injected")
	points.FailOnce("fixture.before_write", injected)
	if err := points.Hit("fixture.before_write"); !errors.Is(err, injected) {
		t.Fatalf("first hit = %v, want injected error", err)
	}
	if err := points.Hit("fixture.before_write"); err != nil {
		t.Fatalf("one-shot second hit = %v, want nil", err)
	}
	if got := points.Hits("fixture.before_write"); got != 2 {
		t.Fatalf("hit count = %d, want 2", got)
	}

	points.ArmPanic("fixture.crash", 1, "stop")
	func() {
		defer func() {
			recovered := recover()
			crash, ok := recovered.(testutil.CrashPanic)
			if !ok || crash.Point != "fixture.crash" || crash.Value != "stop" {
				t.Fatalf("recovered crash = %#v", recovered)
			}
		}()
		_ = points.Hit("fixture.crash")
	}()
	if err := points.Hit("fixture.crash"); err != nil {
		t.Fatalf("one-shot panic second hit = %v", err)
	}
}

func TestManualClockReleasesOnlyDueSleepers_TR_007(t *testing.T) {
	clock := testutil.NewManualClock(time.Unix(100, 0))
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- clock.Sleep(context.Background(), time.Second) }()
	go func() { second <- clock.Sleep(context.Background(), 2*time.Second) }()
	waitSleepers(t, clock, 2)
	clock.Advance(time.Second)
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first sleeper: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("due sleeper was not released")
	}
	select {
	case err := <-second:
		t.Fatalf("future sleeper released early: %v", err)
	default:
	}
	clock.Advance(time.Second)
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second sleeper: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second sleeper was not released")
	}
}
