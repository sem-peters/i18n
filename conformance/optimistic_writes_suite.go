package conformance

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/translations"
)

// OptimisticWritesSuite is the executable mapping for
// `make conformance SUITE=optimistic_writes` (implementation plan P2-008,
// REQ RT-001, DOM-011, API-008). It runs the real dual-backend behavior of
// the internal/translations service's optimistic single-value writes — the
// base-version compare-and-swap on PutValueCommand built on the P2-006
// TranslationStore.CompareAndPutValue — against the current production
// migrations on every selected backend leg.
//
// Per the P2-008 plan text the suite claims: base-value versions detect
// same-value races with a recorded 409 value_version_conflict while
// independent keys and locales commit independently (RT-001, DOM-011); the
// API-008 completed-record lookup precedes the stale value-revision rejection
// so own-commit retries replay without rewriting; payload mismatch returns
// 409 and expired keys return 410; and the P2-007 round-1 F2
// no-content-write invariant holds end to end — a recorded conflict commits
// the idempotency record but makes no content or revision write (no
// key-presence row, no value row, no namespace-revision row, no revision
// advance; the no-op revision-row lock UPDATE physically rewrites the lock
// row while changing no data). It claims NO HTTP endpoints (P2-009) and NO realtime
// broadcast (P5-*); the conflict's latest-value presentation is asserted at
// the service result level.
func OptimisticWritesSuite() Suite {
	return Suite{
		Name: "optimistic_writes",
		Cases: []Case{
			{Name: "cas_lifecycle", Requirements: []string{"DOM-011", "RT-001"}, Run: optimisticCASLifecycle},
			{Name: "same_value_race_409", Requirements: []string{"RT-001", "DOM-011"}, Run: optimisticSameValueRace},
			{Name: "independent_cells_commit", Requirements: []string{"RT-001"}, Run: optimisticIndependentCells},
			{Name: "own_commit_replay_ordering", Requirements: []string{"API-008", "DOM-011"}, Run: optimisticOwnCommitReplayOrdering},
			{Name: "concurrent_idempotent_retry", Requirements: []string{"API-008"}, Run: optimisticConcurrentIdempotentRetry},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: optimisticPayloadMismatch},
			{Name: "expiry_410", Requirements: []string{"API-008"}, Run: optimisticExpiry},
			{Name: "conflict_write_free", Requirements: []string{"DOM-011", "RT-001"}, Run: optimisticConflictWriteFree},
			{Name: "conflict_replay_recorded", Requirements: []string{"API-008", "RT-001"}, Run: optimisticConflictReplayRecorded},
		},
	}
}

// optimisticFixture bundles the P2-007 stack (reused from the CRUD suite
// fixture) with the helpers the optimistic-write cases need.
type optimisticFixture struct {
	*crudFixture
	ctx *Context
}

func newOptimisticFixture(t *testing.T, ctx *Context) *optimisticFixture {
	t.Helper()
	fixture := &optimisticFixture{crudFixture: newCRUDFixture(t, ctx), ctx: ctx}
	return fixture
}

// setup builds the standard actor/application/structure and returns them.
func (f *optimisticFixture) setup(t *testing.T, slug string) (domain.Application, translations.Actor) {
	t.Helper()
	user := f.createUser(t, slug+"@example.com")
	application := f.createApplication(t, slug)
	f.buildStructure(t, application.ID)
	f.grantReadWrite(t, application.ID, user.ID)
	return application, actorFor(user)
}

// casCmd builds one compare-and-swap PutValue command.
func casCmd(application, key, locale, value, idemKey string, baseVersion int64) translations.PutValueCommand {
	return translations.PutValueCommand{
		ApplicationSlug: application, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: key, Locale: locale, Value: value, BaseVersion: &baseVersion, IdempotencyKey: idemKey,
	}
}

