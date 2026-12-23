package receipts

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file adds the P4-003 integration regression net composing the
// internal/receipts primitive with the shared API-008 idempotency primitive
// (internal/idempotency, P2-001) over the real schema on both backends. It
// proves the ADR-0011 section 3/5 ordering rules for receipt flows:
//
//   - the completed-record lookup happens BEFORE stale receipt/revision
//     checks, so an own-commit retry replays the original result even after
//     the receipt's fixed 900-second validity has passed and its own commit
//     advanced the bound revision;
//   - the same key with a different canonical payload hash is 409
//     idempotency_payload_mismatch and never executes or consumes a receipt;
//   - concurrent same-key retries single-flight: exactly one execution
//     consumes the receipt, every other caller replays;
//   - at or after idempotency expiry (ULID timestamp + 400-day default
//     retention) the key returns 410 idempotency_key_expired without
//     re-execution, even after cleanup removed the record;
//   - the 400-day record retention never extends the fixed 900-second
//     receipt validity: a fresh ULID presenting a retained-but-expired
//     receipt is 409 receipt_expired.
//
// The comprehensive dual-backend acceptance evidence lives in the
// conformance suite (`make conformance SUITE=diff_receipts` and `make
// security SUITE=diff_receipts`).

// integrationFixture bundles the receipts service and the idempotency
// service over one leg database, sharing one manual clock and one
// deterministic ULID generator so validity, retention, and expiry are
// controllable.
type integrationFixture struct {
	handle   *contract.Handle
	clock    *testutil.ManualClock
	ulids    *testutil.DeterministicULIDGenerator
	receipts *Service
	idem     *idempotency.Service
}

func newIntegrationFixture(t *testing.T, handle *contract.Handle, tokens ...string) *integrationFixture {
	t.Helper()
	clock := newManualClock()
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	receiptService, err := NewService(handle.DB, handle.Backend,
		WithServiceClock(clock.Now),
		WithServiceTokenGenerator(deterministicTokenGenerator(tokens...)))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	idemService, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now),
		idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	return &integrationFixture{
		handle:   handle,
		clock:    clock,
		ulids:    ulids,
		receipts: receiptService,
		idem:     idemService,
	}
}

func (f *integrationFixture) nextKey(t *testing.T) string {
	t.Helper()
	key, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

// copyBinding builds the binding a copy preview issuance binds: the APPLY
// operation it authorizes (exact operation binding, P4-003 ruling /
// ADR-0053; ADR-0016 wording), source and target, scope, revisions, and the
// change-set hash.
func copyBinding() Binding {
	return Binding{
		Operation:                 OperationApplyCopy,
		ApplicationSlug:           "acme",
		TargetEnvironment:         "prod",
		SourceEnvironment:         "dev",
		ScopeNamespaces:           []string{"admin", "app"},
		ScopeLocales:              []string{"en", "de"},
		TargetContentRevision:     "42",
		SourceContentRevision:     "7",
		NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
		StructureRevision:         "5",
		ChangeSetHash:             "sha256:" + strings.Repeat("a", 64),
		ChangeCounts:              ChangeCounts{CreatedKeys: 1, CreatedValues: 2},
	}
}

// copyApplyRequest builds the API-008 request for one copy apply presenting
// one receipt token. Per ADR-0011 section 2 the exact receipt token is
// hashed into the canonical envelope under "receipt", so changing receipts
// changes the payload hash.
func copyApplyRequest(t *testing.T, key, token string) idempotency.Request {
	t.Helper()
	scope := idempotency.Scope{
		Subject:          "user:u1",
		Operation:        OperationApplyCopy,
		ApplicationScope: "application:acme",
	}
	hash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        scope.Operation,
		ApplicationScope: scope.ApplicationScope,
		Target: idempotency.Target{
			Method: "POST",
			// The registered OpenAPI route template (ruling 1: the
			// registry wins) — copy-previous:apply.
			Route:  "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
			Path:   map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
			Query:  map[string][]string{},
		},
		Body:    idempotency.NoBody(),
		Receipt: token,
	})
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	request, err := idempotency.NewRequest(scope, key, hash)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return request
}

