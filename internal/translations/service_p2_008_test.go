package translations

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P2-008 optimistic single-value writes of the
// translation service on both backends against the real production migrations
// (requirements RT-001, DOM-011, API-008): base-version compare-and-swap
// writes, the recorded 409 value_version_conflict with latest-value
// presentation, the no-content-write conflict path, own-commit replay ordering
// (completed-record lookup before the stale base-version check), payload
// mismatch on a changed base version, concurrent same-value races,
// concurrent idempotent single-flight retry, independent key/locale
// independence, and expiry 410.

// forEachServiceBackend runs the test body on SQLite always and on
// PostgreSQL when the conformance DSN is configured.
func forEachServiceBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

// int64ptr builds a *int64 command field.
func int64ptr(v int64) *int64 { return &v }

// TestServiceCompareAndPutValueLifecycle proves the compare-and-swap write
// lifecycle: base 0 creates a missing value at version 1, a matching base
// version updates it, a stale base version records a no-content-write 409 that
// carries the latest value for explicit resolution, the recorded conflict
// replays on retry, base 0 conflicts on a present value, and a negative base
// version is a pre-execution 400.
func TestServiceCompareAndPutValueLifecycle(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		cmd := func(key string, baseVersion *int64, value, idemKey string) PutValueCommand {
			return PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: key, Locale: "en", Value: value, BaseVersion: baseVersion, IdempotencyKey: idemKey,
			}
		}

		// Base version 0 creates a missing value at version 1.
		created, err := fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(0), "v1", fixture.nextKey(t)))
		if err != nil {
			t.Fatalf("CAS create: %v", err)
		}
		if created.Status != 200 || created.Replayed || created.Value.Version != 1 {
			t.Errorf("CAS create = %+v, want first-execution 200 at version 1", created)
		}

		// A matching base version updates the value to version 2.
		updated, err := fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(1), "v2", fixture.nextKey(t)))
		if err != nil {
			t.Fatalf("CAS update: %v", err)
		}
		if updated.Status != 200 || updated.Value.Version != 2 || updated.Value.Value != "v2" {
			t.Errorf("CAS update = %+v, want 200 at version 2 with v2", updated)
		}

		// A stale base version records a 409 known-failure outcome that writes
		// nothing and carries the latest value for explicit resolution (RT-001).
		revisionBefore, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}
		conflictKey := fixture.nextKey(t)
		conflict, err := fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(1), "stale", conflictKey))
		if err != nil {
			t.Fatalf("CAS conflict returned an error instead of a recorded outcome: %v", err)
		}
		if conflict.Status != 409 || conflict.Code != CodeValueVersionConflict || conflict.Replayed {
			t.Errorf("CAS conflict = %+v, want recorded 409 %s", conflict, CodeValueVersionConflict)
		}
		if conflict.Value.Version != 2 || conflict.Value.Value != "v2" {
			t.Errorf("CAS conflict latest value = %+v, want the stored v2 at version 2", conflict.Value)
		}
		// P2-009 round-1 F1: the conflict summary carries no revisionVector
		// (the closed common-v1 schema forbids the former valueVersion
		// property); the conflict-time version is read through GetValue.
		if strings.Contains(string(conflict.Summary), "valueVersion") || strings.Contains(string(conflict.Summary), "revisionVector") {
			t.Errorf("CAS conflict summary = %s, want no revisionVector (schema-conformant closed field set)", conflict.Summary)
		}
		// The conflict wrote nothing: the stored row and the content revision
		// are untouched.
		stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "cas.key", "en")
		if err != nil || !present || stored.Version != 2 || stored.Value != "v2" {
			t.Errorf("stored value after conflict = %+v present=%v err=%v, want v2 at version 2", stored, present, err)
		}
		revisionAfter, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}
		if revisionAfter != revisionBefore {
			t.Errorf("content revision advanced across a conflict: %d -> %d", revisionBefore, revisionAfter)
		}

		// The recorded conflict replays on retry with the same ULID: same
		// status and summary, no re-execution, and no domain fields re-read.
		replayed, err := fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(1), "stale", conflictKey))
		if err != nil {
			t.Fatalf("CAS conflict replay: %v", err)
		}
		if !replayed.Replayed || replayed.Status != 409 || replayed.Code != CodeValueVersionConflict {
			t.Errorf("CAS conflict replay = %+v, want replayed 409", replayed)
		}
		if string(replayed.Summary) != string(conflict.Summary) {
			t.Errorf("replay summary = %s, want the original %s", replayed.Summary, conflict.Summary)
		}

		// Base version 0 conflicts on a present value (0 requires missing).
		zeroConflict, err := fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(0), "v3", fixture.nextKey(t)))
		if err != nil {
			t.Fatalf("CAS base-0 conflict: %v", err)
		}
		if zeroConflict.Status != 409 || zeroConflict.Code != CodeValueVersionConflict {
			t.Errorf("CAS base-0 on present value = %+v, want recorded 409", zeroConflict)
		}

		// A stale base version on a MISSING value also conflicts, and the
		// conflict presents the missing state (valueVersion 0) without
		// creating a key-presence row (the no-content-write invariant at the
		// service level: the recorded outcome commits, so no content or
		// revision write may have happened).
		missingKey := fixture.nextKey(t)
		missingConflict, err := fixture.service.PutValue(bg, actor, cmd("ghost.key", int64ptr(5), "x", missingKey))
		if err != nil {
			t.Fatalf("CAS missing-value conflict: %v", err)
		}
		if missingConflict.Status != 409 || missingConflict.Code != CodeValueVersionConflict {
			t.Errorf("CAS missing-value conflict = %+v, want recorded 409", missingConflict)
		}
		// P2-009 round-1 F1: no revisionVector.valueVersion in the summary
		// (schema-forbidden property); the missing state is read via GetValue.
		if strings.Contains(string(missingConflict.Summary), "valueVersion") || strings.Contains(string(missingConflict.Summary), "revisionVector") {
			t.Errorf("missing-value conflict summary = %s, want no revisionVector", missingConflict.Summary)
		}
		if _, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "ghost.key", "en"); err != nil || present {
			t.Errorf("ghost value present=%v err=%v, want missing", present, err)
		}
		if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "ghost.key"); err == nil {
			t.Error("ghost key presence exists after a recorded conflict; the conflict path must make no content or revision write")
		} else {
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 404 {
				t.Errorf("GetKey ghost error = %v, want 404", err)
			}
		}

		// A negative base version is a malformed request: a pre-execution 400
		// error, never a recorded outcome.
		_, err = fixture.service.PutValue(bg, actor, cmd("cas.key", int64ptr(-1), "v4", fixture.nextKey(t)))
		var serviceErr *Error
		if !errors.As(err, &serviceErr) || serviceErr.Status != 400 || serviceErr.Code != CodeInvalidArgument {
			t.Errorf("negative base version error = %v, want 400 %s", err, CodeInvalidArgument)
		}

		// The unconditional write (nil base version) still works unchanged.
		unconditional, err := fixture.service.PutValue(bg, actor, cmd("cas.key", nil, "v5", fixture.nextKey(t)))
		if err != nil {
			t.Fatalf("unconditional PutValue: %v", err)
		}
		if unconditional.Status != 200 || unconditional.Value.Version != 3 {
			t.Errorf("unconditional PutValue = %+v, want 200 at version 3", unconditional)
		}
	})
}

