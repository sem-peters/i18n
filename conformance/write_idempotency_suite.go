package conformance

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
)

// WriteIdempotencySuite is the executable mapping for
// `make conformance SUITE=write_idempotency` (implementation plan P2-001,
// REQ API-008). It runs the shared durable API-008 primitive against the
// real production migrations (migration 0009) on every selected backend leg:
// concurrent single-flight replay, payload-mismatch 409, own-commit retry
// (completed-record lookup before stale checks), secret redaction, scope
// isolation, clock skew, recovery_required without re-execution, recorded
// failure replay, retention policy validation, and expiry 410 without
// re-execution — including after cleanup removed the record.
func WriteIdempotencySuite() Suite {
	return Suite{
		Name: "write_idempotency",
		Cases: []Case{
			{Name: "concurrent_single_flight", Requirements: []string{"API-008"}, Run: writeIdempotencyConcurrentSingleFlight},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: writeIdempotencyPayloadMismatch},
			{Name: "own_commit_retry", Requirements: []string{"API-008"}, Run: writeIdempotencyOwnCommitRetry},
			{Name: "secret_redaction", Requirements: []string{"API-008"}, Run: writeIdempotencySecretRedaction},
			{Name: "scope_isolation", Requirements: []string{"API-008"}, Run: writeIdempotencyScopeIsolation},
			{Name: "clock_skew_400", Requirements: []string{"API-008"}, Run: writeIdempotencyClockSkew},
			{Name: "recovery_required_no_reexecution", Requirements: []string{"API-008"}, Run: writeIdempotencyRecoveryRequired},
			{Name: "recorded_failure_replay", Requirements: []string{"API-008"}, Run: writeIdempotencyRecordedFailureReplay},
			{Name: "retention_policy_validation", Requirements: []string{"API-008"}, Run: writeIdempotencyRetentionValidation},
			{Name: "expiry_410_no_reexecution", Requirements: []string{"API-008"}, Run: writeIdempotencyExpiryNoReexecution},
		},
	}
}

// idemScope builds a valid test scope.
func idemScope(subject, operation, applicationScope string) idempotency.Scope {
	return idempotency.Scope{Subject: subject, Operation: operation, ApplicationScope: applicationScope}
}

// idemRequest builds a valid request with a deterministic payload hash.
func idemRequest(t *testing.T, scope idempotency.Scope, key, payloadSeed string) idempotency.Request {
	t.Helper()
	hash, err := idempotency.HashNoBodyEnvelope(scope.Operation, scope.ApplicationScope, "POST", "/v1/fixtures/"+scope.Operation, nil, map[string][]string{"seed": {payloadSeed}})
	if err != nil {
		t.Fatalf("HashNoBodyEnvelope: %v", err)
	}
	request, err := idempotency.NewRequest(scope, key, hash)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return request
}

// idemOutcome builds a minimal valid success outcome.
func idemOutcome(resourceID string) idempotency.Outcome {
	return idempotency.Outcome{
		Status:  200,
		Summary: []byte(`{"resourceId":"` + resourceID + `","resourceType":"fixture","state":"done"}`),
	}
}

// writeIdempotencyConcurrentSingleFlight proves concurrent same-key callers
// single-flight on the leg backend: exactly one execution; every other
// caller waits and replays the original result.
func writeIdempotencyConcurrentSingleFlight(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "createWidget", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")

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
			result, err := fixture.idem.Do(bg, request, func(ctx context.Context) (idempotency.Outcome, error) {
				atomic.AddInt64(&executions, 1)
				<-release
				return idemOutcome("w1"), nil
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
}

// writeIdempotencyPayloadMismatch proves the same scoped key with a
// different canonical payload hash returns 409 idempotency_payload_mismatch
// and never executes.
func writeIdempotencyPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "createWidget", "application:acme")
	key := ctx.NextULID().String()
	first := idemRequest(t, scope, key, "payload-a")
	if _, err := fixture.idem.Do(bg, first, func(ctx context.Context) (idempotency.Outcome, error) {
		return idemOutcome("w1"), nil
	}); err != nil {
		t.Fatalf("first Do: %v", err)
	}
	second := idemRequest(t, scope, key, "payload-b")
	executed := false
	_, err := fixture.idem.Do(bg, second, func(ctx context.Context) (idempotency.Outcome, error) {
		executed = true
		return idemOutcome("w2"), nil
	})
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("error = %v, want 409 idempotency_payload_mismatch", err)
	}
	if executed {
		t.Error("handler executed on payload mismatch")
	}
}