// optimisticCASLifecycle proves the compare-and-swap lifecycle on the leg
// backend: base version 0 creates a missing value at version 1, a matching
// base version updates it, a stale base version records a 409
// value_version_conflict that carries the latest value for explicit
// resolution and writes nothing, base version 0 conflicts on a present value,
// and a negative base version is a pre-execution 400.
func optimisticCASLifecycle(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-lifecycle")

	created, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cas.key", "en", "v1", fixture.nextKey(t, ctx), 0))
	if err != nil {
		t.Fatalf("CAS create: %v", err)
	}
	if created.Status != 200 || created.Replayed || created.Value.Version != 1 {
		t.Errorf("CAS create = %+v, want first-execution 200 at version 1", created)
	}

	updated, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cas.key", "en", "v2", fixture.nextKey(t, ctx), 1))
	if err != nil {
		t.Fatalf("CAS update: %v", err)
	}
	if updated.Status != 200 || updated.Value.Version != 2 || updated.Value.Value != "v2" {
		t.Errorf("CAS update = %+v, want 200 at version 2 with v2", updated)
	}

	revisionBefore := fixture.contentRevision(t, application.ID, "dev")
	conflict, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cas.key", "en", "stale", fixture.nextKey(t, ctx), 1))
	if err != nil {
		t.Fatalf("CAS conflict returned an error instead of a recorded outcome: %v", err)
	}
	if conflict.Status != 409 || conflict.Code != translations.CodeValueVersionConflict || conflict.Replayed {
		t.Errorf("CAS conflict = %+v, want recorded 409 %s", conflict, translations.CodeValueVersionConflict)
	}
	if conflict.Value.Version != 2 || conflict.Value.Value != "v2" {
		t.Errorf("CAS conflict latest value = %+v, want the stored v2 at version 2 (RT-001 explicit resolution)", conflict.Value)
	}
	// P2-009 round-1 F1: the conflict summary carries no revisionVector — the
	// closed common-v1 schema forbids the former valueVersion property; the
	// conflict-time version is read through the service GetValue below.
	if strings.Contains(string(conflict.Summary), "valueVersion") || strings.Contains(string(conflict.Summary), "revisionVector") {
		t.Errorf("CAS conflict summary = %s, want no revisionVector (schema-conformant closed field set)", conflict.Summary)
	}
	stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "cas.key", "en")
	if err != nil || !present || stored.Version != 2 || stored.Value != "v2" {
		t.Errorf("stored value after conflict = %+v present=%v err=%v, want v2 at version 2 (the conflict wrote nothing)", stored, present, err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != revisionBefore {
		t.Errorf("content revision advanced across a conflict: %d -> %d", revisionBefore, got)
	}

	zeroConflict, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cas.key", "en", "v3", fixture.nextKey(t, ctx), 0))
	if err != nil {
		t.Fatalf("CAS base-0 conflict: %v", err)
	}
	if zeroConflict.Status != 409 || zeroConflict.Code != translations.CodeValueVersionConflict {
		t.Errorf("CAS base-0 on present value = %+v, want recorded 409", zeroConflict)
	}

	_, err = fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cas.key", "en", "v4", fixture.nextKey(t, ctx), -1))
	requireServiceError(t, err, 400, translations.CodeInvalidArgument, "negative base version")
}

// optimisticSameValueRace proves RT-001 on the leg backend: two concurrent
// compare-and-swap writes to the SAME value with the same base version but
// independent idempotency keys produce exactly one commit and one recorded
// 409 conflict; the loser presents the winner's committed value; the stored
// row reflects only the winner; and the content revision advances exactly
// once. The race runs on a present value and on a missing key (base 0).
func optimisticSameValueRace(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-race")

	for _, scenario := range []struct {
		name        string
		key         string
		seed        bool
		baseVersion int64
	}{
		{name: "present_value", key: "race.present", seed: true, baseVersion: 1},
		{name: "missing_key", key: "race.missing", seed: false, baseVersion: 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.seed {
				if _, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, scenario.key, "en", "seed", fixture.nextKey(t, ctx), 0)); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}
			revisionBefore := fixture.contentRevision(t, application.ID, "dev")

			start := make(chan struct{})
			results := make([]translations.MutationResult, 2)
			errs := make([]error, 2)
			idemKeys := []string{fixture.nextKey(t, ctx), fixture.nextKey(t, ctx)}
			var wg sync.WaitGroup
			for i, value := range []string{"A", "B"} {
				wg.Add(1)
				go func(index int, value string) {
					defer wg.Done()
					<-start
					results[index], errs[index] = fixture.service.PutValue(bg, actor,
						casCmd(application.Slug, scenario.key, "en", value, idemKeys[index], scenario.baseVersion))
				}(i, value)
			}
			close(start)
			wg.Wait()

			var winner, loser *translations.MutationResult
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
			if loser.Code != translations.CodeValueVersionConflict {
				t.Errorf("loser code = %q, want %s", loser.Code, translations.CodeValueVersionConflict)
			}
			if loser.Value.Value != winner.Value.Value || loser.Value.Version != winner.Value.Version {
				t.Errorf("loser latest value = %+v, want the winner's %+v (RT-001 explicit resolution)", loser.Value, winner.Value)
			}
			stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", scenario.key, "en")
			if err != nil || !present {
				t.Fatalf("GetValue = present %v, err %v", present, err)
			}
			if stored.Value != winner.Value.Value {
				t.Errorf("stored value = %q, want the winner's %q", stored.Value, winner.Value.Value)
			}
			if want := scenario.baseVersion + 1; stored.Version != want {
				t.Errorf("stored version = %d, want %d", stored.Version, want)
			}
			if got := fixture.contentRevision(t, application.ID, "dev"); got-revisionBefore != 1 {
				t.Errorf("content revision delta = %d, want exactly 1 (the loser wrote nothing)", got-revisionBefore)
			}
		})
	}
}