// seedRevisionCounter creates the fixture table standing in for the target
// environment's content revision — the domain state a copy apply revalidates
// and advances.
func seedRevisionCounter(t *testing.T, f *integrationFixture) {
	t.Helper()
	bg := context.Background()
	if _, err := f.handle.DB.ExecContext(bg, "CREATE TABLE fixture_target_revision (id INTEGER PRIMARY KEY, revision TEXT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	if _, err := f.handle.DB.ExecContext(bg, "INSERT INTO fixture_target_revision (id, revision) VALUES (1, '42')"); err != nil {
		t.Fatalf("seed fixture revision: %v", err)
	}
}

// readCurrentRevision reads the fixture target content revision inside the
// apply transaction. It returns an error rather than failing the test so
// the handler can propagate it from any goroutine.
func readCurrentRevision(tx *sql.Tx) (string, error) {
	var revision string
	if err := tx.QueryRowContext(context.Background(), "SELECT revision FROM fixture_target_revision WHERE id = 1").Scan(&revision); err != nil {
		return "", err
	}
	return revision, nil
}

// makeApplyHandler builds the simulated first-time copy-apply handler: it
// revalidates the receipt INSIDE the apply transaction against the CURRENT
// fixture revision (so a re-execution after the own commit would look
// stale), advances the revision on success (the own commit), and maps a
// known receipt rejection to a recorded failure outcome (ADR-0011 section
// 4). The execution counter proves how often the handler actually ran.
func makeApplyHandler(f *integrationFixture, token string, executions *int64) idempotency.TxHandler {
	return func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		atomic.AddInt64(executions, 1)
		currentRevision, err := readCurrentRevision(tx)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		current := Validation{
			Operation:                 OperationApplyCopy,
			ApplicationSlug:           "acme",
			TargetEnvironment:         "prod",
			SourceEnvironment:         "dev",
			ScopeNamespaces:           []string{"admin", "app"},
			ScopeLocales:              []string{"en", "de"},
			TargetContentRevision:     currentRevision,
			SourceContentRevision:     "7",
			NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
			StructureRevision:         "5",
			ChangeSetHash:             "sha256:" + strings.Repeat("a", 64),
			// Ruling 3: the bounded change counts are enforced at
			// consumption — must match copyBinding()'s counts.
			ChangeCounts: ChangeCounts{CreatedKeys: 1, CreatedValues: 2},
		}
		if _, err := f.receipts.Validate(txCtx, tx, token, current); err != nil {
			var receiptErr *Error
			if errors.As(err, &receiptErr) {
				// Known domain rejection before any domain write: record the
				// failure outcome so a retry replays it (ADR-0011 section 4).
				return idempotency.Outcome{
					Status:  receiptErr.Status,
					Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","state":"rejected"}`),
					Failure: &idempotency.Failure{Code: receiptErr.Code},
				}, nil
			}
			return idempotency.Outcome{}, err
		}
		// The own commit: the apply advances the target content revision in
		// the same transaction as the receipt consumption and the completed
		// idempotency record.
		if _, err := tx.ExecContext(txCtx, "UPDATE fixture_target_revision SET revision = '43' WHERE id = 1"); err != nil {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{
			Status:  200,
			Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","revisionVector":{"contentRevision":"43"},"state":"replaced"}`),
		}, nil
	}
}

