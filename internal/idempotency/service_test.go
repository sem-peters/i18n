package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestDoFirstExecutionThenReplay_API008 proves the basic contract on both
// backends: the first execution runs the handler and returns Replayed=false
// with the first response; the same key and payload replays the original
// status and bounded summary with Replayed=true and NO first response; the
// handler executes exactly once.
func TestDoFirstExecutionThenReplay_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload-a"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		var executions int64
		handler := func(ctx context.Context) (Outcome, error) {
			atomic.AddInt64(&executions, 1)
			outcome := okOutcome("w1")
			outcome.FirstResponse = []byte(`{"resourceType":"fixture","secret":"once"}`)
			return outcome, nil
		}
		first, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		if first.Replayed || first.Status != 200 || first.FirstResponse == nil {
			t.Errorf("first result = %+v, want Replayed=false with first response", first)
		}
		second, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("second Do: %v", err)
		}
		if !second.Replayed || second.Status != 200 {
			t.Errorf("second result = %+v, want replayed 200", second)
		}
		if second.FirstResponse != nil {
			t.Error("replay returned a first response; one-time secrets must never replay")
		}
		if string(second.Summary) != string(first.Summary) {
			t.Errorf("replay summary = %s, want %s", second.Summary, first.Summary)
		}
		if executions != 1 {
			t.Errorf("handler executions = %d, want exactly 1", executions)
		}
	})
}

// TestDoPayloadMismatch_API008 proves the same scoped key with a different
// canonical payload hash returns 409 idempotency_payload_mismatch and never
// executes the handler.
func TestDoPayloadMismatch_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		first, err := NewRequest(scope, key, testPayloadHash("payload-a"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if _, err := fixture.service.Do(ctx, first, func(ctx context.Context) (Outcome, error) {
			return okOutcome("w1"), nil
		}); err != nil {
			t.Fatalf("first Do: %v", err)
		}
		second, err := NewRequest(scope, key, testPayloadHash("payload-b"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		executed := false
		_, err = fixture.service.Do(ctx, second, func(ctx context.Context) (Outcome, error) {
			executed = true
			return okOutcome("w2"), nil
		})
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
		}
		if !errors.Is(err, ErrPayloadMismatch) {
			t.Errorf("mismatch error = %v, want ErrPayloadMismatch", err)
		}
		if executed {
			t.Error("handler executed on payload mismatch")
		}
	})
}

// TestDoScopeIsolation_API008 proves the same ULID may be used independently
// by two subjects, two operations, and two applications (ADR-0011 section 1).
func TestDoScopeIsolation_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		key := fixture.nextKey(t)
		hash := testPayloadHash("payload")
		scopes := []Scope{
			testScope("user:u1", "createWidget", "application:acme"),
			testScope("user:u2", "createWidget", "application:acme"),
			testScope("user:u1", "deleteWidget", "application:acme"),
			testScope("user:u1", "createWidget", "application:other"),
			testScope("user:u1", "localLogout", "instance"),
		}
		for _, scope := range scopes {
			request, err := NewRequest(scope, key, hash)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			result, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				return okOutcome(scope.Subject + "/" + scope.Operation), nil
			})
			if err != nil {
				t.Fatalf("Do(%+v): %v", scope, err)
			}
			if result.Replayed {
				t.Errorf("Do(%+v) replayed; scopes must be independent", scope)
			}
		}
		if count := fixture.countRecords(t); count != len(scopes) {
			t.Errorf("records = %d, want %d", count, len(scopes))
		}
		// Every scope now replays its own record.
		for _, scope := range scopes {
			request, err := NewRequest(scope, key, hash)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			result, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				return okOutcome("never"), nil
			})
			if err != nil {
				t.Fatalf("replay Do(%+v): %v", scope, err)
			}
			if !result.Replayed {
				t.Errorf("Do(%+v) did not replay", scope)
			}
		}
		if count := fixture.countRecords(t); count != len(scopes) {
			t.Errorf("records after replays = %d, want %d", count, len(scopes))
		}
	})
}

