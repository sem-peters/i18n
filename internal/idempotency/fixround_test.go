package idempotency

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the P4-003 fix-round regression net for the idempotency
// package: the retention-increase cleanup regression (finding C, spec
// blocker), the receipt-aware no-body envelope hashing (finding D), and the
// %w storage-error wrapping (finding F / ruling 2). Storage-backed tests run
// on both backends through forEachBackend.

// ---- finding C: retention-increase cleanup regression (spec blocker) ----

// TestCleanupExpiredRetentionIncrease_API008 proves the finding-C fix: after
// an ALLOWED retention increase (400→500 days; the addendum permits
// lengthening only), cleanup must never delete a row still valid under the
// current configured policy. The scenario: issue at the 400-day policy,
// increase to 500, advance past the old 400-day expiry, run cleanup, and the
// retry must still REPLAY — not re-execute (ADR-0011 no-reexecution). The
// cleanup boundary is exercised immediately-before / at / after the current
// policy expiry with the controllable clock (a row surviving without cleanup
// invoked proves nothing).
func TestCleanupExpiredRetentionIncrease_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle) // 400-day default policy
		ctx := context.Background()

		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		executions := 0
		handler := func(ctx context.Context) (Outcome, error) {
			executions++
			return okOutcome("w1"), nil
		}
		first, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		if first.Replayed || executions != 1 {
			t.Fatalf("first = %+v, executions = %d; want first execution", first, executions)
		}

		keyULID, err := ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry400 := fixture.service.Policy().ExpiryAt(keyULID)

		// The allowed retention increase: a NEW service over the SAME
		// database with the 500-day policy (configuration change + restart).
		// The stored expires_at remains T0+400d — written under the old
		// policy — which is exactly the finding-C hazard.
		policy500 := DefaultPolicy()
		policy500.IdempotencyRetention = 500 * 24 * time.Hour
		service500, err := NewService(handle.DB, handle.Backend, policy500,
			WithServiceClock(fixture.clock.Now), WithServiceSleep(fixture.clock.Sleep))
		if err != nil {
			t.Fatalf("NewService(500d): %v", err)
		}
		expiry500 := service500.Policy().ExpiryAt(keyULID)
		if !expiry500.After(expiry400) {
			t.Fatalf("test setup invalid: 500d expiry %s not after 400d expiry %s", expiry500, expiry400)
		}

		// Advance PAST the stored (400-day) expiry but BEFORE the current
		// (500-day) expiry, then run cleanup under the current policy.
		fixture.clock.Set(expiry400.Add(time.Hour))
		removed, err := service500.Store().CleanupExpired(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if removed != 0 {
			t.Errorf("cleanup past the stored expiry removed %d records, want 0 (row still valid under the current 500-day policy)", removed)
		}
		if count := fixture.countRecords(t); count != 1 {
			t.Errorf("records after cleanup = %d, want 1", count)
		}

		// The retry must REPLAY the completed record — not re-enter the
		// handler path (which would duplicate writes/provider calls).
		second, err := service500.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("retry Do: %v", err)
		}
		if !second.Replayed {
			t.Errorf("retry = %+v, want replay (no re-execution after retention increase)", second)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want exactly 1 (retry must not re-execute)", executions)
		}

		// Boundary exercises under the CURRENT policy expiry.
		// Immediately before: cleanup keeps the row, the retry replays.
		fixture.clock.Set(expiry500.Add(-time.Millisecond))
		removed, err = service500.Store().CleanupExpired(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired(before): %v", err)
		}
		if removed != 0 {
			t.Errorf("cleanup immediately before current expiry removed %d, want 0", removed)
		}
		before, err := service500.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("Do immediately before expiry: %v", err)
		}
		if !before.Replayed || executions != 1 {
			t.Errorf("immediately before expiry: replayed = %v, executions = %d; want replay, 1 execution", before.Replayed, executions)
		}

		// At the boundary (inclusive): cleanup deletes; the key returns 410
		// from the ULID timestamp without re-execution.
		fixture.clock.Set(expiry500)
		removed, err = service500.Store().CleanupExpired(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired(at): %v", err)
		}
		if removed != 1 {
			t.Errorf("cleanup at current expiry removed %d, want 1", removed)
		}
		if count := fixture.countRecords(t); count != 0 {
			t.Errorf("records after boundary cleanup = %d, want 0", count)
		}
		_, err = service500.Do(ctx, request, handler)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
			t.Errorf("at-expiry error = %v, want 410 idempotency_key_expired", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d at expiry, want 1 (never re-executed)", executions)
		}

		// After the boundary (row already gone): still 410, still no
		// re-execution — expiry derives from the ULID, not row presence.
		// The after-expiry leg also INVOKES cleanup (coordinator ruling
		// R-K(4), recorded in ADR-0053): cleanup at a now past the current
		// policy expiry removes nothing further (the row is already gone)
		// and must not resurrect or re-execute anything.
		fixture.clock.Set(expiry500.Add(time.Hour))
		removed, err = service500.Store().CleanupExpired(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired(after): %v", err)
		}
		if removed != 0 {
			t.Errorf("cleanup after the boundary removed %d, want 0 (row already deleted at the boundary)", removed)
		}
		_, err = service500.Do(ctx, request, handler)
		if !errors.As(err, &contractErr) || contractErr.Status != 410 {
			t.Errorf("post-expiry error = %v, want 410", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d after expiry, want 1", executions)
		}
	})
}

