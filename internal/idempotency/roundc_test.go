package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file adds the P4-003 fix round C regression net for the idempotency
// package (coordinator rulings R-B, R-C, R-M, R-S, recorded in ADR-0053):
// cross-instance durable wait-then-replay (R-B), the repeatable-read DoTx
// transaction and SQLite MaxOpenConns(1) safety (R-C), and the fail-closed
// receipt-aware envelope constructors (R-M/R-S). Storage-backed tests run on
// both backends through forEachBackend unless noted.

// ---- R-B: cross-instance wait-then-replay on the durable record ----

// TestCrossInstanceWaitThenReplay_RB proves that a same-key/same-hash caller
// on a DIFFERENT service instance (no shared in-flight map) WAITS on the
// durable running record with a bounded poll and then replays the original
// status and summary — instead of returning 503 (coordinator ruling R-B,
// recorded in ADR-0053). The wait is driven deterministically: the poll
// timer arms on the shared manual clock (WaitForSleepers), the leader
// commits, one clock advance wakes the waiter, and its re-poll observes the
// completed record.
func TestCrossInstanceWaitThenReplay_RB(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		newService := func() *Service {
			svc, err := NewService(handle.DB, handle.Backend, DefaultPolicy(),
				WithServiceClock(clock.Now), WithServiceSleep(clock.Sleep))
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			return svc
		}
		leader := newService()
		waiter := newService() // independent instance: no shared in-flight map
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
		key, err := ulids.NewULIDString()
		if err != nil {
			t.Fatalf("NewULIDString: %v", err)
		}
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		leaderDone := make(chan error, 1)
		var executions int64
		leaderHandler := func(ctx context.Context) (Outcome, error) {
			atomic.AddInt64(&executions, 1)
			entered <- struct{}{}
			<-release
			return okOutcome("w1"), nil
		}
		go func() {
			_, err := leader.Do(ctx, request, leaderHandler)
			leaderDone <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("leader did not reach its handler within 10s")
		}

		// The waiter (independent instance) sees the durable running record
		// with no local owner and must WAIT — not 503.
		waitDone := make(chan error, 1)
		var waitResult Result
		go func() {
			result, err := waiter.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				t.Error("waiter handler executed — the durable record must coordinate")
				return okOutcome("never"), nil
			})
			waitResult = result
			waitDone <- err
		}()
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := clock.WaitForSleepers(waitCtx, 1); err != nil {
			t.Fatalf("waiter did not arm its durable-poll timer: %v", err)
		}

		// The leader commits; one clock advance past the poll base interval
		// wakes the waiter, whose re-poll observes the completed record.
		close(release)
		select {
		case err := <-leaderDone:
			if err != nil {
				t.Fatalf("leader Do: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("leader did not commit within 10s")
		}
		clock.Advance(time.Second)
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("waiter Do: %v (want wait-then-replay, not an error)", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("waiter did not replay within 10s of the clock advance")
		}
		if !waitResult.Replayed || waitResult.Status != 200 {
			t.Errorf("waiter result = %+v, want replayed 200", waitResult)
		}
		if string(waitResult.Summary) != string(okOutcome("w1").Summary) {
			t.Errorf("waiter summary = %s, want the original %s", waitResult.Summary, okOutcome("w1").Summary)
		}
		if got := atomic.LoadInt64(&executions); got != 1 {
			t.Errorf("executions = %d, want exactly 1", got)
		}
	})
}