// TestDoConcurrentSingleFlight_API008 proves concurrent same-key callers
// single-flight: exactly one execution, every other caller waits and then
// replays the original result.
func TestDoConcurrentSingleFlight_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		const callers = 8
		release := make(chan struct{})
		var executions int64
		var replays int64
		var failures int64
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				result, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
					atomic.AddInt64(&executions, 1)
					<-release // the leader blocks until every caller has joined
					return okOutcome("w1"), nil
				})
				if err != nil {
					atomic.AddInt64(&failures, 1)
					t.Errorf("Do: %v", err)
					return
				}
				if result.Replayed {
					atomic.AddInt64(&replays, 1)
				}
			}()
		}
		// Wait until every non-leader caller is blocked on the single-flight
		// wait, then release the leader.
		deadline := time.Now().Add(10 * time.Second)
		for fixture.service.WaiterCount() < callers-1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := fixture.service.WaiterCount(); got != callers-1 {
			t.Errorf("waiters = %d, want %d", got, callers-1)
		}
		close(release)
		wg.Wait()
		if executions != 1 {
			t.Errorf("executions = %d, want exactly 1", executions)
		}
		if replays != callers-1 {
			t.Errorf("replays = %d, want %d", replays, callers-1)
		}
		if failures != 0 {
			t.Errorf("failures = %d", failures)
		}
	})
}

// TestDoTxOwnCommitRetry_API008 proves the completed-record lookup happens
// BEFORE domain staleness checks: the handler commits a revision bump and the
// completed record in one transaction; a same-key retry replays the original
// result without re-executing, even though the handler's own commit advanced
// the revision the handler would now reject as stale.
func TestDoTxOwnCommitRetry_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		if _, err := handle.DB.ExecContext(ctx, "CREATE TABLE fixture_counter (id INTEGER PRIMARY KEY, revision BIGINT NOT NULL)"); err != nil {
			t.Fatalf("create fixture table: %v", err)
		}
		if _, err := handle.DB.ExecContext(ctx, "INSERT INTO fixture_counter (id, revision) VALUES (1, 42)"); err != nil {
			t.Fatalf("seed fixture: %v", err)
		}
		scope := testScope("user:u1", "applyExactReplace", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("desired"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		var executions int64
		handler := func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
			atomic.AddInt64(&executions, 1)
			// Domain staleness check: the handler expects revision 42. On a
			// re-execution after its own commit (43) it would fail — which is
			// exactly why the completed lookup must precede this check.
			var revision int64
			if err := tx.QueryRowContext(txCtx, "SELECT revision FROM fixture_counter WHERE id = 1").Scan(&revision); err != nil {
				return Outcome{}, err
			}
			if revision != 42 {
				return Outcome{Status: 409, Summary: []byte(`{"resourceType":"fixture"}`), Failure: &Failure{Code: "revision_conflict"}}, nil
			}
			if _, err := tx.ExecContext(txCtx, "UPDATE fixture_counter SET revision = 43 WHERE id = 1"); err != nil {
				return Outcome{}, err
			}
			return Outcome{
				Status:  200,
				Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","revisionVector":{"contentRevision":"43"}}`),
			}, nil
		}
		first, err := fixture.service.DoTx(ctx, request, handler)
		if err != nil {
			t.Fatalf("first DoTx: %v", err)
		}
		if first.Replayed || first.Status != 200 {
			t.Fatalf("first result = %+v", first)
		}
		// The retry presents the same key and payload. The handler's expected
		// revision 42 is now stale (its own commit advanced it to 43), but the
		// completed record replays BEFORE the handler ever runs.
		second, err := fixture.service.DoTx(ctx, request, handler)
		if err != nil {
			t.Fatalf("retry DoTx: %v", err)
		}
		if !second.Replayed || second.Status != 200 {
			t.Errorf("retry result = %+v, want replayed 200", second)
		}
		if executions != 1 {
			t.Errorf("handler executions = %d, want exactly 1 (own-commit retry must not re-execute)", executions)
		}
		var revision int64
		if err := handle.DB.QueryRowContext(ctx, "SELECT revision FROM fixture_counter WHERE id = 1").Scan(&revision); err != nil {
			t.Fatalf("read revision: %v", err)
		}
		if revision != 43 {
			t.Errorf("revision = %d, want 43 (no rewrite on replay)", revision)
		}
	})
}