// TestCompletedReplayPrecedesReceiptStaleChecks proves the ADR-0011
// section 3 step 4 ordering for receipt flows on both backends: the
// completed-record lookup happens BEFORE stale receipt/revision checks, so
// an own-commit retry replays the original result even after the receipt's
// fixed 900-second validity passed and its own commit advanced the bound
// revision — while a fresh ULID presenting the same retained-but-expired
// receipt is 409 receipt_expired.
func TestCompletedReplayPrecedesReceiptStaleChecks(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		token := validTestToken("R")
		fixture := newIntegrationFixture(t, handle, token)
		bg := context.Background()
		seedRevisionCounter(t, fixture)

		if _, err := fixture.receipts.Issue(bg, copyBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		key := fixture.nextKey(t)
		request := copyApplyRequest(t, key, token)
		var executions int64
		handler := makeApplyHandler(fixture, token, &executions)

		// First-time apply: validates the receipt, consumes it, advances the
		// revision 42→43, and commits the completed record — all in ONE
		// transaction.
		first, err := fixture.idem.DoTx(bg, request, handler)
		if err != nil {
			t.Fatalf("first DoTx: %v", err)
		}
		if first.Replayed || first.Status != 200 {
			t.Fatalf("first = %+v, want first-execution 200", first)
		}
		if executions != 1 {
			t.Fatalf("executions = %d, want 1", executions)
		}

		// Advance past the receipt's fixed 900-second validity but well
		// within the 400-day idempotency retention. The receipt is now
		// expired AND consumed AND the bound revision 42 was advanced to 43
		// by the apply's own commit — every stale check would fire on a
		// first-time execution.
		fixture.clock.Advance(Validity + time.Minute)

		// The same-key retry must REPLAY the original result: the completed
		// record lookup precedes every receipt/revision stale check.
		second, err := fixture.idem.DoTx(bg, request, handler)
		if err != nil {
			t.Fatalf("retry DoTx: %v", err)
		}
		if !second.Replayed || second.Status != 200 {
			t.Errorf("retry = %+v, want replayed 200", second)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want exactly 1 (own-commit retry must not re-execute)", executions)
		}

		// A FRESH ULID presenting the same retained-but-expired receipt is a
		// first-time execution: 409 receipt_expired, recorded as the known
		// failure outcome. Record retention never extends validity.
		freshKey := fixture.nextKey(t)
		freshRequest := copyApplyRequest(t, freshKey, token)
		fresh, err := fixture.idem.DoTx(bg, freshRequest, handler)
		if err != nil {
			t.Fatalf("fresh-key DoTx: %v", err)
		}
		if fresh.Status != 409 || fresh.Record.FailureCode != "receipt_expired" {
			t.Errorf("fresh-key result = %+v, want recorded 409 receipt_expired", fresh)
		}
		if executions != 2 {
			t.Errorf("executions = %d, want 2 (the fresh key executed once and was rejected)", executions)
		}
		// The metadata row is still retained (400-day retention) — the
		// rejection derives from the stored timestamps, not row absence.
		record, err := fixture.receipts.Lookup(bg, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if record == nil {
			t.Error("receipt metadata row was removed; retention should preserve it")
		}
	})
}

// TestConcurrentRetriesSingleFlightWithReceipt proves concurrent same-key
// retries single-flight on both backends: exactly one execution validates
// and consumes the receipt, every other caller waits and replays the
// original result.
func TestConcurrentRetriesSingleFlightWithReceipt(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		token := validTestToken("S")
		fixture := newIntegrationFixture(t, handle, token)
		bg := context.Background()
		seedRevisionCounter(t, fixture)

		if _, err := fixture.receipts.Issue(bg, copyBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		key := fixture.nextKey(t)
		request := copyApplyRequest(t, key, token)

		const callers = 8
		release := make(chan struct{})
		var executions int64
		var replays int64
		var failures int64
		apply := makeApplyHandler(fixture, token, &executions)
		// The leader blocks before doing any work so every other caller
		// piles up as a single-flight waiter; the execution counter inside
		// apply proves exactly one execution runs.
		handler := func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
			<-release
			return apply(txCtx, tx)
		}
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				result, err := fixture.idem.DoTx(bg, request, handler)
				if err != nil {
					atomic.AddInt64(&failures, 1)
					t.Errorf("DoTx: %v", err)
					return
				}
				if result.Replayed {
					atomic.AddInt64(&replays, 1)
				}
			}()
		}
		deadline := time.Now().Add(15 * time.Second)
		for fixture.idem.WaiterCount() < callers-1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := fixture.idem.WaiterCount(); got != callers-1 {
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
		// The receipt was consumed exactly once, by the single execution.
		record, err := fixture.receipts.Lookup(bg, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if record == nil || record.ConsumedAt == nil {
			t.Errorf("receipt record = %+v, want consumed exactly once", record)
		}
	})
}

// TestPayloadMismatchNeverExecutesOrConsumes proves the same scoped key
// with a different canonical payload hash (here: a different receipt token,
// which ADR-0011 section 2 hashes into the envelope) returns 409
// idempotency_payload_mismatch, never executes, and never consumes the
// original receipt.
func TestPayloadMismatchNeverExecutesOrConsumes(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		token := validTestToken("T")
		otherToken := validTestToken("U")
		fixture := newIntegrationFixture(t, handle, token, otherToken)
		bg := context.Background()
		seedRevisionCounter(t, fixture)

		if _, err := fixture.receipts.Issue(bg, copyBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		key := fixture.nextKey(t)
		request := copyApplyRequest(t, key, token)
		var executions int64
		handler := makeApplyHandler(fixture, token, &executions)
		if _, err := fixture.idem.DoTx(bg, request, handler); err != nil {
			t.Fatalf("first DoTx: %v", err)
		}

		// Same key, different payload hash (a different receipt token).
		mismatched := copyApplyRequest(t, key, otherToken)
		_, err := fixture.idem.DoTx(bg, mismatched, handler)
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("error = %v, want 409 idempotency_payload_mismatch", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want 1 (mismatch must never execute)", executions)
		}
	})
}