// TestServiceCompareAndPutValueOwnCommitReplay proves the API-008 ordering
// rule on the optimistic write path: the completed-record lookup precedes the
// stale base-version check, so an own-commit retry — same ULID, same base
// version, same value — replays the original 200 without re-checking the now
// stale base version and without rewriting. A reused ULID with a different
// base version or value is a 409 payload mismatch.
func TestServiceCompareAndPutValueOwnCommitReplay(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		idemKey := fixture.nextKey(t)
		cmd := PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "own.key", Locale: "en", Value: "once", BaseVersion: int64ptr(0), IdempotencyKey: idemKey,
		}
		first, err := fixture.service.PutValue(bg, actor, cmd)
		if err != nil {
			t.Fatalf("first CAS write: %v", err)
		}
		if first.Status != 200 || first.Replayed || first.Value.Version != 1 {
			t.Fatalf("first CAS write = %+v, want first-execution 200 at version 1", first)
		}

		// Own-commit retry: the base version 0 is now STALE (the stored version
		// is 1 — advanced by this very request's own commit). The completed
		// record must be found BEFORE the stale check, so the retry replays
		// the original 200 instead of conflicting.
		replayed, err := fixture.service.PutValue(bg, actor, cmd)
		if err != nil {
			t.Fatalf("own-commit retry: %v", err)
		}
		if !replayed.Replayed || replayed.Status != 200 {
			t.Errorf("own-commit retry = %+v, want replayed 200 (completed-record lookup must precede the stale base-version check)", replayed)
		}
		stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "own.key", "en")
		if err != nil || !present || stored.Version != 1 || stored.Value != "once" {
			t.Errorf("stored value after own-commit retry = %+v present=%v err=%v, want once at version 1 (no rewrite)", stored, present, err)
		}

		// The same ULID with a different base version is a different payload:
		// 409 payload mismatch from the primitive, not a domain conflict.
		_, err = fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "own.key", Locale: "en", Value: "once", BaseVersion: int64ptr(1), IdempotencyKey: idemKey,
		})
		var serviceErr *Error
		if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
			t.Errorf("changed base version error = %v, want 409 idempotency_payload_mismatch", err)
		}

		// The same ULID with a different value is likewise a payload mismatch.
		_, err = fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "own.key", Locale: "en", Value: "changed", BaseVersion: int64ptr(0), IdempotencyKey: idemKey,
		})
		if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
			t.Errorf("changed value error = %v, want 409 idempotency_payload_mismatch", err)
		}

		// A CAS write and an unconditional write with the same ULID are
		// different payloads (the base version is part of the hash).
		_, err = fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "own.key", Locale: "en", Value: "once", IdempotencyKey: idemKey,
		})
		if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
			t.Errorf("unconditional reuse error = %v, want 409 idempotency_payload_mismatch", err)
		}
	})
}

