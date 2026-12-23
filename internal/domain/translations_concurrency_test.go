package domain

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P2-006 translation mutator serialization discipline on
// both backends (the same review-round-1 F1 rule the P1-007/P1-008/P1-009
// stores established): every translation mutator takes the
// application_revisions row lock as the FIRST statement of its transaction,
// before any translation-row read or write, so concurrent mutators on one
// application serialize and never interleave on stale reads.
//
// Each scenario runs barrier-synchronized goroutine pairs for
// concurrencyIterations iterations (the shared constant and the runPair
// helper live in languages_concurrency_test.go) and asserts the post-condition
// invariants after every iteration: exact per-value versions, exact content-
// revision deltas, and honest conflict classification.

// newConcurrentTranslationFixture builds the fixture and a known structure
// (languages en/de, namespace app, environment dev) for one concurrency
// scenario.
func newConcurrentTranslationFixture(t *testing.T, handle *contract.Handle, slug string) (*translationFixture, Application) {
	t.Helper()
	fixture := newTranslationFixture(t, handle)
	application := fixture.createApplication(t, slug)
	background := context.Background()
	for _, locale := range []string{"en", "de"} {
		if _, err := fixture.languages.Add(background, application.ID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	if _, err := fixture.namespaces.Add(background, application.ID, "app", "App"); err != nil {
		t.Fatalf("Add namespace: %v", err)
	}
	if _, err := fixture.environments.Create(background, application.ID, "dev", "Dev"); err != nil {
		t.Fatalf("Create environment: %v", err)
	}
	return fixture, application
}

// TestTranslationConcurrentCompareAndSwap proves that two concurrent
// compare-and-swap writes to the same missing value with base version 0
// serialize on the revision-row lock: exactly one creates the value and the
// other is classified ErrValueVersionConflict, so a same-value race is
// detected instead of silently overwriting (DOM-011, RT-001 precursor).
func TestTranslationConcurrentCompareAndSwap(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "cas-race-app")
		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			key := "k" + strconv.Itoa(iteration)
			errA, errB := runPair(
				func() error {
					_, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", key, "en", 0, "A")
					return err
				},
				func() error {
					_, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", key, "en", 0, "B")
					return err
				},
			)
			// Exactly one winner; the loser conflicts honestly.
			if (errA == nil) == (errB == nil) {
				t.Fatalf("iteration %d: errA=%v errB=%v, want exactly one success", iteration, errA, errB)
			}
			loser := errA
			if errA == nil {
				loser = errB
			}
			if !errors.Is(loser, ErrValueVersionConflict) {
				t.Fatalf("iteration %d: loser error = %v, want ErrValueVersionConflict", iteration, loser)
			}
			// The winner's value is stored at version 1, exactly one row.
			stored, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", key, "en")
			if err != nil || !present {
				t.Fatalf("iteration %d: GetValue = present %t, err %v", iteration, present, err)
			}
			if stored.Version != 1 {
				t.Errorf("iteration %d: Version = %d, want 1", iteration, stored.Version)
			}
			if stored.Value != "A" && stored.Value != "B" {
				t.Errorf("iteration %d: Value = %q, want A or B", iteration, stored.Value)
			}
		}
		// Each iteration created exactly one value and advanced the environment
		// content revision exactly once.
		if got := fixture.contentRevision(t, application.ID, "dev"); got != int64(concurrencyIterations) {
			t.Errorf("dev content revision = %d, want %d", got, concurrencyIterations)
		}
	})
}

// TestTranslationConcurrentIndependentValues proves that concurrent writes to
// independent keys and locales commit independently (DOM-011, RT-001): both
// succeed, both values are present, and the environment content revision
// advances by exactly two.
func TestTranslationConcurrentIndependentValues(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "independent-app")
		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			keyA := "a" + strconv.Itoa(iteration)
			keyB := "b" + strconv.Itoa(iteration)
			errA, errB := runPair(
				func() error {
					_, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", keyA, "en", "A")
					return err
				},
				func() error {
					_, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", keyB, "de", "B")
					return err
				},
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: independent writes errA=%v errB=%v, want both nil", iteration, errA, errB)
			}
			for _, key := range []struct{ key, locale string }{{keyA, "en"}, {keyB, "de"}} {
				if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", key.key, key.locale); err != nil || !present {
					t.Fatalf("iteration %d: GetValue %s/%s = present %t, err %v", iteration, key.key, key.locale, present, err)
				}
			}
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != int64(2*concurrencyIterations) {
			t.Errorf("dev content revision = %d, want %d", got, 2*concurrencyIterations)
		}
	})
}

// TestTranslationConcurrentSameValueUnconditional proves that two concurrent
// unconditional writes to the same value serialize without a stale-read
// interleaving: both observe the latest committed state, so the per-value
// version advances by exactly two and the content revision by exactly two —
// never a lost update that reads a stale version.
func TestTranslationConcurrentSameValueUnconditional(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "same-value-app")
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
			t.Fatalf("seed PutValue: %v", err)
		}
		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			before := fixture.contentRevision(t, application.ID, "dev")
			errA, errB := runPair(
				func() error {
					_, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "A"+strconv.Itoa(iteration))
					return err
				},
				func() error {
					_, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "B"+strconv.Itoa(iteration))
					return err
				},
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: errA=%v errB=%v, want both nil", iteration, errA, errB)
			}
			stored, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
			if err != nil || !present {
				t.Fatalf("iteration %d: GetValue = present %t, err %v", iteration, present, err)
			}
			// The version advanced by exactly two from the seed: no lost update.
			wantVersion := int64(1 + 2*(iteration+1))
			if stored.Version != wantVersion {
				t.Fatalf("iteration %d: Version = %d, want %d (no lost update)", iteration, stored.Version, wantVersion)
			}
			if got := fixture.contentRevision(t, application.ID, "dev"); got != before+2 {
				t.Fatalf("iteration %d: content revision = %d, want %d", iteration, got, before+2)
			}
		}
	})
}

// TestTranslationConcurrentPutKey proves that two concurrent PutKey calls for
// the same key serialize: exactly one creates the presence row and the other
// is an actual-change no-op, leaving exactly one row and one content-revision
// increment.
func TestTranslationConcurrentPutKey(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture, application := newConcurrentTranslationFixture(t, handle, "putkey-race-app")
		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			key := "k" + strconv.Itoa(iteration)
			var createdA, createdB bool
			errA, errB := runPair(
				func() error {
					var err error
					_, createdA, err = fixture.translations.PutKey(ctx, application.ID, "dev", "app", key)
					return err
				},
				func() error {
					var err error
					_, createdB, err = fixture.translations.PutKey(ctx, application.ID, "dev", "app", key)
					return err
				},
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: errA=%v errB=%v, want both nil", iteration, errA, errB)
			}
			if createdA == createdB {
				t.Fatalf("iteration %d: createdA=%t createdB=%t, want exactly one creator", iteration, createdA, createdB)
			}
			keys, err := fixture.translations.ListKeys(ctx, application.ID, "dev", "app")
			if err != nil {
				t.Fatalf("iteration %d: ListKeys: %v", iteration, err)
			}
			if len(keys) != iteration+1 {
				t.Fatalf("iteration %d: ListKeys = %d keys, want %d (no duplicate presence row)", iteration, len(keys), iteration+1)
			}
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != int64(concurrencyIterations) {
			t.Errorf("dev content revision = %d, want %d", got, concurrencyIterations)
		}
	})
}