// TestIdempotencyExpiry410WithoutReexecution proves that at or after
// idempotency expiry (ULID timestamp + the 400-day default retention) the
// same key returns 410 idempotency_key_expired without re-execution — even
// after cleanup removed the record — on both backends.
func TestIdempotencyExpiry410WithoutReexecution(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		token := validTestToken("V")
		fixture := newIntegrationFixture(t, handle, token)
		bg := context.Background()
		seedRevisionCounter(t, fixture)

		if _, err := fixture.receipts.Issue(bg, copyBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		key := fixture.nextKey(t)
		request := copyApplyRequest(t, key, token)
		var executions int64
		handler := makeApplyHandler(fixture, token, &executions)
		if _, err := fixture.idem.DoTx(bg, request, handler); err != nil {
			t.Fatalf("first DoTx: %v", err)
		}

		keyULID, err := idempotency.ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.idem.Policy().ExpiryAt(keyULID)
		// One instant before the boundary still replays.
		fixture.clock.Set(expiry.Add(-time.Millisecond))
		before, err := fixture.idem.DoTx(bg, request, handler)
		if err != nil {
			t.Fatalf("just-before-expiry DoTx: %v", err)
		}
		if !before.Replayed {
			t.Errorf("just before expiry = %+v, want replay", before)
		}
		// Exactly at the boundary: 410, no re-execution.
		fixture.clock.Set(expiry)
		_, err = fixture.idem.DoTx(bg, request, handler)
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
			t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d, want 1 (expiry must not re-execute)", executions)
		}
		// Cleanup removes the record; the expired key still returns 410 from
		// the ULID timestamp and is never silently re-executed.
		removed, err := fixture.idem.Store().CleanupExpired(bg, expiry)
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if removed != 1 {
			t.Errorf("cleanup removed %d, want 1", removed)
		}
		_, err = fixture.idem.DoTx(bg, request, handler)
		if !errors.As(err, &contractErr) || contractErr.Status != 410 {
			t.Errorf("post-cleanup error = %v, want 410", err)
		}
		if executions != 1 {
			t.Errorf("executions = %d after cleanup, want 1 (expired keys never re-execute)", executions)
		}
	})
}

// TestRetentionNeverExtendsReceiptValidity proves on both backends that the
// 400-day default metadata retention never extends the fixed 900-second
// receipt validity: long after expiry the metadata row is still retained,
// yet a fresh first-time consumption is 409 receipt_expired derived from
// the stored timestamps.
func TestRetentionNeverExtendsReceiptValidity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		token := validTestToken("W")
		fixture := newIntegrationFixture(t, handle, token)
		bg := context.Background()
		seedRevisionCounter(t, fixture)

		if _, err := fixture.receipts.Issue(bg, copyBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		// Advance far past the 15-minute validity but well within the
		// 400-day record-retention window.
		fixture.clock.Advance(400 * 24 * time.Hour)

		// The metadata row still exists...
		record, err := fixture.receipts.Lookup(bg, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if record == nil {
			t.Fatal("metadata row was removed; retention should preserve it")
		}

		// ...but a fresh first-time consumption is 409 receipt_expired, not
		// a success and not a 400 unknown-token: validity derives from the
		// stored issued_at/expires_at, never from retention.
		key := fixture.nextKey(t)
		request := copyApplyRequest(t, key, token)
		var executions int64
		result, err := fixture.idem.DoTx(bg, request, makeApplyHandler(fixture, token, &executions))
		if err != nil {
			t.Fatalf("DoTx: %v", err)
		}
		if result.Status != 409 || result.Record.FailureCode != "receipt_expired" {
			t.Errorf("result = %+v, want recorded 409 receipt_expired", result)
		}
	})
}