// TestServiceCompareAndPutValueSameValueRace proves RT-001 on the service
// path: two concurrent compare-and-swap writes to the SAME value with the
// same base version but independent idempotency keys produce exactly one
// commit and one recorded 409 conflict, the stored row reflects only the
// winner, and the content revision advances exactly once. The same race on a
// missing key (base version 0) must not leave any trace of the loser — the
// no-content-write conflict path.
func TestServiceCompareAndPutValueSameValueRace(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		for _, scenario := range []struct {
			name        string
			key         string
			seed        bool
			baseVersion int64
		}{
			{name: "present value", key: "race.present", seed: true, baseVersion: 1},
			{name: "missing key", key: "race.missing", seed: false, baseVersion: 0},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				if scenario.seed {
					if _, err := fixture.service.PutValue(bg, actor, PutValueCommand{
						ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
						Key: scenario.key, Locale: "en", Value: "seed", BaseVersion: int64ptr(0), IdempotencyKey: fixture.nextKey(t),
					}); err != nil {
						t.Fatalf("seed: %v", err)
					}
				}
				revisionBefore, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
				if err != nil {
					t.Fatalf("EnvironmentContentRevision: %v", err)
				}

				start := make(chan struct{})
				results := make([]MutationResult, 2)
				errs := make([]error, 2)
				idemKeys := []string{fixture.nextKey(t), fixture.nextKey(t)}
				var wg sync.WaitGroup
				for i, value := range []string{"A", "B"} {
					wg.Add(1)
					go func(index int, value string) {
						defer wg.Done()
						<-start
						results[index], errs[index] = fixture.service.PutValue(bg, actor, PutValueCommand{
							ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
							Key: scenario.key, Locale: "en", Value: value,
							BaseVersion: int64ptr(scenario.baseVersion), IdempotencyKey: idemKeys[index],
						})
					}(i, value)
				}
				close(start)
				wg.Wait()

				// Exactly one commit and one recorded 409 conflict.
				var winner, loser *MutationResult
				for i := range results {
					if errs[i] != nil {
						t.Fatalf("racer %d returned an error instead of a recorded outcome: %v", i, errs[i])
					}
					switch results[i].Status {
					case 200:
						if winner != nil {
							t.Fatalf("two winners: %+v and %+v", *winner, results[i])
						}
						winner = &results[i]
					case 409:
						if loser != nil {
							t.Fatalf("two conflicts: %+v and %+v", *loser, results[i])
						}
						loser = &results[i]
					default:
						t.Fatalf("racer %d status = %d, want 200 or 409", i, results[i].Status)
					}
				}
				if winner == nil || loser == nil {
					t.Fatalf("want exactly one winner and one conflict, got winner=%v loser=%v", winner, loser)
				}
				if loser.Code != CodeValueVersionConflict {
					t.Errorf("loser code = %q, want %s", loser.Code, CodeValueVersionConflict)
				}
				// The conflict presents the winner's committed value for
				// explicit resolution (RT-001).
				if loser.Value.Value != winner.Value.Value || loser.Value.Version != winner.Value.Version {
					t.Errorf("loser latest value = %+v, want the winner's %+v", loser.Value, winner.Value)
				}

				// The stored row reflects only the winner, and the content
				// revision advanced exactly once across the race.
				stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", scenario.key, "en")
				if err != nil || !present {
					t.Fatalf("GetValue = present %v, err %v", present, err)
				}
				if stored.Value != winner.Value.Value {
					t.Errorf("stored value = %q, want the winner's %q", stored.Value, winner.Value.Value)
				}
				wantVersion := scenario.baseVersion + 1
				if stored.Version != wantVersion {
					t.Errorf("stored version = %d, want %d", stored.Version, wantVersion)
				}
				revisionAfter, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
				if err != nil {
					t.Fatalf("EnvironmentContentRevision: %v", err)
				}
				if revisionAfter-revisionBefore != 1 {
					t.Errorf("content revision delta = %d, want exactly 1 (the loser wrote nothing)", revisionAfter-revisionBefore)
				}
			})
		}
	})
}