// optimisticIndependentCells proves RT-001 independence on the leg backend:
// concurrent compare-and-swap writes to different keys and different locales
// with the same base version all commit independently, and the content
// revision advances once per committed write.
func optimisticIndependentCells(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-independent")

	type target struct {
		key    string
		locale string
	}
	targets := []target{{"ind.a", "en"}, {"ind.b", "en"}, {"ind.a", "de"}}
	revisionBefore := fixture.contentRevision(t, application.ID, "dev")

	start := make(chan struct{})
	errs := make([]error, len(targets))
	idemKeys := make([]string, len(targets))
	for i := range idemKeys {
		idemKeys[i] = fixture.nextKey(t, ctx)
	}
	var wg sync.WaitGroup
	for i, tg := range targets {
		wg.Add(1)
		go func(index int, tg target) {
			defer wg.Done()
			<-start
			_, errs[index] = fixture.service.PutValue(bg, actor,
				casCmd(application.Slug, tg.key, tg.locale, "v-"+tg.key+"-"+tg.locale, idemKeys[index], 0))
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
	if got := fixture.contentRevision(t, application.ID, "dev"); got-revisionBefore != int64(len(targets)) {
		t.Errorf("content revision delta = %d, want %d (one per independent commit)", got-revisionBefore, len(targets))
	}
}

// optimisticOwnCommitReplayOrdering proves the API-008 ordering rule on the
// leg backend: the completed-record lookup precedes the stale value-revision
// rejection, so an own-commit retry — same ULID, same base version, same
// value — replays the original 200 even though its own commit advanced the
// per-value version past the base version, and rewrites nothing.
func optimisticOwnCommitReplayOrdering(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-owncommit")

	idemKey := fixture.nextKey(t, ctx)
	cmd := casCmd(application.Slug, "own.key", "en", "once", idemKey, 0)
	first, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first CAS write: %v", err)
	}
	if first.Status != 200 || first.Replayed || first.Value.Version != 1 {
		t.Fatalf("first CAS write = %+v, want first-execution 200 at version 1", first)
	}

	// The base version 0 is now stale (the stored version is 1, advanced by
	// this very request's own commit). The retry must replay, not conflict.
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
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1 (a replay never re-emits)", got)
	}
}