// ---- finding D / rulings R-M+R-S: receipt-aware envelope hashing ----

// TestHashNoBodyEnvelopeWithReceipt_API008 proves the receipt-aware no-body
// constructor at the constructor level (coordinator rulings R-M/R-S, recorded
// in ADR-0053): on a TRULY no-body operation, different receipt tokens
// produce DIFFERENT payload hashes (a same-key retry presenting a different
// receipt is 409 idempotency_payload_mismatch, not a silent replay), while an
// empty receipt preserves the receipt-less hash byte-for-byte (existing
// records still replay; the published fixtures remain valid). The
// body-carrying apply operations are REJECTED by this helper — they must hash
// their canonical bodies with HashBodyEnvelopeWithReceipt (R-M) — and an
// invalid receipt grammar is rejected.
func TestHashNoBodyEnvelopeWithReceipt_API008(t *testing.T) {
	t.Parallel()
	const route = "/v1/applications/{applicationSlug}/diffs:preview/pages"
	path := map[string]string{"applicationSlug": "acme"}
	receiptA := "r1_" + strings.Repeat("A", 43)
	receiptB := "r1_" + strings.Repeat("B", 43)
	// A truly no-body operation: the diff-review presentation page request
	// carries the receipt capability but no request body.
	const operation = "previewDiff"

	hashA, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receiptA)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelopeWithReceipt(A): %v", err)
	}
	hashB, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receiptB)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelopeWithReceipt(B): %v", err)
	}
	hashNone, err := HashNoBodyEnvelope(operation, "application:acme", "POST", route, path, nil)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelope: %v", err)
	}
	hashEmpty, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, "")
	if err != nil {
		t.Fatalf("HashNoBodyEnvelopeWithReceipt(empty): %v", err)
	}

	if hashA == hashB {
		t.Error("different receipts produced the SAME payload hash — the receipt must be hashed in")
	}
	if hashA == hashNone {
		t.Error("receipt-bearing hash equals the receipt-less hash — the receipt is not hashed in")
	}
	if hashEmpty != hashNone {
		t.Errorf("empty receipt hash = %q, want the receipt-less hash %q (existing records must still replay)", hashEmpty, hashNone)
	}
	// Determinism.
	hashA2, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receiptA)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelopeWithReceipt(A) again: %v", err)
	}
	if hashA2 != hashA {
		t.Errorf("hash not deterministic: %q vs %q", hashA2, hashA)
	}
	// Invalid receipt grammar is rejected.
	if _, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, "not-a-receipt"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("invalid receipt error = %v, want ErrInvalidRequest", err)
	}
	// R-M: the body-carrying apply operations are rejected by the
	// receipt-aware no-body helper — they must use
	// HashBodyEnvelopeWithReceipt. The generic receipt-less
	// HashNoBodyEnvelope path stays open for pre-receipt fixtures (the P2-001
	// write_idempotency suite's applyExactReplace fixture cases).
	for _, applyOp := range []string{"applyPreviousCopy", "applyExactReplace"} {
		if _, err := HashNoBodyEnvelopeWithReceipt(applyOp, "application:acme", "POST", route, path, nil, receiptA); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("HashNoBodyEnvelopeWithReceipt(%q) error = %v, want ErrInvalidRequest (apply flows must hash their canonical body)", applyOp, err)
		}
		if _, err := HashNoBodyEnvelope(applyOp, "application:acme", "POST", route, path, nil); err != nil {
			t.Errorf("HashNoBodyEnvelope(%q) error = %v, want success (generic receipt-less path stays open for fixtures)", applyOp, err)
		}
	}
	// The receipt-less localLogout vector is untouched (pinned separately by
	// TestHashNoBodyEnvelopeLocalLogout_API008 against the contract fixture).
}