// TestServiceCompareAndPutValueConcurrentIdempotentRetry proves the API-008
// single-flight on the optimistic write path: concurrent callers with the
// same ULID, base version, and value execute exactly once — the per-value
// version advances exactly once — and every other caller replays the original
// result.
func TestServiceCompareAndPutValueConcurrentIdempotentRetry(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		cmd := PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "flight.cas", Locale: "en", Value: "single", BaseVersion: int64ptr(0),
			IdempotencyKey: fixture.nextKey(t),
		}
		const callers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		var firsts, replays, failures int
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				result, err := fixture.service.PutValue(bg, actor, cmd)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failures++
					return
				}
				if result.Replayed {
					replays++
				} else {
					firsts++
				}
			}()
		}
		wg.Wait()
		if failures != 0 {
			t.Errorf("failures = %d, want 0", failures)
		}
		if firsts != 1 {
			t.Errorf("first executions = %d, want exactly 1 (single-flight)", firsts)
		}
		if replays != callers-1 {
			t.Errorf("replays = %d, want %d", replays, callers-1)
		}
		stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "flight.cas", "en")
		if err != nil || !present || stored.Version != 1 {
			t.Errorf("stored value = %+v present=%v err=%v, want version 1 (exactly one execution)", stored, present, err)
		}
	})
}

// TestServiceCompareAndPutValueIndependentCells proves RT-001 independence:
// concurrent compare-and-swap writes to different keys and different locales
// with the same base version all commit independently — no cross-cell
// conflict, and the content revision advances once per committed write.
func TestServiceCompareAndPutValueIndependentCells(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		type target struct {
			key    string
			locale string
		}
		targets := []target{{"ind.a", "en"}, {"ind.b", "en"}, {"ind.a", "de"}}
		revisionBefore, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}

		start := make(chan struct{})
		errs := make([]error, len(targets))
		idemKeys := make([]string, len(targets))
		for i := range idemKeys {
			idemKeys[i] = fixture.nextKey(t)
		}
		var wg sync.WaitGroup
		for i, tg := range targets {
			wg.Add(1)
			go func(index int, tg target) {
				defer wg.Done()
				<-start
				_, errs[index] = fixture.service.PutValue(bg, actor, PutValueCommand{
					ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
					Key: tg.key, Locale: tg.locale, Value: "v-" + tg.key + "-" + tg.locale,
					BaseVersion: int64ptr(0), IdempotencyKey: idemKeys[index],
				})
			}(i, tg)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("independent write %d: %v", i, err)
			}
		}
		for _, tg := range targets {
			stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", tg.key, tg.locale)
			if err != nil || !present || stored.Version != 1 {
				t.Errorf("cell %s/%s = %+v present=%v err=%v, want version 1", tg.key, tg.locale, stored, present, err)
			}
		}
		revisionAfter, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}
		if revisionAfter-revisionBefore != int64(len(targets)) {
			t.Errorf("content revision delta = %d, want %d (one per independent commit)", revisionAfter-revisionBefore, len(targets))
		}
	})
}