// writeIdempotencyOwnCommitRetry proves the completed-record lookup happens
// BEFORE domain staleness checks on the leg backend: the handler commits a
// revision bump and the completed record in ONE transaction (DoTx); the
// same-key retry replays without re-executing even though the handler's own
// commit advanced the revision it would now reject as stale.
func writeIdempotencyOwnCommitRetry(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	if _, err := ctx.DB.ExecContext(bg, "CREATE TABLE fixture_counter (id INTEGER PRIMARY KEY, revision BIGINT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	if _, err := ctx.DB.ExecContext(bg, "INSERT INTO fixture_counter (id, revision) VALUES (1, 42)"); err != nil {
		t.Fatalf("seed fixture: %v", err)
	}
	scope := idemScope("user:u1", "applyExactReplace", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "desired")
	var executions int64
	handler := func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		atomic.AddInt64(&executions, 1)
		var revision int64
		if err := tx.QueryRowContext(txCtx, "SELECT revision FROM fixture_counter WHERE id = 1").Scan(&revision); err != nil {
			return idempotency.Outcome{}, err
		}
		if revision != 42 {
			return idempotency.Outcome{
				Status:  409,
				Summary: []byte(`{"resourceType":"fixture"}`),
				Failure: &idempotency.Failure{Code: "revision_conflict"},
			}, nil
		}
		if _, err := tx.ExecContext(txCtx, "UPDATE fixture_counter SET revision = 43 WHERE id = 1"); err != nil {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{
			Status:  200,
			Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","revisionVector":{"contentRevision":"43"}}`),
		}, nil
	}
	first, err := fixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	if first.Replayed || first.Status != 200 {
		t.Fatalf("first = %+v", first)
	}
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
	var revision int64
	if err := ctx.DB.QueryRowContext(bg, "SELECT revision FROM fixture_counter WHERE id = 1").Scan(&revision); err != nil {
		t.Fatalf("read revision: %v", err)
	}
	if revision != 43 {
		t.Errorf("revision = %d, want 43 (no rewrite on replay)", revision)
	}
}

// writeIdempotencySecretRedaction proves a secret-producing first response
// displays the secret once while every replay returns only the non-secret
// status and summary, and the stored record never contains the secret.
func writeIdempotencySecretRedaction(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "createApiKey", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	const secret = "i18n_sk_test_ONLY_ONCE_9f8e7d6c5b4a"
	handler := func(ctx context.Context) (idempotency.Outcome, error) {
		return idempotency.Outcome{
			Status:         201,
			Summary:        []byte(`{"resourceId":"key_1","resourceType":"api-key","secretRedacted":true,"state":"active"}`),
			SecretRedacted: true,
			FirstResponse:  []byte(`{"resourceId":"key_1","resourceType":"api-key","secret":"` + secret + `","state":"active"}`),
		}, nil
	}
	first, err := fixture.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("first Do: %v", err)
	}
	if first.Status != 201 || first.FirstResponse == nil {
		t.Fatalf("first = %+v, want 201 with the one-time secret", first)
	}
	second, err := fixture.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("replay Do: %v", err)
	}
	if !second.Replayed || second.Status != 201 {
		t.Errorf("replay = %+v, want replayed 201", second)
	}
	if second.FirstResponse != nil {
		t.Error("replay returned a first response; secrets must never replay")
	}
	record, err := fixture.idem.Store().Get(bg, scope, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if record == nil || record.State != idempotency.StateCompleted {
		t.Fatalf("record = %+v", record)
	}
	if !record.SecretRedacted {
		t.Error("stored record lacks secret_redacted")
	}
	if strings.Contains(record.Summary, secret) {
		t.Error("stored summary contains the secret")
	}
}