// TestCrossInstanceWaitTimeoutThenRetryReplays_RB proves the bounded-wait
// expiry leg of ruling R-B: a waiter whose durable wait exceeds the
// configured single-flight bound receives 503 idempotency_wait_timeout with
// Retry-After: 1 (the registered code/status in
// docs/contract/error-codes-v1.json), and its retry — after the owner
// commits — replays the same record (ADR-0011 section 3).
func TestCrossInstanceWaitTimeoutThenRetryReplays_RB(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		newService := func() *Service {
			svc, err := NewService(handle.DB, handle.Backend, DefaultPolicy(),
				WithServiceClock(clock.Now), WithServiceSleep(clock.Sleep))
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			return svc
		}
		leader := newService()
		waiter := newService()
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
		key, err := ulids.NewULIDString()
		if err != nil {
			t.Fatalf("NewULIDString: %v", err)
		}
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		leaderDone := make(chan error, 1)
		go func() {
			_, err := leader.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				entered <- struct{}{}
				<-release
				return okOutcome("w1"), nil
			})
			leaderDone <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("leader did not reach its handler within 10s")
		}

		waitDone := make(chan error, 1)
		go func() {
			_, err := waiter.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				t.Error("waiter handler executed")
				return okOutcome("never"), nil
			})
			waitDone <- err
		}()
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := clock.WaitForSleepers(waitCtx, 1); err != nil {
			t.Fatalf("waiter did not arm its durable-poll timer: %v", err)
		}
		// Advance past the single-flight wait bound while the owner is still
		// running: the bounded wait expires with the registered timeout.
		clock.Advance(DefaultSingleFlightWait + time.Second)
		err = <-waitDone
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 503 || contractErr.Code != "idempotency_wait_timeout" {
			t.Fatalf("wait error = %v, want 503 idempotency_wait_timeout", err)
		}
		if contractErr.RetryAfterSeconds != WaitTimeoutRetryAfterSeconds {
			t.Errorf("Retry-After = %d, want %d", contractErr.RetryAfterSeconds, WaitTimeoutRetryAfterSeconds)
		}
		if !errors.Is(err, ErrWaitTimeout) {
			t.Errorf("wait error = %v, want ErrWaitTimeout", err)
		}

		// The owner commits; the waiter's RETRY replays the same record.
		close(release)
		if err := <-leaderDone; err != nil {
			t.Fatalf("leader: %v", err)
		}
		result, err := waiter.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			t.Error("retry handler executed — the completed record must replay")
			return okOutcome("never"), nil
		})
		if err != nil {
			t.Fatalf("retry Do: %v", err)
		}
		if !result.Replayed || result.Status != 200 {
			t.Errorf("retry result = %+v, want replayed 200", result)
		}
	})
}

// ---- R-C: repeatable-read DoTx and SQLite MaxOpenConns(1) safety ----