// TestDoTxRollbackThenRecovery_API008 proves a rolled-back domain transaction
// leaves no completed record and no content change, and the uncertain outcome
// follows recovery (503 idempotency_recovery_required) instead of automatic
// re-execution.
func TestDoTxRollbackThenRecovery_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		if _, err := handle.DB.ExecContext(ctx, "CREATE TABLE fixture_rollback (id INTEGER PRIMARY KEY)"); err != nil {
			t.Fatalf("create fixture table: %v", err)
		}
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		injected := errors.New("injected domain failure")
		_, err = fixture.service.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
			if _, err := tx.ExecContext(txCtx, "INSERT INTO fixture_rollback (id) VALUES (1)"); err != nil {
				return Outcome{}, err
			}
			return Outcome{}, injected
		})
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Code != "idempotency_recovery_required" {
			t.Fatalf("error = %v, want idempotency_recovery_required", err)
		}
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM fixture_rollback").Scan(&count); err != nil {
			t.Fatalf("count fixture rows: %v", err)
		}
		if count != 0 {
			t.Errorf("fixture rows = %d, want 0 (domain transaction rolled back)", count)
		}
		// The retry never re-executes: recovery_required is durable.
		executed := false
		_, err = fixture.service.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (Outcome, error) {
			executed = true
			return okOutcome("w1"), nil
		})
		if !errors.As(err, &contractErr) || contractErr.Code != "idempotency_recovery_required" {
			t.Errorf("retry error = %v, want idempotency_recovery_required", err)
		}
		if executed {
			t.Error("handler re-executed after an uncertain outcome")
		}
	})
}

// TestDoSecretRedaction_API008 proves a secret-producing first response
// displays the secret once while every replay returns only the non-secret
// status and summary with secretRedacted, and the stored record never
// contains the secret.
func TestDoSecretRedaction_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createApiKey", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		const secret = "i18n_sk_test_ONLY_ONCE_9f8e7d6c5b4a"
		handler := func(ctx context.Context) (Outcome, error) {
			return Outcome{
				Status:         201,
				Summary:        []byte(`{"resourceId":"key_1","resourceType":"api-key","secretRedacted":true,"state":"active"}`),
				SecretRedacted: true,
				FirstResponse:  []byte(`{"resourceId":"key_1","resourceType":"api-key","secret":"` + secret + `","state":"active"}`),
			}, nil
		}
		first, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		if first.Status != 201 || first.FirstResponse == nil {
			t.Fatalf("first result = %+v, want 201 with the one-time secret", first)
		}
		second, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("replay Do: %v", err)
		}
		if !second.Replayed || second.Status != 201 {
			t.Errorf("replay = %+v, want replayed 201", second)
		}
		if second.FirstResponse != nil {
			t.Error("replay returned a first response")
		}
		// The stored record carries only the bounded non-secret summary.
		record, err := fixture.store.Get(ctx, scope, key)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if record == nil || record.State != StateCompleted {
			t.Fatalf("record = %+v", record)
		}
		if !record.SecretRedacted {
			t.Error("stored record lacks secret_redacted")
		}
		if contains := string(record.Summary); contains == "" || stringContains(record.Summary, secret) {
			t.Errorf("stored summary must not contain the secret: %q", contains)
		}
	})
}

// TestDoSummaryContract_API008 proves oversized, non-canonical, and
// open-field summaries are rejected and follow recovery instead of being
// persisted.
func TestDoSummaryContract_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		for name, outcome := range map[string]Outcome{
			"open field":           {Status: 200, Summary: []byte(`{"resourceType":"fixture","secret":"leak"}`)},
			"non-canonical":        {Status: 200, Summary: []byte(`{ "resourceType": "fixture" }`)},
			"missing resourceType": {Status: 200, Summary: []byte(`{"state":"done"}`)},
			"failure missing":      {Status: 409, Summary: []byte(`{"resourceType":"fixture"}`)},
			"oversized":            {Status: 200, Summary: []byte(`{"resourceId":"` + string(make([]byte, 5000)) + `","resourceType":"fixture"}`)},
			"marker missing":       {Status: 200, Summary: []byte(`{"resourceType":"fixture"}`), SecretRedacted: true},
		} {
			scope := testScope("user:u1", "createWidget", "application:acme")
			key := fixture.nextKey(t)
			request, err := NewRequest(scope, key, testPayloadHash(name))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			_, err = fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				return outcome, nil
			})
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Code != "idempotency_recovery_required" {
				t.Errorf("%s: error = %v, want idempotency_recovery_required", name, err)
			}
			record, getErr := fixture.store.Get(ctx, scope, key)
			if getErr != nil {
				t.Fatalf("Get: %v", getErr)
			}
			if record != nil && record.State == StateCompleted {
				t.Errorf("%s: invalid outcome was persisted as completed", name)
			}
		}
	})
}