// writeIdempotencyScopeIsolation proves the same ULID is independent across
// subjects, operations, and application scopes (ADR-0011 section 1).
func writeIdempotencyScopeIsolation(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	key := ctx.NextULID().String()
	scopes := []idempotency.Scope{
		idemScope("user:u1", "createWidget", "application:acme"),
		idemScope("user:u2", "createWidget", "application:acme"),
		idemScope("user:u1", "deleteWidget", "application:acme"),
		idemScope("user:u1", "createWidget", "application:other"),
		idemScope("user:u1", "localLogout", "instance"),
	}
	for _, scope := range scopes {
		request := idemRequest(t, scope, key, "payload")
		result, err := fixture.idem.Do(bg, request, func(ctx context.Context) (idempotency.Outcome, error) {
			return idemOutcome("w1"), nil
		})
		if err != nil {
			t.Fatalf("Do(%+v): %v", scope, err)
		}
		if result.Replayed {
			t.Errorf("Do(%+v) replayed; scopes must be independent", scope)
		}
	}
	for _, scope := range scopes {
		request := idemRequest(t, scope, key, "payload")
		result, err := fixture.idem.Do(bg, request, func(ctx context.Context) (idempotency.Outcome, error) {
			return idemOutcome("never"), nil
		})
		if err != nil {
			t.Fatalf("replay Do(%+v): %v", scope, err)
		}
		if !result.Replayed {
			t.Errorf("Do(%+v) did not replay its own record", scope)
		}
	}
}

// writeIdempotencyClockSkew proves future ULIDs over 300 seconds return 400
// idempotency_clock_skew while exactly 300 seconds is accepted.
func writeIdempotencyClockSkew(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "createWidget", "application:acme")
	future, err := idempotency.NewULID(ctx.Clock.Now().Add(301*time.Second).UnixMilli(), [10]byte{1})
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	request := idemRequest(t, scope, future.String(), "payload")
	_, err = fixture.idem.Do(bg, request, func(ctx context.Context) (idempotency.Outcome, error) {
		return idemOutcome("w1"), nil
	})
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "idempotency_clock_skew" {
		t.Errorf("skew error = %v, want 400 idempotency_clock_skew", err)
	}
	exact, err := idempotency.NewULID(ctx.Clock.Now().Add(300*time.Second).UnixMilli(), [10]byte{2})
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	request = idemRequest(t, scope, exact.String(), "payload")
	if _, err := fixture.idem.Do(bg, request, func(ctx context.Context) (idempotency.Outcome, error) {
		return idemOutcome("w1"), nil
	}); err != nil {
		t.Errorf("exact 300s skew must be accepted: %v", err)
	}
}

// writeIdempotencyRecoveryRequired proves a rolled-back domain transaction
// leaves no content and no completed record, and the uncertain outcome
// returns 503 idempotency_recovery_required without automatic re-execution.
func writeIdempotencyRecoveryRequired(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	if _, err := ctx.DB.ExecContext(bg, "CREATE TABLE fixture_rollback (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	scope := idemScope("user:u1", "createWidget", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	injected := errors.New("injected domain failure")
	_, err := fixture.idem.DoTx(bg, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		if _, err := tx.ExecContext(txCtx, "INSERT INTO fixture_rollback (id) VALUES (1)"); err != nil {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{}, injected
	})
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Code != "idempotency_recovery_required" {
		t.Fatalf("error = %v, want idempotency_recovery_required", err)
	}
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM fixture_rollback").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("fixture rows = %d, want 0 (rolled back)", count)
	}
	executed := false
	_, err = fixture.idem.DoTx(bg, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		executed = true
		return idemOutcome("w1"), nil
	})
	if !errors.As(err, &contractErr) || contractErr.Code != "idempotency_recovery_required" {
		t.Errorf("retry error = %v, want idempotency_recovery_required", err)
	}
	if executed {
		t.Error("handler re-executed after an uncertain outcome")
	}
}