// optimisticConcurrentIdempotentRetry proves the API-008 single-flight on the
// optimistic write path on the leg backend: concurrent callers with the same
// ULID, base version, and value execute exactly once — the per-value version
// advances exactly once — and every other caller replays the original result.
func optimisticConcurrentIdempotentRetry(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-flight")

	cmd := casCmd(application.Slug, "flight.cas", "en", "single", fixture.nextKey(t, ctx), 0)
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
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1", got)
	}
}

// optimisticPayloadMismatch proves API-008 payload mismatch on the optimistic
// write path on the leg backend: the base version is part of the canonical
// payload hash, so a reused ULID with a different base version, a different
// value, or an unconditional (no base version) shape is a 409
// idempotency_payload_mismatch from the primitive — never a silent rewrite
// and never a domain conflict.
func optimisticPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-mismatch")

	idemKey := fixture.nextKey(t, ctx)
	if _, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "mm.key", "en", "once", idemKey, 0)); err != nil {
		t.Fatalf("first CAS write: %v", err)
	}

	_, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "mm.key", "en", "once", idemKey, 1))
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "changed base version")

	_, err = fixture.service.PutValue(bg, actor, casCmd(application.Slug, "mm.key", "en", "changed", idemKey, 0))
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "changed value")

	_, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "mm.key", Locale: "en", Value: "once", IdempotencyKey: idemKey,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "unconditional shape reuse")

	// The mismatches wrote nothing: the stored row is untouched.
	stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "mm.key", "en")
	if err != nil || !present || stored.Version != 1 || stored.Value != "once" {
		t.Errorf("stored value after mismatches = %+v present=%v err=%v, want once at version 1", stored, present, err)
	}
}

// optimisticExpiry proves the API-008 expiry boundary on the optimistic write
// path on the leg backend: one instant before the boundary the same ULID
// replays; exactly at the boundary it returns 410 idempotency_key_expired as
// a pre-execution error and never re-executes the write.
func optimisticExpiry(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-expiry")

	idemKey := fixture.nextKey(t, ctx)
	cmd := casCmd(application.Slug, "expiry.cas", "en", "once", idemKey, 0)
	if _, err := fixture.service.PutValue(bg, actor, cmd); err != nil {
		t.Fatalf("first CAS write: %v", err)
	}
	keyULID, err := idempotency.ParseULID(idemKey)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	replayed, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil || !replayed.Replayed {
		t.Errorf("just before expiry = %+v err %v, want a replay", replayed, err)
	}

	ctx.Clock.Set(expiry)
	_, err = fixture.service.PutValue(bg, actor, cmd)
	requireServiceError(t, err, 410, "idempotency_key_expired", "expiry boundary")
	stored, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "expiry.cas", "en")
	if err != nil || !present || stored.Version != 1 || stored.Value != "once" {
		t.Errorf("stored value after expiry = %+v present=%v err=%v, want once at version 1 (no re-execution)", stored, present, err)
	}
}