// TestDoExpiryAndCleanup_API008 proves the 410 boundary: expiry derives from
// the ULID timestamp with an inclusive now >= expiry boundary, applies even
// after cleanup removed the record, and never re-executes the handler.
func TestDoExpiryAndCleanup_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		executed := false
		handler := func(ctx context.Context) (Outcome, error) {
			executed = true
			return okOutcome("w1"), nil
		}
		if _, err := fixture.service.Do(ctx, request, handler); err != nil {
			t.Fatalf("first Do: %v", err)
		}
		// Advance to exactly the expiry instant: now >= expiry is expired.
		keyULID, err := ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.service.Policy().ExpiryAt(keyULID)
		fixture.clock.Set(expiry)
		executed = false
		_, err = fixture.service.Do(ctx, request, handler)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
			t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
		}
		if !errors.Is(err, ErrExpired) {
			t.Errorf("expiry error = %v, want ErrExpired", err)
		}
		if executed {
			t.Error("handler executed at the expiry boundary")
		}
		// Cleanup removes the record; the expired key still returns 410 from
		// the ULID timestamp and is never silently re-executed.
		removed, err := fixture.store.CleanupExpired(ctx, expiry)
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if removed != 1 {
			t.Errorf("cleanup removed %d records, want 1", removed)
		}
		if count := fixture.countRecords(t); count != 0 {
			t.Errorf("records after cleanup = %d, want 0", count)
		}
		_, err = fixture.service.Do(ctx, request, handler)
		if !errors.As(err, &contractErr) || contractErr.Status != 410 {
			t.Errorf("post-cleanup error = %v, want 410", err)
		}
		if executed {
			t.Error("handler executed after cleanup; expired keys must never re-execute")
		}
	})
}

// TestCleanupExpiredVariableWidthTimestamp_API008 reproduces the P2-001
// review round-1 F4 premature-deletion scenario: RFC3339Nano trims trailing
// fractional zeros, so a record expiring at "...05.5Z" (22 chars) sorts
// BEFORE "...05Z" (20 chars) lexicographically because '.' < 'Z'. A SQL
// `expires_at <= now` delete with now exactly on a second boundary would
// remove a record that expires half a second in the FUTURE — re-executing a
// mutation whose idempotency record was destroyed. The fix compares expiry in
// Go on parsed timestamps (the P1-004 review F2 pattern), so the record
// survives until its true expiry.
func TestCleanupExpiredVariableWidthTimestamp_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()

		// now lands exactly on a second boundary: RFC3339Nano renders it
		// without a fractional component ("...05Z", 20 chars).
		now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		// The record expires 500ms LATER: RFC3339Nano renders "...05.5Z"
		// (22 chars). Chronologically expires_at > now; lexicographically
		// "...05.5Z" < "...05Z" because '.' (0x2E) < 'Z' (0x5A).
		expiresAt := now.Add(500 * time.Millisecond)

		if got := formatTimestamp(now); got != "2026-01-02T03:04:05Z" {
			t.Fatalf("formatTimestamp(now) = %q, want %q (no fraction)", got, "2026-01-02T03:04:05Z")
		}
		if got := formatTimestamp(expiresAt); got != "2026-01-02T03:04:05.5Z" {
			t.Fatalf("formatTimestamp(expiresAt) = %q, want %q (trimmed fraction)", got, "2026-01-02T03:04:05.5Z")
		}
		// Prove the lexicographic hazard this test guards against.
		if !(formatTimestamp(expiresAt) < formatTimestamp(now)) {
			t.Fatalf("test setup invalid: %q should sort before %q lexicographically",
				formatTimestamp(expiresAt), formatTimestamp(now))
		}

		// Insert a running record whose expires_at is in the future relative
		// to now but sorts before now as TEXT.
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		won, err := fixture.store.InsertRunning(ctx, &Record{
			Scope:       scope,
			KeyText:     key,
			PayloadHash: testPayloadHash("payload"),
			State:       StateRunning,
			CreatedAt:   now.Add(-time.Hour),
			ExpiresAt:   expiresAt,
		})
		if err != nil {
			t.Fatalf("InsertRunning: %v", err)
		}
		if !won {
			t.Fatal("InsertRunning lost the leader election")
		}

		// Cleanup at now must NOT remove the record: it expires 500ms in the
		// future. The old SQL `expires_at <= now` delete removed it because
		// "...05.5Z" < "...05Z" lexicographically.
		removed, err := fixture.store.CleanupExpired(ctx, now)
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if removed != 0 {
			t.Errorf("CleanupExpired removed %d records, want 0 (record expires 500ms in the future)", removed)
		}
		if count := fixture.countRecords(t); count != 1 {
			t.Errorf("records after cleanup = %d, want 1 (unexpired record must survive)", count)
		}

		// Once now reaches the true expiry, cleanup removes it.
		removed, err = fixture.store.CleanupExpired(ctx, expiresAt)
		if err != nil {
			t.Fatalf("CleanupExpired at expiry: %v", err)
		}
		if removed != 1 {
			t.Errorf("CleanupExpired at expiry removed %d records, want 1", removed)
		}
	})
}

