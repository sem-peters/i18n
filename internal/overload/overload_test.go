package overload

import (
	"sync"
	"testing"
	"time"
)

func TestSemaphoreAcquireRelease(t *testing.T) {
	sem := NewSemaphore(2)
	if sem.Capacity() != 2 {
		t.Fatalf("Capacity = %d, want 2", sem.Capacity())
	}
	if !sem.Acquire() {
		t.Fatal("first Acquire = false, want true")
	}
	if !sem.Acquire() {
		t.Fatal("second Acquire = false, want true")
	}
	if sem.Acquire() {
		t.Fatal("third Acquire = true, want false (saturated)")
	}
	if sem.Available() != 0 {
		t.Fatalf("Available = %d, want 0", sem.Available())
	}
	sem.Release()
	if sem.Available() != 1 {
		t.Fatalf("Available after Release = %d, want 1", sem.Available())
	}
	if !sem.Acquire() {
		t.Fatal("Acquire after Release = false, want true")
	}
}

func TestSemaphoreConcurrent(t *testing.T) {
	sem := NewSemaphore(4)
	var wg sync.WaitGroup
	acquired := make(chan bool, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sem.Acquire() {
				acquired <- true
				time.Sleep(time.Millisecond)
				sem.Release()
			} else {
				acquired <- false
			}
		}()
	}
	wg.Wait()
	close(acquired)
	count := 0
	for ok := range acquired {
		if ok {
			count++
		}
	}
	if count == 0 {
		t.Fatal("no goroutine acquired a slot")
	}
	if sem.Available() != sem.Capacity() {
		t.Fatalf("Available = %d after all releases, want %d", sem.Available(), sem.Capacity())
	}
}

func TestSemaphorePanicsOnNonPositiveCapacity(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewSemaphore(0) did not panic")
		}
	}()
	NewSemaphore(0)
}

func TestTokenBucketAllowsBurstThenDenies(t *testing.T) {
	now := time.Now()
	bucket := NewTokenBucket(1, 3, func() time.Time { return now })
	// Burst of 3 is available immediately.
	for i := 0; i < 3; i++ {
		if !bucket.Allow() {
			t.Fatalf("Allow %d = false within burst, want true", i)
		}
	}
	if bucket.Allow() {
		t.Fatal("Allow beyond burst = true, want false")
	}
	// Advance 1 second: 1 token accrues (perSecond=1).
	now = now.Add(time.Second)
	if !bucket.Allow() {
		t.Fatal("Allow after 1s refill = false, want true")
	}
	if bucket.Allow() {
		t.Fatal("Allow after consuming refilled token = true, want false")
	}
}

func TestTokenBucketCapsAtBurst(t *testing.T) {
	now := time.Now()
	bucket := NewTokenBucket(100, 5, func() time.Time { return now })
	// Advance 10 seconds: tokens cap at burst=5, not 1000.
	now = now.Add(10 * time.Second)
	for i := 0; i < 5; i++ {
		if !bucket.Allow() {
			t.Fatalf("Allow %d after long idle = false, want true (capped at burst)", i)
		}
	}
	if bucket.Allow() {
		t.Fatal("Allow beyond capped burst = true, want false")
	}
}

func TestTokenBucketPanicsOnNonPositive(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewTokenBucket(0, 1, nil) did not panic")
		}
	}()
	NewTokenBucket(0, 1, nil)
}

func TestBucketManagerPerSubjectIsolation(t *testing.T) {
	now := time.Now()
	mgr := NewBucketManager(1, 2, 0, func() time.Time { return now })
	// Subject A exhausts its burst.
	if !mgr.Allow("a") || !mgr.Allow("a") {
		t.Fatal("subject a: expected both burst tokens available")
	}
	if mgr.Allow("a") {
		t.Fatal("subject a: third allow = true, want false (exhausted)")
	}
	// Subject B is independent.
	if !mgr.Allow("b") {
		t.Fatal("subject b: first allow = false, want true (independent bucket)")
	}
	if mgr.Subjects() != 2 {
		t.Fatalf("Subjects = %d, want 2", mgr.Subjects())
	}
}

func TestBucketManagerIdleReaping(t *testing.T) {
	now := time.Now()
	mgr := NewBucketManager(1, 1, time.Minute, func() time.Time { return now })
	// Create 100 buckets. The reap scan is amortized (every 256 calls), so
	// 100 calls alone do not trigger it.
	for i := 0; i < 100; i++ {
		mgr.Allow(string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	if mgr.Subjects() != 100 {
		t.Fatalf("Subjects = %d, want 100 before reaping", mgr.Subjects())
	}
	// Advance past the idle timeout. The reap scan runs every
	// bucketManagerReapInterval (256) calls, so we need enough additional
	// calls on an EXISTING key ("aa") to trigger it.
	now = now.Add(2 * time.Minute)
	for i := 0; i < bucketManagerReapInterval; i++ {
		mgr.Allow("aa")
	}
	if mgr.Subjects() >= 100 {
		t.Fatalf("Subjects = %d after idle reaping, want < 100", mgr.Subjects())
	}
}

// TestBucketManagerReapAmortized proves the P3-008 round-1 PERF MAJOR fix:
// the reap scan does NOT run on every Allow call. The scan runs at most once
// per bucketManagerReapInterval calls, so the amortized per-call cost is
// O(N/bucketManagerReapInterval) — NOT O(1).
func TestBucketManagerReapAmortized(t *testing.T) {
	now := time.Now()
	mgr := NewBucketManager(1, 1, time.Minute, func() time.Time { return now })
	// Create 100 buckets (above the 64-entry threshold). These 100 calls
	// count toward callsSinceReap, leaving 156 until the first scan.
	for i := 0; i < 100; i++ {
		mgr.Allow(string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	// Advance past the idle timeout. Make 155 more calls (total 255, below
	// the 256-call reap interval) on an EXISTING key ("aa"). The scan must
	// NOT run.
	now = now.Add(2 * time.Minute)
	for i := 0; i < bucketManagerReapInterval-100-1; i++ {
		mgr.Allow("aa")
	}
	if mgr.Subjects() != 100 {
		t.Fatalf("Subjects = %d after %d total calls (below reap interval), want 100 (no scan)",
			mgr.Subjects(), bucketManagerReapInterval-1)
	}
	// One more call (total 256) crosses the interval and triggers the scan.
	mgr.Allow("aa")
	if mgr.Subjects() >= 100 {
		t.Fatalf("Subjects = %d after crossing reap interval, want < 100 (scan ran)", mgr.Subjects())
	}
}

func TestBucketManagerPanicsOnNonPositive(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewBucketManager(0, 1, 0, nil) did not panic")
		}
	}()
	NewBucketManager(0, 1, 0, nil)
}