// TestDoTxRepeatableReadSnapshotOptIn_C1b proves the per-call repeatable-read
// OPT-IN (coordinator ruling C1b, recorded in ADR-0053): a flow that genuinely
// needs one pinned snapshot across statements calls DoTxWithOptions with
// DoTxOptions{Isolation: sql.LevelRepeatableRead}, and a concurrent commit
// that lands between two handler reads is then INVISIBLE to the second read.
// It runs on PostgreSQL only (the level is honored and load-bearing there; on
// SQLite the driver ignores the isolation option and immediate transactions
// hold the writer lock for the whole transaction, so no concurrent writer can
// commit mid-transaction at all). The DEFAULT path is covered by
// TestDoTxDefaultReadCommitted_C1b.
func TestDoTxRepeatableReadSnapshotOptIn_C1b(t *testing.T) {
	t.Parallel()
	handle := openTestDB(t, contract.BackendPostgreSQL) // skips when no DSN is configured
	fixture := newTestFixture(t, handle)
	ctx := context.Background()
	if _, err := handle.DB.ExecContext(ctx, "CREATE TABLE fixture_snapshot (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	if _, err := handle.DB.ExecContext(ctx, "INSERT INTO fixture_snapshot (id, value) VALUES (1, 'before')"); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}
	scope := testScope("user:u1", "createWidget", "application:acme")
	key := fixture.nextKey(t)
	request, err := NewRequest(scope, key, testPayloadHash("payload"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	firstRead := make(chan string, 1)
	continueRead := make(chan struct{})
	var secondRead string
	handler := func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
		var value string
		if err := tx.QueryRowContext(txCtx, "SELECT value FROM fixture_snapshot WHERE id = 1").Scan(&value); err != nil {
			return Outcome{}, err
		}
		firstRead <- value
		<-continueRead // the concurrent commit lands here
		if err := tx.QueryRowContext(txCtx, "SELECT value FROM fixture_snapshot WHERE id = 1").Scan(&value); err != nil {
			return Outcome{}, err
		}
		secondRead = value
		return okOutcome("w1"), nil
	}
	doDone := make(chan error, 1)
	go func() {
		_, err := fixture.service.DoTxWithOptions(ctx, request, handler, DoTxOptions{Isolation: sql.LevelRepeatableRead})
		doDone <- err
	}()
	if got := <-firstRead; got != "before" {
		t.Fatalf("first read = %q, want before", got)
	}
	// A concurrent transaction commits a new value while the DoTx
	// transaction is open.
	if _, err := handle.DB.ExecContext(ctx, "UPDATE fixture_snapshot SET value = 'after' WHERE id = 1"); err != nil {
		t.Fatalf("concurrent update: %v", err)
	}
	close(continueRead)
	if err := <-doDone; err != nil {
		t.Fatalf("DoTx: %v", err)
	}
	if secondRead != "before" {
		t.Errorf("second read = %q, want before (the opt-in repeatable-read transaction must pin one snapshot — ruling C1b)", secondRead)
	}
}

// TestDoTxDefaultReadCommitted_C1b proves the DoTx DEFAULT is read committed
// on PostgreSQL (coordinator ruling C1b, recorded in ADR-0053): a concurrent
// commit that lands between two handler reads IS visible to the second read —
// every statement sees the latest committed state. This is what the P4-003
// preview flow's phase-C revision revalidation requires (internal/translations
// revalidateBoundRevisions: "a FRESH snapshot, so a write that committed
// between the phase-B snapshot read and this transaction is detected"), and it
// is the pre-C1 behavior restored after the global repeatable-read default
// caused SQLSTATE 40001 serialization failures under concurrent writers.
// PostgreSQL only (same reasoning as the opt-in test).
func TestDoTxDefaultReadCommitted_C1b(t *testing.T) {
	t.Parallel()
	handle := openTestDB(t, contract.BackendPostgreSQL) // skips when no DSN is configured
	fixture := newTestFixture(t, handle)
	ctx := context.Background()
	if _, err := handle.DB.ExecContext(ctx, "CREATE TABLE fixture_snapshot_rc (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	if _, err := handle.DB.ExecContext(ctx, "INSERT INTO fixture_snapshot_rc (id, value) VALUES (1, 'before')"); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}
	scope := testScope("user:u1", "createWidget", "application:acme")
	key := fixture.nextKey(t)
	request, err := NewRequest(scope, key, testPayloadHash("payload"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	firstRead := make(chan string, 1)
	continueRead := make(chan struct{})
	var secondRead string
	handler := func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
		var value string
		if err := tx.QueryRowContext(txCtx, "SELECT value FROM fixture_snapshot_rc WHERE id = 1").Scan(&value); err != nil {
			return Outcome{}, err
		}
		firstRead <- value
		<-continueRead // the concurrent commit lands here
		if err := tx.QueryRowContext(txCtx, "SELECT value FROM fixture_snapshot_rc WHERE id = 1").Scan(&value); err != nil {
			return Outcome{}, err
		}
		secondRead = value
		return okOutcome("w1"), nil
	}
	doDone := make(chan error, 1)
	go func() {
		_, err := fixture.service.DoTx(ctx, request, handler) // DEFAULT isolation
		doDone <- err
	}()
	if got := <-firstRead; got != "before" {
		t.Fatalf("first read = %q, want before", got)
	}
	if _, err := handle.DB.ExecContext(ctx, "UPDATE fixture_snapshot_rc SET value = 'after' WHERE id = 1"); err != nil {
		t.Fatalf("concurrent update: %v", err)
	}
	close(continueRead)
	if err := <-doDone; err != nil {
		t.Fatalf("DoTx: %v", err)
	}
	if secondRead != "after" {
		t.Errorf("second read = %q, want after (the default read-committed transaction must see the latest committed state — ruling C1b)", secondRead)
	}
}

// TestDoTxSQLiteSingleConn_RC proves the DoTx path cannot self-deadlock on
// SQLite at MaxOpenConns(1) (coordinator ruling R-C, recorded in ADR-0053):
// the handler does all its work through the provided tx, the completed
// outcome commits in the same transaction, and a same-key retry replays —
// all on a single-connection pool with a bounded context so a deadlock
// fails loudly instead of hanging.
func TestDoTxSQLiteSingleConn_RC(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:      contract.BackendSQLite,
		Directory:    t.TempDir(),
		MaxOpenConns: 1,
	})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	defer func() { _ = handle.Close() }()
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	clock := newManualClock()
	service, err := NewService(handle.DB, handle.Backend, DefaultPolicy(),
		WithServiceClock(clock.Now), WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := handle.DB.ExecContext(ctx, "CREATE TABLE fixture_single (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	scope := testScope("user:u1", "createWidget", "application:acme")
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	key, err := ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	request, err := NewRequest(scope, key, testPayloadHash("payload"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	var executions int64
	handler := func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
		atomic.AddInt64(&executions, 1)
		// All database work goes through the provided tx — never the
		// service handle — so a single-connection pool cannot deadlock.
		if _, err := tx.ExecContext(txCtx, "INSERT INTO fixture_single (id, value) VALUES (1, 'v')"); err != nil {
			return Outcome{}, err
		}
		var value string
		if err := tx.QueryRowContext(txCtx, "SELECT value FROM fixture_single WHERE id = 1").Scan(&value); err != nil {
			return Outcome{}, err
		}
		if value != "v" {
			t.Errorf("read-back value = %q, want v", value)
		}
		return okOutcome("w1"), nil
	}
	first, err := service.DoTx(ctx, request, handler)
	if err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	if first.Replayed || first.Status != 200 {
		t.Fatalf("first result = %+v, want first-execution 200", first)
	}
	second, err := service.DoTx(ctx, request, handler)
	if err != nil {
		t.Fatalf("retry DoTx: %v", err)
	}
	if !second.Replayed {
		t.Errorf("retry result = %+v, want replay", second)
	}
	if got := atomic.LoadInt64(&executions); got != 1 {
		t.Errorf("executions = %d, want exactly 1", got)
	}
}

// ---- R-M/R-S: fail-closed receipt-aware envelope constructors ----

// applyBodyFixture returns a canonical JSON body representation for the
// apply-envelope tests.
func applyBodyFixture(t *testing.T, seed string) Body {
	t.Helper()
	raw, err := canonical.Marshal(map[string]any{"kind": "copy-apply", "seed": seed})
	if err != nil {
		t.Fatalf("canonical.Marshal: %v", err)
	}
	hash, err := HashCanonicalJSONBody(raw)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody: %v", err)
	}
	return Body{MediaType: MediaTypeCanonicalJSON, SchemaVersion: 1, PayloadSHA256: hash}
}

// TestApplyEnvelopeFailClosed_RMRS proves the fail-closed apply envelope
// rules (coordinator rulings R-M/R-S, recorded in ADR-0053; ADR-0011
// section 68): the body-carrying apply operations are rejected by the
// receipt-aware no-body helper, the body-aware constructor rejects a no-body
// body and an empty receipt for them (fail closed), and the HashEnvelope
// choke point rejects the dangerous collapse (apply operation hashed as
// no-body WITH a receipt presented). The generic receipt-less path stays
// unrestricted for pre-receipt fixtures (the P2-001 write_idempotency
// suite's applyExactReplace fixture cases hash through HashNoBodyEnvelope —
// the rulings scope their enforcement to the receipt-aware constructors),
// while genuinely no-body and body-carrying non-apply operations are
// unaffected.
func TestApplyEnvelopeFailClosed_RMRS(t *testing.T) {
	t.Parallel()
	const route = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply"
	path := map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"}
	receipt := "r1_" + strings.Repeat("A", 43)
	body := applyBodyFixture(t, "a")

	for _, operation := range []string{"applyPreviousCopy", "applyExactReplace"} {
		// R-M: the receipt-aware no-body helper rejects apply operations.
		if _, err := HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receipt); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("HashNoBodyEnvelopeWithReceipt(%q) error = %v, want ErrInvalidRequest", operation, err)
		}
		// R-M collapse guard at the choke point: no-body WITH a receipt
		// presented would collapse distinct bodies into one payload hash.
		if _, err := HashEnvelope(Envelope{
			Operation: operation, ApplicationScope: "application:acme",
			Target: Target{Method: "POST", Route: route, Path: path},
			Body:   NoBody(), Receipt: receipt,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("HashEnvelope(%q, no-body, receipt) error = %v, want ErrInvalidRequest", operation, err)
		}
		// R-M: the body-aware constructor rejects a no-body body.
		if _, err := HashBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, NoBody(), receipt); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("HashBodyEnvelopeWithReceipt(%q, NoBody) error = %v, want ErrInvalidRequest", operation, err)
		}
		// R-S: the receipt-aware body constructor fails closed on an empty
		// receipt for apply operations.
		if _, err := HashBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, body, ""); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("HashBodyEnvelopeWithReceipt(%q, empty receipt) error = %v, want ErrInvalidRequest (fail closed)", operation, err)
		}
		// The correct form succeeds: canonical body WITH the receipt.
		if _, err := HashBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, body, receipt); err != nil {
			t.Errorf("HashBodyEnvelopeWithReceipt(%q, body, receipt) error = %v, want success", operation, err)
		}
		// The generic receipt-less path stays unrestricted for pre-receipt
		// fixtures (ruling scope: the receipt-aware constructors) — the P2-001
		// write_idempotency suite hashes its applyExactReplace fixture cases
		// through HashNoBodyEnvelope and must keep passing.
		if _, err := HashNoBodyEnvelope(operation, "application:acme", "POST", route, path, nil); err != nil {
			t.Errorf("HashNoBodyEnvelope(%q) error = %v, want success (generic receipt-less path stays open for fixtures)", operation, err)
		}
		if _, err := HashEnvelope(Envelope{
			Operation: operation, ApplicationScope: "application:acme",
			Target: Target{Method: "POST", Route: route, Path: path},
			Body:   body,
		}); err != nil {
			t.Errorf("HashEnvelope(%q, body, no receipt) error = %v, want success (generic path stays receipt-optional)", operation, err)
		}
	}

	// Non-apply operations are unaffected: a no-body operation hashes with
	// or without a receipt, and a body-carrying preview operation hashes its
	// body without any receipt.
	if _, err := HashNoBodyEnvelope("localLogout", "instance", "POST", "/v1/auth/logout", nil, nil); err != nil {
		t.Errorf("HashNoBodyEnvelope(localLogout) error = %v, want success", err)
	}
	if _, err := HashNoBodyEnvelopeWithReceipt("previewDiff", "application:acme", "POST", route, path, nil, receipt); err != nil {
		t.Errorf("HashNoBodyEnvelopeWithReceipt(previewDiff) error = %v, want success", err)
	}
	if _, err := HashEnvelope(Envelope{
		Operation: "previewPreviousCopy", ApplicationScope: "application:acme",
		Target: Target{Method: "POST", Route: route, Path: path},
		Body:   body,
	}); err != nil {
		t.Errorf("HashEnvelope(previewPreviousCopy, body) error = %v, want success", err)
	}
}