// TestDoClockSkew_API008 proves future ULIDs over 300 seconds are rejected
// with 400 idempotency_clock_skew while past timestamps follow normal expiry.
func TestDoClockSkew_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		// A ULID 301 seconds in the future.
		future, err := NewULID(fixture.clock.Now().Add(301*time.Second).UnixMilli(), [10]byte{1})
		if err != nil {
			t.Fatalf("NewULID: %v", err)
		}
		request, err := NewRequest(scope, future.String(), testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		_, err = fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return okOutcome("w1"), nil
		})
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "idempotency_clock_skew" {
			t.Errorf("skew error = %v, want 400 idempotency_clock_skew", err)
		}
		// Exactly 300 seconds is accepted.
		exact, err := NewULID(fixture.clock.Now().Add(300*time.Second).UnixMilli(), [10]byte{2})
		if err != nil {
			t.Fatalf("NewULID: %v", err)
		}
		request, err = NewRequest(scope, exact.String(), testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if _, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return okOutcome("w1"), nil
		}); err != nil {
			t.Errorf("exact 300s skew must be accepted: %v", err)
		}
	})
}

// TestDoWaitTimeout_API008 proves a waiter still blocked after the configured
// single-flight wait receives 503 idempotency_wait_timeout with Retry-After: 1,
// and its retry joins or replays the same record.
func TestDoWaitTimeout_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		release := make(chan struct{})
		leaderDone := make(chan error, 1)
		go func() {
			_, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				<-release
				return okOutcome("w1"), nil
			})
			leaderDone <- err
		}()
		// Wait until the leader holds the durable running record.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			record, err := fixture.store.Get(ctx, scope, key)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if record != nil && record.State == StateRunning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The waiter blocks; advancing the manual clock past the 30s wait
		// releases the sleep timer and the waiter times out.
		waiterDone := make(chan error, 1)
		go func() {
			_, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
				return okOutcome("never"), nil
			})
			waiterDone <- err
		}()
		waitDeadline := time.Now().Add(10 * time.Second)
		for fixture.service.WaiterCount() < 1 && time.Now().Before(waitDeadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if fixture.service.WaiterCount() != 1 {
			t.Fatal("waiter did not join the single-flight wait")
		}
		// Round-3 Tests minor 3 (pre-existing flake): the service increments its
		// waiter count BEFORE the wait-timer goroutine arms against the manual
		// clock (waitForCall does waiters++ then spawns the sleep goroutine).
		// ManualClock.Sleep computes its deadline from the clock value at the
		// moment it registers, so advancing the clock on WaiterCount alone can
		// race the timer arming: the timer would read the already-advanced clock
		// and never fire, deadlocking <-waiterDone under CPU starvation. Wait
		// until the clock actually has a registered sleeper — proving the timer
		// is armed against the pre-advance time — before advancing the clock.
		sleepDeadline := time.Now().Add(10 * time.Second)
		for fixture.clock.SleeperCount() < 1 && time.Now().Before(sleepDeadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if fixture.clock.SleeperCount() < 1 {
			t.Fatal("waiter sleep timer was not armed against the manual clock")
		}
		fixture.clock.Set(fixture.clock.Now().Add(DefaultSingleFlightWait + time.Second))
		err = <-waiterDone
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 503 || contractErr.Code != "idempotency_wait_timeout" {
			t.Errorf("wait error = %v, want 503 idempotency_wait_timeout", err)
		}
		if contractErr != nil && contractErr.RetryAfterSeconds != WaitTimeoutRetryAfterSeconds {
			t.Errorf("Retry-After = %d, want %d", contractErr.RetryAfterSeconds, WaitTimeoutRetryAfterSeconds)
		}
		// The leader completes; the waiter's retry replays the same record.
		close(release)
		if err := <-leaderDone; err != nil {
			t.Fatalf("leader: %v", err)
		}
		result, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return okOutcome("never"), nil
		})
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if !result.Replayed {
			t.Error("retry after wait timeout did not replay the completed record")
		}
	})
}

