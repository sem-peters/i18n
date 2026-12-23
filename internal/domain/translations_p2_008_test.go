package domain

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file pins the P2-008 no-content-write conflict invariant of
// CompareAndPutValue on both backends against the real production migrations
// (requirements DOM-011, RT-001). The invariant is precise (P2-008 R1
// wording): a conflict makes no content or revision write — no
// translation-table write and no revision advance. The revision-row lock is a
// no-op UPDATE of application_revisions that physically rewrites the lock row
// (a dead tuple on PostgreSQL) while changing no data, so the tests assert
// the content/revision invariant, not the absence of any physical row
// rewrite.
//
// The P2-007 round-1 F2 review found that the P2-006 statement order ran
// ensureKeyTx (which can INSERT a key-presence row) BEFORE the compare-and-
// swap base-version check, so ErrValueVersionConflict could be raised with a
// key row already written inside the transaction. That was harmless while
// every conflict rolled back, but it made recording the conflict as a
// committed known-failure idempotency outcome dishonest — a recorded outcome
// commits the ambient transaction. P2-008 reordered putValue to read the
// value row and complete the base-version check before ensureKeyTx, and the
// service layer now records the conflict as a committed 409 outcome. These
// tests prove the conflict path leaves the ambient transaction without any
// content or revision change — even when that transaction COMMITS.

// TestTranslationCompareAndSwapConflictIsWriteFree proves that a
// compare-and-swap conflict on a MISSING key makes no content or revision
// write inside the ambient transaction: no key-presence row (the exact P2-007
// round-1 F2 hazard), no value row, no namespace-revision row, and no
// environment content-revision advance — verified inside the transaction and
// again after it commits. (The name keeps the P2-008 "write-free" shorthand;
// the asserted invariant is the precise no-content-or-revision-write one
// described in the file header.)
func TestTranslationCompareAndSwapConflictIsWriteFree(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "cas-writefree-app")
		counter := &countingRebinder{inner: handle.Backend}

		revisionBefore, err := fixture.translations.EnvironmentContentRevision(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision before: %v", err)
		}

		tx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin ambient tx: %v", err)
		}
		ambient := NewTranslationStore(tx, counter, WithClock(fixture.clock.Now))
		counter.reset()
		_, err = ambient.CompareAndPutValue(ctx, application.ID, "dev", "app", "ghost", "en", 7, "v")
		if !errors.Is(err, ErrValueVersionConflict) {
			t.Fatalf("CompareAndPutValue error = %v, want ErrValueVersionConflict", err)
		}
		// Statement ledger: the conflict path may take the no-op revision-row
		// lock and run reads, but must not issue any write against the
		// translation tables or the revision columns.
		for _, query := range counter.snapshot() {
			upper := strings.ToUpper(query)
			if strings.Contains(upper, "INSERT INTO TRANSLATION") ||
				strings.Contains(upper, "UPDATE TRANSLATION") ||
				strings.Contains(upper, "DELETE FROM TRANSLATION") ||
				strings.Contains(upper, "UPDATE ENVIRONMENTS") {
				t.Errorf("conflict path issued a write statement: %s", query)
			}
		}
		// Inside the SAME transaction: no key-presence row may exist (the
		// P2-006 order inserted one here before returning the conflict).
		assertRowAbsent(t, tx, handle, "translation_keys", application.ID, "ghost")
		assertRowAbsent(t, tx, handle, "translation_values", application.ID, "ghost")
		assertRowAbsent(t, tx, handle, "translation_namespace_revisions", application.ID, "")
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit ambient tx after conflict: %v", err)
		}
		// After the COMMIT the database must still carry no trace of the
		// conflicted write — this is the state a recorded known-failure
		// outcome leaves behind.
		assertRowAbsent(t, handle.DB, handle, "translation_keys", application.ID, "ghost")
		assertRowAbsent(t, handle.DB, handle, "translation_values", application.ID, "ghost")
		revisionAfter, err := fixture.translations.EnvironmentContentRevision(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision after: %v", err)
		}
		if revisionAfter != revisionBefore {
			t.Errorf("content revision advanced across a conflict: before %d, after %d", revisionBefore, revisionAfter)
		}
	})
}

// TestTranslationCompareAndSwapStaleConflictIsWriteFree proves that a
// compare-and-swap conflict on a PRESENT value (stale base version) leaves
// the stored row unchanged — same version, same bytes, same timestamps — and
// advances no revision, inside the ambient transaction and after its commit.
func TestTranslationCompareAndSwapStaleConflictIsWriteFree(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "cas-stale-writefree-app")
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "original"); err != nil {
			t.Fatalf("seed PutValue: %v", err)
		}
		before, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present {
			t.Fatalf("seed GetValue = present %t, err %v", present, err)
		}
		revisionBefore, err := fixture.translations.EnvironmentContentRevision(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision before: %v", err)
		}

		tx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin ambient tx: %v", err)
		}
		ambient := NewTranslationStore(tx, handle.Backend, WithClock(fixture.clock.Now))
		_, err = ambient.CompareAndPutValue(ctx, application.ID, "dev", "app", "k", "en", before.Version+1, "rewritten")
		if !errors.Is(err, ErrValueVersionConflict) {
			t.Fatalf("CompareAndPutValue error = %v, want ErrValueVersionConflict", err)
		}
		// Inside the same transaction the stored row must be unchanged.
		during, present, err := ambient.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present {
			t.Fatalf("ambient GetValue during conflict tx = present %t, err %v", present, err)
		}
		if during.Version != before.Version || during.Value != before.Value || !during.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("conflict path modified the stored row: during %+v, before %+v", during, before)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit ambient tx after conflict: %v", err)
		}
		after, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present {
			t.Fatalf("GetValue after commit = present %t, err %v", present, err)
		}
		if after.Version != before.Version || after.Value != "original" {
			t.Errorf("stored row changed across a conflict: after %+v", after)
		}
		revisionAfter, err := fixture.translations.EnvironmentContentRevision(ctx, application.ID, "dev")
		if err != nil {
			t.Fatalf("EnvironmentContentRevision after: %v", err)
		}
		if revisionAfter != revisionBefore {
			t.Errorf("content revision advanced across a conflict: before %d, after %d", revisionBefore, revisionAfter)
		}
	})
}