// optimisticConflictWriteFree proves the P2-007 round-1 F2 invariant end to
// end on the leg backend: a recorded 409 conflict on a MISSING key commits
// the ambient idempotency transaction (the retry replays the 409), so the
// database must carry no content or revision trace of the conflicted write —
// no key-presence row (the exact hazard the P2-006 statement order had), no
// value row, no namespace-revision row, and no content-revision advance.
func optimisticConflictWriteFree(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-writefree")

	revisionBefore := fixture.contentRevision(t, application.ID, "dev")
	idemKey := fixture.nextKey(t, ctx)
	cmd := casCmd(application.Slug, "writefree.ghost", "en", "x", idemKey, 9)
	conflict, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("conflict returned an error instead of a recorded outcome: %v", err)
	}
	if conflict.Status != 409 || conflict.Code != translations.CodeValueVersionConflict {
		t.Fatalf("conflict = %+v, want recorded 409 %s", conflict, translations.CodeValueVersionConflict)
	}
	// P2-009 round-1 F1: no revisionVector.valueVersion in the summary
	// (schema-forbidden property); the missing state is read via GetValue.
	if strings.Contains(string(conflict.Summary), "valueVersion") || strings.Contains(string(conflict.Summary), "revisionVector") {
		t.Errorf("conflict summary = %s, want no revisionVector", conflict.Summary)
	}

	// The idempotency record committed: the retry replays the 409.
	replayed, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil || !replayed.Replayed || replayed.Status != 409 {
		t.Errorf("conflict replay = %+v err %v, want replayed 409 (the record committed)", replayed, err)
	}

	// No domain trace in the translation tables.
	for _, table := range []string{"translation_keys", "translation_values"} {
		var one int
		err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
			"SELECT 1 FROM "+table+" WHERE application_id = ? AND translation_key = ?"),
			application.ID, "writefree.ghost").Scan(&one)
		if err == nil {
			t.Errorf("%s carries a row for the conflicted key; the recorded conflict must make no content or revision write", table)
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("probe %s: %v", table, err)
		}
	}
	// P2-008 R1 (tests minor 3): the namespace-revision table must also carry
	// no row for the conflicted scope — a conflict advances no namespace
	// content revision either. The case writes no other content, so the
	// (application, dev, app) revision row must not exist at all.
	var one int
	err = ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT 1 FROM translation_namespace_revisions WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		application.ID, "dev", "app").Scan(&one)
	if err == nil {
		t.Errorf("translation_namespace_revisions carries a row for the conflicted scope; the recorded conflict must make no content or revision write")
	} else if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("probe translation_namespace_revisions: %v", err)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != revisionBefore {
		t.Errorf("content revision advanced across a recorded conflict: %d -> %d", revisionBefore, got)
	}
}

// optimisticConflictReplayRecorded proves the recorded-conflict replay and
// the explicit-resolution flow on the leg backend: a stale-base conflict is
// recorded and replays with the identical status and summary on retry (never
// re-executing), and an intentional retry after resolution — a fresh ULID
// with the current base version — commits normally.
func optimisticConflictReplayRecorded(t *testing.T, ctx *Context) {
	fixture := newOptimisticFixture(t, ctx)
	bg := context.Background()
	application, actor := fixture.setup(t, "optimistic-conflictreplay")

	if _, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cr.key", "en", "v1", fixture.nextKey(t, ctx), 0)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	conflictKey := fixture.nextKey(t, ctx)
	conflictCmd := casCmd(application.Slug, "cr.key", "en", "stale", conflictKey, 0)
	first, err := fixture.service.PutValue(bg, actor, conflictCmd)
	if err != nil {
		t.Fatalf("conflict: %v", err)
	}
	if first.Status != 409 || first.Replayed {
		t.Fatalf("first conflict = %+v, want a first-execution recorded 409", first)
	}

	replayed, err := fixture.service.PutValue(bg, actor, conflictCmd)
	if err != nil {
		t.Fatalf("conflict replay: %v", err)
	}
	if !replayed.Replayed || replayed.Status != 409 || replayed.Code != translations.CodeValueVersionConflict {
		t.Errorf("conflict replay = %+v, want replayed 409 %s", replayed, translations.CodeValueVersionConflict)
	}
	if string(replayed.Summary) != string(first.Summary) {
		t.Errorf("replay summary = %s, want the original %s", replayed.Summary, first.Summary)
	}
	// A replay re-reads no domain state: the domain fields are zero by design.
	if replayed.Value.Version != 0 || replayed.Value.Value != "" {
		t.Errorf("replay domain fields = %+v, want zero (replays never re-read domain state)", replayed.Value)
	}

	// Explicit resolution: a fresh ULID with the current base version commits.
	resolved, err := fixture.service.PutValue(bg, actor, casCmd(application.Slug, "cr.key", "en", "v2", fixture.nextKey(t, ctx), 1))
	if err != nil {
		t.Fatalf("resolved write: %v", err)
	}
	if resolved.Status != 200 || resolved.Value.Version != 2 || resolved.Value.Value != "v2" {
		t.Errorf("resolved write = %+v, want 200 at version 2 with v2", resolved)
	}
}
