package audit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file pins the P2-012 round-1 PERF-m1 key-material cache in the
// Appender: successful non-empty loads are memoized per key_id (one
// secrets-store round trip per key per process, not per append), while
// failures and empty material are NOT cached so a provisioning race can
// heal on the next append.

// countingKeySource counts KeyMaterial calls and returns fixed material.
type countingKeySource struct {
	calls    atomic.Int64
	material []byte
	err      error
}

func (s *countingKeySource) KeyMaterial(_ context.Context, _ string) ([]byte, error) {
	s.calls.Add(1)
	return s.material, s.err
}

// TestAppenderCachesKeyMaterial proves repeated appends load the key material
// once per key_id: the second append must not hit the source again, and the
// chain still verifies under the cached material.
func TestAppenderCachesKeyMaterial(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		source := &countingKeySource{material: testKeyMaterial}
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		for i := 0; i < 3; i++ {
			if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if got := source.calls.Load(); got != 1 {
			t.Errorf("key source calls = %d, want 1 (material memoized per key_id)", got)
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); err != nil {
			t.Fatalf("Verify under cached material: %v", err)
		}
	})
}

// TestAppenderDoesNotCacheFailures proves a failed load is not memoized: the
// composition root provisions key material AFTER registering the audit_keys
// metadata row, so an append racing that provisioning must succeed on the
// next attempt rather than being pinned to the failure.
//
// The key source fails on the first TWO calls because Append pre-loads the
// key material outside the tx (P2-013 round-2 pool-deadlock fix): the
// preload consumes call #1 and the AppendTx retry inside the tx consumes
// call #2. Both must fail for the first Append to surface
// ErrKeyMaterialUnavailable; the third call (second Append's preload)
// succeeds and is memoized.
func TestAppenderDoesNotCacheFailures(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		var calls atomic.Int64
		source := KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
			if calls.Add(1) <= 2 {
				return nil, errors.New("material not provisioned yet")
			}
			return testKeyMaterial, nil
		})
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); !errors.Is(err, ErrKeyMaterialUnavailable) {
			t.Fatalf("first Append error = %v, want ErrKeyMaterialUnavailable", err)
		}
		// The provisioning lands; the next append must load and succeed.
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
			t.Fatalf("second Append after provisioning: %v (failure must not be cached)", err)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("key source calls = %d, want 3 (preload+tx of first append, preload of second; failure not cached, success memoized)", got)
		}
		// A third append reuses the memoized material.
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
			t.Fatalf("third Append: %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("key source calls after third append = %d, want 3", got)
		}
	})
}

// TestAppenderDoesNotCacheEmptyMaterial proves an empty load is not memoized
// either: a later provisioning fix must be visible to the next append.
// The first TWO calls return empty (preload + AppendTx of the first Append;
// see TestAppenderDoesNotCacheFailures for the call-pattern rationale).
func TestAppenderDoesNotCacheEmptyMaterial(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		var calls atomic.Int64
		source := KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
			if calls.Add(1) <= 2 {
				return []byte{}, nil
			}
			return testKeyMaterial, nil
		})
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); !errors.Is(err, ErrKeyMaterialUnavailable) {
			t.Fatalf("first Append error = %v, want ErrKeyMaterialUnavailable (empty material)", err)
		}
		if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
			t.Fatalf("second Append after fix: %v (empty material must not be cached)", err)
		}
	})
}

// TestAppenderKeyCacheConcurrent proves the memoization is safe under
// concurrent appenders: many goroutines appending simultaneously load the
// material at most a small bounded number of times (racing first loads may
// duplicate once) and every append succeeds with a verifiable chain.
func TestAppenderKeyCacheConcurrent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		source := &countingKeySource{material: testKeyMaterial}
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		const goroutines = 8
		const appendsPerGoroutine = 4
		var wg sync.WaitGroup
		errs := make(chan error, goroutines*appendsPerGoroutine)
		for g := 0; g < goroutines; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < appendsPerGoroutine; i++ {
					if _, err := appender.Append(ctx, testEvent("identity.login.succeeded")); err != nil {
						errs <- err
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent Append: %v", err)
		}
		if got := source.calls.Load(); got > goroutines {
			t.Errorf("key source calls = %d, want ≤ %d (memoized after the racing first loads)", got, goroutines)
		}
		result, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if result.EventsVerified != goroutines*appendsPerGoroutine {
			t.Errorf("EventsVerified = %d, want %d", result.EventsVerified, goroutines*appendsPerGoroutine)
		}
	})
}