// assertRowAbsent asserts that no row carrying the given application ID (and
// key, when non-empty) exists in the named translation table, using the
// handle's backend placeholder rebinding. It works on both a *sql.DB and an
// ambient *sql.Tx.
func assertRowAbsent(t *testing.T, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, handle *contract.Handle, table, applicationID, key string) {
	t.Helper()
	query := "SELECT 1 FROM " + table + " WHERE application_id = ?"
	args := []any{applicationID}
	if key != "" {
		query += " AND translation_key = ?"
		args = append(args, key)
	}
	var one int
	err := db.QueryRowContext(context.Background(), handle.Backend.Rebind(query), args...).Scan(&one)
	if err == nil {
		t.Errorf("%s carries a row for application %q key %q; the conflict path must make no content or revision write", table, applicationID, key)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("probe %s: %v", table, err)
	}
}

// TestTranslationCompareAndSwapSentinelPrecedence proves the P2-008 R1
// sentinel-precedence rule (coherence minor 1): the scope existence checks
// run before the value read and the base-version check, so a compare-and-swap
// with a stale base version against a MISSING scope reports that scope's own
// sentinel — never ErrValueVersionConflict. A conflict is only honest when
// the scope exists; otherwise the caller would learn "your base version is
// stale" about a namespace that does not exist at all.
func TestTranslationCompareAndSwapSentinelPrecedence(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "cas-precedence-app")

		cases := []struct {
			name          string
			applicationID string
			environment   string
			namespace     string
			locale        string
			want          error
		}{
			{name: "missing namespace", applicationID: application.ID, environment: "dev", namespace: "ghost", locale: "en", want: ErrNamespaceNotFound},
			{name: "missing environment", applicationID: application.ID, environment: "ghost", namespace: "app", locale: "en", want: ErrEnvironmentNotFound},
			{name: "missing locale", applicationID: application.ID, environment: "dev", namespace: "app", locale: "fr", want: ErrLanguageNotFound},
			{name: "unknown application", applicationID: "01UNKNOWNAPPLICATION000000000", environment: "dev", namespace: "app", locale: "en", want: ErrApplicationNotFound},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				// A stale base version (7) that would conflict if the scope
				// existed must NOT mask the scope's own sentinel.
				_, err := fixture.translations.CompareAndPutValue(ctx, c.applicationID, c.environment, c.namespace, "k", c.locale, 7, "v")
				if !errors.Is(err, c.want) {
					t.Errorf("CompareAndPutValue error = %v, want %v (sentinel precedence: scope checks precede the conflict check)", err, c.want)
				}
				if errors.Is(err, ErrValueVersionConflict) {
					t.Errorf("CompareAndPutValue error = %v must not be ErrValueVersionConflict for a missing scope", err)
				}
			})
		}
	})
}

// TestTranslationCompareAndSwapBaseZeroOnPresentKeyMissingValue proves the
// P2-008 R1 base-0 semantics gap case (tests minor 2): when the key presence
// exists but the value row is missing (DOM-009), a compare-and-swap with base
// version 0 CREATES the value at version 1 under the existing key — it must
// not conflict (the value is missing, so base 0 matches) and must not
// duplicate the key-presence row. A second base-0 write then conflicts
// because the value now exists at version 1.
func TestTranslationCompareAndSwapBaseZeroOnPresentKeyMissingValue(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "cas-base0-presentkey-app")

		// Key presence without any value (DOM-007 presence is locale-
		// independent; DOM-009 missing is the absence of a value row).
		if _, created, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "present.key"); err != nil || !created {
			t.Fatalf("PutKey = created %t, err %v", created, err)
		}
		revisionAfterKey := fixture.contentRevision(t, application.ID, "dev")

		// Base 0 on the present-key/missing-value cell creates the value.
		stored, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "present.key", "en", 0, "v1")
		if err != nil {
			t.Fatalf("CompareAndPutValue base=0 on present key: %v", err)
		}
		if stored.Version != 1 || stored.Value != "v1" {
			t.Errorf("stored = %+v, want v1 at version 1", stored)
		}

		// Exactly one key-presence row: the write reused the existing presence.
		keys, err := fixture.translations.ListKeys(ctx, application.ID, "dev", "app")
		if err != nil {
			t.Fatalf("ListKeys: %v", err)
		}
		count := 0
		for _, k := range keys {
			if k.Key == "present.key" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("key-presence rows for present.key = %d, want exactly 1", count)
		}

		// The content revision advanced exactly once for the value creation
		// (the key creation advanced it separately, before).
		if got := fixture.contentRevision(t, application.ID, "dev"); got != revisionAfterKey+1 {
			t.Errorf("content revision = %d, want %d (one advance for the value creation)", got, revisionAfterKey+1)
		}

		// A second base-0 write now conflicts: the value exists at version 1.
		if _, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "present.key", "en", 0, "v2"); !errors.Is(err, ErrValueVersionConflict) {
			t.Errorf("second base=0 error = %v, want ErrValueVersionConflict (value now present at version 1)", err)
		}
	})
}