// TestDoNoBodyReceiptPayloadMismatch_API008 proves end to end on both
// backends that a same-key retry presenting a DIFFERENT receipt token on a
// truly no-body operation (hashed via the receipt-aware no-body constructor)
// is 409 idempotency_payload_mismatch and never re-executes, while the same
// receipt replays.
func TestDoNoBodyReceiptPayloadMismatch_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "previewDiff", "application:acme")
		key := fixture.nextKey(t)
		const route = "/v1/applications/{applicationSlug}/diffs:preview/pages"
		path := map[string]string{"applicationSlug": "acme"}
		receiptA := "r1_" + strings.Repeat("A", 43)
		receiptB := "r1_" + strings.Repeat("B", 43)

		hashA, err := HashNoBodyEnvelopeWithReceipt(scope.Operation, scope.ApplicationScope, "POST", route, path, nil, receiptA)
		if err != nil {
			t.Fatalf("hashA: %v", err)
		}
		requestA, err := NewRequest(scope, key, hashA)
		if err != nil {
			t.Fatalf("NewRequest(A): %v", err)
		}
		executions := 0
		handler := func(ctx context.Context) (Outcome, error) {
			executions++
			return okOutcome("w1"), nil
		}
		first, err := fixture.service.Do(ctx, requestA, handler)
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		if first.Replayed || executions != 1 {
			t.Fatalf("first = %+v, executions = %d; want first execution", first, executions)
		}

		// Same key, different receipt token → different payload hash → 409
		// idempotency_payload_mismatch, never a replay, never a re-execution.
		hashB, err := HashNoBodyEnvelopeWithReceipt(scope.Operation, scope.ApplicationScope, "POST", route, path, nil, receiptB)
		if err != nil {
			t.Fatalf("hashB: %v", err)
		}
		requestB, err := NewRequest(scope, key, hashB)
		if err != nil {
			t.Fatalf("NewRequest(B): %v", err)
		}
		_, err = fixture.service.Do(ctx, requestB, handler)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("different-receipt error = %v, want 409 idempotency_payload_mismatch", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want 1 (mismatch must never execute)", executions)
		}

		// Same key, same receipt → replay.
		again, err := fixture.service.Do(ctx, requestA, handler)
		if err != nil {
			t.Fatalf("same-receipt Do: %v", err)
		}
		if !again.Replayed || executions != 1 {
			t.Errorf("same-receipt retry = %+v, executions = %d; want replay, 1 execution", again, executions)
		}
	})
}

// ---- finding F / ruling 2: %w storage-error wrapping ----

func TestStorageErrorWrapsRootCause(t *testing.T) {
	t.Parallel()
	// The driver error is wrapped with %w so errors.Is/As root-cause mapping
	// works, while ErrStorageUnavailable stays in the chain for the 503
	// database_unavailable mapping.
	root := errors.New("driver exploded")
	err := storageError("get idempotency record", root)
	if !errors.Is(err, ErrStorageUnavailable) {
		t.Errorf("error = %v, want ErrStorageUnavailable in the chain", err)
	}
	if !errors.Is(err, root) {
		t.Errorf("error = %v, want the root cause reachable via errors.Is (%%w wrapping)", err)
	}
}
