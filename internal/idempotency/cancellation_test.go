package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestDoTxPreCommitCancellationAbortsWithoutRecord proves coordinator ruling
// O-1's PRE-COMMIT cancellation window on both backends (recorded in
// ADR-0055 §24): a request-context cancellation that surfaces inside the
// domain transaction rolls the transaction back with certainty (the WithTx
// callback returned an error), removes the running record, and returns the
// cancellation FRESH as an AbortError — never recovery_required. The key is
// NOT poisoned: a same-key retry re-elects and re-executes.
func TestDoTxPreCommitCancellationAbortsWithoutRecord(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload-a"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		executions := 0
		handler := func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
			executions++
			if executions == 1 {
				// Cancel the request context inside the transaction and
				// surface the cancellation the way the next database call
				// would after the cancel.
				cancel()
				return Outcome{}, txCtx.Err()
			}
			return okOutcome("w1"), nil
		}

		_, err = fixture.service.DoTx(reqCtx, request, handler)
		var abortErr *AbortError
		if !errors.As(err, &abortErr) {
			t.Fatalf("cancelled DoTx error = %v, want a fresh AbortError (never recovery_required)", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error chain does not carry context.Canceled: %v", err)
		}
		var idemErr *Error
		if errors.As(err, &idemErr) && idemErr.Code == "idempotency_recovery_required" {
			t.Errorf("cancellation surfaced as recovery_required — the key would be poisoned: %v", err)
		}
		// The running record was removed: the key is not poisoned.
		record, rerr := fixture.store.Get(context.Background(), request.Scope, request.KeyText)
		if rerr != nil {
			t.Fatalf("store.Get: %v", rerr)
		}
		if record != nil {
			t.Errorf("record survives the aborted execution (state %q) — a retry would not re-elect", record.State)
		}

		// Same-key retry with a healthy context re-elects and re-executes.
		result, err := fixture.service.DoTx(context.Background(), request, handler)
		if err != nil {
			t.Fatalf("same-key retry after cancellation: %v", err)
		}
		if result.Replayed || result.Status != 200 {
			t.Errorf("retry result = %+v, want a fresh 200 execution (not a replay, not recovery_required)", result)
		}
		if executions != 2 {
			t.Errorf("handler executions = %d, want 2 (aborted attempt + fresh retry execution)", executions)
		}
	})
}

// TestDoTxPostCommitHookWindowKeepsRecoveryRequired proves coordinator ruling
// O-1's POST-COMMIT window on both backends: an AfterCommit hook failure
// surfaces as *contract.PostCommitError (the commit COMPLETED — domain writes
// and the completed record are durable), and the primitive keeps the existing
// designed behavior — recovery_required, never an abort, never a silent
// re-execution.
func TestDoTxPostCommitHookWindowKeepsRecoveryRequired(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload-a"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		hooks := contract.TxHookFuncs{
			AfterCommitFunc: func(context.Context) error {
				return context.Canceled // injected post-commit failure
			},
		}
		_, err = fixture.service.DoTxWithOptions(context.Background(), request,
			func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
				return okOutcome("w1"), nil
			}, DoTxOptions{Hooks: hooks})
		var idemErr *Error
		if !errors.As(err, &idemErr) || idemErr.Status != 503 || idemErr.Code != "idempotency_recovery_required" {
			t.Fatalf("post-commit window error = %v, want 503 idempotency_recovery_required (existing designed behavior)", err)
		}
		var abortErr *AbortError
		if errors.As(err, &abortErr) {
			t.Errorf("post-commit window surfaced as an abort — the committed outcome must not be retried blindly: %v", err)
		}
		// The commit completed: the recorded outcome is durable and was NOT
		// removed by the error handling.
		record, rerr := fixture.store.Get(context.Background(), request.Scope, request.KeyText)
		if rerr != nil {
			t.Fatalf("store.Get: %v", rerr)
		}
		if record == nil {
			t.Fatal("the committed record was removed — post-commit errors must not delete durable outcomes")
		}
		if record.State != StateCompleted {
			t.Errorf("record state = %q, want completed (the commit completed; markRecoveryRequired only moves running records)", record.State)
		}
	})
}

// TestDoTxCommitOutcomeUnknownWindowKeepsRecoveryRequired proves the ambiguous
// post-commit window on both backends: cancelling the request context in the
// BeforeCommit hook makes database/sql's Tx.Commit return the context error,
// which contract.WithTx wraps as *CommitOutcomeUnknown (the server may have
// accepted the transaction). The primitive keeps the existing designed
// behavior — recovery_required, the record durably marked, and a same-key
// retry refused with 503 idempotency_recovery_required (never auto-re-executed).
func TestDoTxCommitOutcomeUnknownWindowKeepsRecoveryRequired(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload-a"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		hooks := contract.TxHookFuncs{
			BeforeCommitFunc: func(context.Context) error {
				cancel() // the commit now runs on a canceled context
				return nil
			},
		}
		_, err = fixture.service.DoTxWithOptions(reqCtx, request,
			func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
				return okOutcome("w1"), nil
			}, DoTxOptions{Hooks: hooks})
		var idemErr *Error
		if !errors.As(err, &idemErr) || idemErr.Status != 503 || idemErr.Code != "idempotency_recovery_required" {
			t.Fatalf("ambiguous-window error = %v, want 503 idempotency_recovery_required (existing designed behavior)", err)
		}
		var abortErr *AbortError
		if errors.As(err, &abortErr) {
			t.Errorf("ambiguous commit window surfaced as an abort — an uncertain commit must never auto-re-execute: %v", err)
		}
		// The record is durably marked recovery_required (the commit did not
		// complete, so the running record was moved), and a same-key retry is
		// refused with the same 503 — never auto-re-executed.
		record, rerr := fixture.store.Get(context.Background(), request.Scope, request.KeyText)
		if rerr != nil {
			t.Fatalf("store.Get: %v", rerr)
		}
		if record == nil || record.State != StateRecoveryRequired {
			t.Errorf("record = %+v, want state recovery_required (the uncertain outcome is durably marked)", record)
		}
		_, err = fixture.service.DoTx(context.Background(), request,
			func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
				t.Error("handler executed on a recovery_required record — never auto-re-execute")
				return okOutcome("w1"), nil
			})
		if !errors.As(err, &idemErr) || idemErr.Code != "idempotency_recovery_required" {
			t.Errorf("same-key retry error = %v, want 503 idempotency_recovery_required", err)
		}
	})
}