// TestDoRecordedFailureReplay_API008 proves a known domain failure (for
// example a 409) is recorded as the final outcome and replayed, so a retry
// does not repeat it (ADR-0011 section 4).
func TestDoRecordedFailureReplay_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "applyExactReplace", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		var executions int64
		handler := func(ctx context.Context) (Outcome, error) {
			atomic.AddInt64(&executions, 1)
			return Outcome{
				Status:  409,
				Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","state":"stale"}`),
				Failure: &Failure{Code: "revision_conflict", Retryable: false},
			}, nil
		}
		first, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		if first.Status != 409 || first.Replayed {
			t.Fatalf("first = %+v, want first-execution 409", first)
		}
		second, err := fixture.service.Do(ctx, request, handler)
		if err != nil {
			t.Fatalf("replay Do: %v", err)
		}
		if !second.Replayed || second.Status != 409 {
			t.Errorf("replay = %+v, want replayed 409", second)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want 1 (recorded failure must not repeat)", executions)
		}
		record, err := fixture.store.Get(ctx, scope, key)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if record.FailureCode != "revision_conflict" {
			t.Errorf("recorded failure code = %q, want revision_conflict", record.FailureCode)
		}
	})
}

// TestDoJobResultExpiry_API008 proves the TR-007 boundary mechanics the
// primitive owns: at or after job-result expiry but before idempotency
// expiry the replay returns resultExpired=true; the 410 branch takes
// precedence at equal instants.
func TestDoJobResultExpiry_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "startTranslationJob", "application:acme")
		key := fixture.nextKey(t)
		request, err := NewRequest(scope, key, testPayloadHash("payload"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		jobCreatedAt := fixture.clock.Now()
		_, err = fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return Outcome{
				Status:       202,
				Summary:      []byte(`{"resourceId":"job_1","resourceType":"job","state":"queued"}`),
				JobCreatedAt: &jobCreatedAt,
			}, nil
		})
		if err != nil {
			t.Fatalf("first Do: %v", err)
		}
		keyULID, err := ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		// At job-result expiry but before idempotency expiry: resultExpired.
		fixture.clock.Set(jobCreatedAt.Add(fixture.service.Policy().JobResultRetention))
		result, err := fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return okOutcome("never"), nil
		})
		if err != nil {
			t.Fatalf("job-expiry replay: %v", err)
		}
		if !result.Replayed || !result.ResultExpired {
			t.Errorf("result = %+v, want replayed with resultExpired=true", result)
		}
		// At idempotency expiry: 410, no execution.
		fixture.clock.Set(fixture.service.Policy().ExpiryAt(keyULID))
		_, err = fixture.service.Do(ctx, request, func(ctx context.Context) (Outcome, error) {
			return okOutcome("never"), nil
		})
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 410 {
			t.Errorf("idempotency-expiry error = %v, want 410", err)
		}
	})
}

// stringContains reports whether the summary contains the secret substring.
func stringContains(summary, secret string) bool {
	return len(secret) > 0 && len(summary) >= len(secret) && indexOf(summary, secret) >= 0
}