// writeIdempotencyRecordedFailureReplay proves a known domain failure (409)
// is recorded as the final outcome and replayed, never repeated.
func writeIdempotencyRecordedFailureReplay(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "applyExactReplace", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	var executions int64
	handler := func(ctx context.Context) (idempotency.Outcome, error) {
		atomic.AddInt64(&executions, 1)
		return idempotency.Outcome{
			Status:  409,
			Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","state":"stale"}`),
			Failure: &idempotency.Failure{Code: "revision_conflict"},
		}, nil
	}
	first, err := fixture.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("first Do: %v", err)
	}
	if first.Status != 409 || first.Replayed {
		t.Fatalf("first = %+v, want first-execution 409", first)
	}
	second, err := fixture.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("replay Do: %v", err)
	}
	if !second.Replayed || second.Status != 409 {
		t.Errorf("replay = %+v, want replayed 409", second)
	}
	if executions != 1 {
		t.Errorf("executions = %d, want 1", executions)
	}
}

// writeIdempotencyRetentionValidation proves the ADR-0019 retention rules at
// construction: 400/30-day minima, idempotency >= jobResult (equality valid),
// and NO maximum (4,000 days valid).
func writeIdempotencyRetentionValidation(t *testing.T, ctx *Context) {
	if err := idempotency.DefaultPolicy().Validate(); err != nil {
		t.Errorf("default policy: %v", err)
	}
	equal := idempotency.DefaultPolicy()
	equal.JobResultRetention = equal.IdempotencyRetention
	if err := equal.Validate(); err != nil {
		t.Errorf("equal ordering must be valid: %v", err)
	}
	long := idempotency.DefaultPolicy()
	long.IdempotencyRetention = 4000 * 24 * time.Hour
	long.JobResultRetention = 4000 * 24 * time.Hour
	if err := long.Validate(); err != nil {
		t.Errorf("4000-day retention must be valid (no maximum): %v", err)
	}
	for name, mutate := range map[string]func(*idempotency.Policy){
		"below idempotency minimum": func(p *idempotency.Policy) { p.IdempotencyRetention = 399 * 24 * time.Hour },
		"below job minimum":         func(p *idempotency.Policy) { p.JobResultRetention = 29 * 24 * time.Hour },
		"idempotency below job":     func(p *idempotency.Policy) { p.JobResultRetention = p.IdempotencyRetention + time.Hour },
	} {
		policy := idempotency.DefaultPolicy()
		mutate(&policy)
		if err := policy.Validate(); !errors.Is(err, idempotency.ErrInvalidRetention) {
			t.Errorf("%s: error = %v, want ErrInvalidRetention", name, err)
		}
		if _, err := idempotency.NewService(ctx.DB, ctx.Backend, policy); !errors.Is(err, idempotency.ErrInvalidRetention) {
			t.Errorf("%s: NewService error = %v, want ErrInvalidRetention", name, err)
		}
	}
}

// writeIdempotencyExpiryNoReexecution proves the 410 boundary on the leg
// backend: expiry derives from the ULID timestamp with an inclusive
// now >= expiry boundary, applies even after cleanup removed the record, and
// never re-executes the handler.
func writeIdempotencyExpiryNoReexecution(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	scope := idemScope("user:u1", "createWidget", "application:acme")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	executed := false
	handler := func(ctx context.Context) (idempotency.Outcome, error) {
		executed = true
		return idemOutcome("w1"), nil
	}
	if _, err := fixture.idem.Do(bg, request, handler); err != nil {
		t.Fatalf("first Do: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)
	// One instant before the boundary still replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	if _, err := fixture.idem.Do(bg, request, handler); err != nil {
		t.Errorf("just before expiry must replay: %v", err)
	}
	// Exactly at the boundary: 410.
	ctx.Clock.Set(expiry)
	executed = false
	_, err = fixture.idem.Do(bg, request, handler)
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
		t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
	}
	if executed {
		t.Error("handler executed at the expiry boundary")
	}
	// Cleanup removes the record; the expired key still returns 410 from the
	// ULID timestamp and is never silently re-executed.
	removed, err := fixture.idem.Store().CleanupExpired(bg, expiry)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if removed != 1 {
		t.Errorf("cleanup removed %d, want 1", removed)
	}
	_, err = fixture.idem.Do(bg, request, handler)
	if !errors.As(err, &contractErr) || contractErr.Status != 410 {
		t.Errorf("post-cleanup error = %v, want 410", err)
	}
	if executed {
		t.Error("handler executed after cleanup; expired keys must never re-execute")
	}
}