// TestServiceCompareAndPutValueExpiry proves the API-008 expiry boundary on
// the optimistic write path: at the exact expiry instant the same ULID
// returns 410 idempotency_key_expired as a pre-execution error and never
// re-executes the write, even though the record is long completed.
func TestServiceCompareAndPutValueExpiry(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		idemKey := fixture.nextKey(t)
		cmd := PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "expiry.cas", Locale: "en", Value: "once", BaseVersion: int64ptr(0), IdempotencyKey: idemKey,
		}
		if _, err := fixture.service.PutValue(bg, actor, cmd); err != nil {
			t.Fatalf("first CAS write: %v", err)
		}
		keyULID, err := idempotency.ParseULID(idemKey)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.idem.Policy().ExpiryAt(keyULID)

		// One instant before the boundary still replays.
		fixture.clock.Set(expiry.Add(-time.Millisecond))
		replayed, err := fixture.service.PutValue(bg, actor, cmd)
		if err != nil || !replayed.Replayed {
			t.Errorf("just before expiry = %+v err %v, want a replay", replayed, err)
		}

		// Exactly at the boundary: 410, no re-execution, no rewrite.
		fixture.clock.Set(expiry)
		_, err = fixture.service.PutValue(bg, actor, cmd)
		var serviceErr *Error
		if !errors.As(err, &serviceErr) || serviceErr.Status != 410 || serviceErr.Code != "idempotency_key_expired" {
			t.Errorf("expiry error = %v, want 410 idempotency_key_expired", err)
		}
		stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "expiry.cas", "en")
		if err != nil || !present || stored.Version != 1 || stored.Value != "once" {
			t.Errorf("stored value after expiry = %+v present=%v err=%v, want once at version 1 (no re-execution)", stored, present, err)
		}
	})
}

// TestServiceCompareAndPutValueConflictIsWriteFreeRecorded proves the P2-007
// round-1 F2 invariant end to end at the service level: a recorded 409
// conflict on a missing key COMMITS the ambient idempotency transaction, so
// the database must carry no domain trace of the conflicted write — no
// key-presence row, no value row, no revision advance — while the idempotency
// record itself is durably completed (the retry replays the 409).
func TestServiceCompareAndPutValueConflictIsWriteFreeRecorded(t *testing.T) {
	forEachServiceBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newTestFixture(t, handle)
		bg := context.Background()
		application, _, actor := fixture.setup(t)

		revisionBefore, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}
		idemKey := fixture.nextKey(t)
		conflict, err := fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "writefree.ghost", Locale: "en", Value: "x", BaseVersion: int64ptr(9), IdempotencyKey: idemKey,
		})
		if err != nil {
			t.Fatalf("conflict returned an error instead of a recorded outcome: %v", err)
		}
		if conflict.Status != 409 {
			t.Fatalf("conflict status = %d, want 409", conflict.Status)
		}

		// The idempotency record is durably completed (the retry replays).
		replayed, err := fixture.service.PutValue(bg, actor, PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "writefree.ghost", Locale: "en", Value: "x", BaseVersion: int64ptr(9), IdempotencyKey: idemKey,
		})
		if err != nil || !replayed.Replayed || replayed.Status != 409 {
			t.Errorf("conflict replay = %+v err %v, want replayed 409 (the record committed)", replayed, err)
		}

		// No domain trace: no key row, no value row, no revision advance.
		var one int
		err = handle.DB.QueryRowContext(bg, handle.Backend.Rebind(
			"SELECT 1 FROM translation_keys WHERE application_id = ? AND translation_key = ?"),
			application.ID, "writefree.ghost").Scan(&one)
		if err == nil {
			t.Error("translation_keys carries a row for the conflicted key; the recorded conflict must make no content or revision write")
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("probe translation_keys: %v", err)
		}
		revisionAfter, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision: %v", err)
		}
		if revisionAfter != revisionBefore {
			t.Errorf("content revision advanced across a recorded conflict: %d -> %d", revisionBefore, revisionAfter)
		}
	})
}