// TestApplyBodyCollisionPayloadMismatch_RM proves the R-M collision
// regression end to end on both backends: the same key and the SAME receipt
// with a CHANGED canonical body is 409 idempotency_payload_mismatch and
// never re-executes — hashing the apply flow's canonical body (with the
// receipt included) is what makes distinct bodies distinct payloads.
func TestApplyBodyCollisionPayloadMismatch_RM(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "applyPreviousCopy", "application:acme")
		key := fixture.nextKey(t)
		const route = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply"
		path := map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"}
		receipt := "r1_" + strings.Repeat("A", 43)

		hashFor := func(body Body) string {
			hash, err := HashBodyEnvelopeWithReceipt(scope.Operation, scope.ApplicationScope, "POST", route, path, nil, body, receipt)
			if err != nil {
				t.Fatalf("HashBodyEnvelopeWithReceipt: %v", err)
			}
			return hash
		}
		requestA, err := NewRequest(scope, key, hashFor(applyBodyFixture(t, "a")))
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

		// Same key, SAME receipt, changed body → different payload hash →
		// 409 idempotency_payload_mismatch, never a replay, never a
		// re-execution.
		requestB, err := NewRequest(scope, key, hashFor(applyBodyFixture(t, "b")))
		if err != nil {
			t.Fatalf("NewRequest(B): %v", err)
		}
		_, err = fixture.service.Do(ctx, requestB, handler)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("changed-body error = %v, want 409 idempotency_payload_mismatch", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want 1 (a changed body must never re-execute)", executions)
		}

		// Same key, same receipt, same body → replay.
		again, err := fixture.service.Do(ctx, requestA, handler)
		if err != nil {
			t.Fatalf("same-body Do: %v", err)
		}
		if !again.Replayed || executions != 1 {
			t.Errorf("same-body retry = %+v, executions = %d; want replay, 1 execution", again, executions)
		}
	})
}