func indexOf(value, substr string) int {
	for i := 0; i+len(substr) <= len(value); i++ {
		if value[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// TestFollowExistingRunningRecordReRead_MAJOR2 proves the P2-001 round-2
// MAJOR-2 fix: when execute reads a StateRunning record and the local owner
// commits + releases its in-flight entry BEFORE followExisting checks the
// in-flight map, the follower must re-read the record and serve the completed
// replay — not spuriously return 503 recovery_required while the leader
// returned 200 and the completed record exists.
//
// The test is deterministic: it reads the running record, completes it
// (simulating the leader finishing in the TOCTOU window), then calls
// followExisting with the STALE running snapshot and no in-flight owner.
func TestFollowExistingRunningRecordReRead_MAJOR2(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		payloadHash := testPayloadHash("payload")

		// Insert a running record (the leader's InsertRunning).
		keyULID, err := ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.service.Policy().ExpiryAt(keyULID)
		won, err := fixture.store.InsertRunning(ctx, &Record{
			Scope:       scope,
			KeyText:     key,
			PayloadHash: payloadHash,
			State:       StateRunning,
			CreatedAt:   fixture.clock.Now(),
			ExpiresAt:   expiry,
		})
		if err != nil {
			t.Fatalf("InsertRunning: %v", err)
		}
		if !won {
			t.Fatal("InsertRunning lost the leader election")
		}

		// execute reads the record — this is the STALE snapshot that
		// followExisting will receive.
		stale, err := fixture.store.Get(ctx, scope, key)
		if err != nil {
			t.Fatalf("Get (stale read): %v", err)
		}
		if stale == nil || stale.State != StateRunning {
			t.Fatalf("stale record = %+v, want StateRunning", stale)
		}

		// The leader commits the completed record and releases its in-flight
		// entry — all inside the TOCTOU window between execute's read and
		// followExisting's in-flight check.
		outcome := okOutcome("w1")
		if err := fixture.store.Complete(ctx, scope, key, outcome, fixture.clock.Now()); err != nil {
			t.Fatalf("Complete: %v", err)
		}

		// followExisting receives the STALE running snapshot. There is no
		// in-flight owner (the leader already released). The MAJOR-2 fix
		// re-reads the record, finds it completed, and serves the replay.
		request := Request{Scope: scope, KeyText: key, PayloadHash: payloadHash}
		result, done, err := fixture.service.followExisting(ctx, request, keyULID, stale, fixture.clock.Now())
		if err != nil {
			t.Fatalf("followExisting: %v (want nil — replay, not 503 recovery_required)", err)
		}
		if !done {
			t.Fatal("followExisting done = false, want true (replay is terminal)")
		}
		if !result.Replayed {
			t.Error("result.Replayed = false, want true (completed record re-read)")
		}
		if result.Status != http.StatusOK {
			t.Errorf("result.Status = %d, want 200", result.Status)
		}
	})
}

// TestFollowExistingOrphanedRunningRecord_MAJOR2 proves the MAJOR-2 fix does
// NOT mask genuinely orphaned running records: a still-Running record with no
// local owner and no concurrent completion must still return 503
// recovery_required (a crashed previous run is never automatically
// re-executed, ADR-0019 section 2).
func TestFollowExistingOrphanedRunningRecord_MAJOR2(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		ctx := context.Background()
		scope := testScope("user:u1", "createWidget", "application:acme")
		key := fixture.nextKey(t)
		payloadHash := testPayloadHash("payload")

		keyULID, err := ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.service.Policy().ExpiryAt(keyULID)
		won, err := fixture.store.InsertRunning(ctx, &Record{
			Scope:       scope,
			KeyText:     key,
			PayloadHash: payloadHash,
			State:       StateRunning,
			CreatedAt:   fixture.clock.Now(),
			ExpiresAt:   expiry,
		})
		if err != nil {
			t.Fatalf("InsertRunning: %v", err)
		}
		if !won {
			t.Fatal("InsertRunning lost the leader election")
		}

		// Read the running record. No completion happens — this record is
		// genuinely orphaned (the leader crashed).
		stale, err := fixture.store.Get(ctx, scope, key)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if stale == nil || stale.State != StateRunning {
			t.Fatalf("record = %+v, want StateRunning", stale)
		}

		request := Request{Scope: scope, KeyText: key, PayloadHash: payloadHash}
		_, done, err := fixture.service.followExisting(ctx, request, keyULID, stale, fixture.clock.Now())
		if !done {
			t.Fatal("followExisting done = false, want true")
		}
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != http.StatusServiceUnavailable ||
			contractErr.Code != "idempotency_recovery_required" {
			t.Errorf("followExisting error = %v, want 503 idempotency_recovery_required", err)
		}
		if !errors.Is(err, ErrRecoveryRequired) {
			t.Errorf("followExisting error = %v, want ErrRecoveryRequired", err)
		}
	})
}
