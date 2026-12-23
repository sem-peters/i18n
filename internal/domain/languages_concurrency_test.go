package domain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P1-007 mutator serialization discipline on both
// backends (review round 1, finding F1): every mutator takes the
// application_revisions row lock as the FIRST statement of its transaction,
// before any language-row read, so concurrent mutators on one application
// serialize and never interleave on stale reads. Each scenario runs
// barrier-synchronized goroutine pairs for concurrencyIterations iterations
// and asserts the post-condition invariants after every iteration:
// exactly one default source, contiguous positions, a readable
// OrderedLocales descriptor, and an exact structure-revision delta.

const concurrencyIterations = 100

// runPair runs two operations behind a start barrier and returns their
// errors in argument order. Each goroutine writes only its own result
// variable and wg.Wait synchronizes before the reads, so the helper is
// race-detector clean.
func runPair(opA, opB func() error) (errA, errB error) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errA = opA()
	}()
	go func() {
		defer wg.Done()
		<-start
		errB = opB()
	}()
	close(start)
	wg.Wait()
	return errA, errB
}

// revisionOf reads the application's current structure revision.
func revisionOf(t *testing.T, applications *ApplicationStore, applicationID string) int64 {
	t.Helper()
	revisions, err := applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	return revisions.StructureRevision
}

// listLocales returns the application's locales in stored position order.
func listLocales(t *testing.T, languages *LanguageStore, applicationID string) []Language {
	t.Helper()
	list, err := languages.ListForApplication(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	return list
}

// assertContiguousSet asserts the application holds exactly the wanted
// locale set (any order) at contiguous positions 0..n-1 with exactly one
// default source, and that the OrderedLocales descriptor reads cleanly.
func assertContiguousSet(t *testing.T, languages *LanguageStore, applicationID string, wantLocales []string, wantDefault string) {
	t.Helper()
	ctx := context.Background()
	list := listLocales(t, languages, applicationID)
	if len(list) != len(wantLocales) {
		t.Fatalf("languages = %v, want set %v", localesOf(list), wantLocales)
	}
	want := make(map[string]struct{}, len(wantLocales))
	for _, locale := range wantLocales {
		want[locale] = struct{}{}
	}
	defaults := 0
	defaultLocale := ""
	for index, language := range list {
		if language.Position != index {
			t.Fatalf("position gap: row %d (%s) has position %d; positions must be contiguous", index, language.Locale, language.Position)
		}
		if _, ok := want[language.Locale]; !ok {
			t.Fatalf("unexpected locale %q; want set %v", language.Locale, wantLocales)
		}
		if language.IsDefaultSource {
			defaults++
			defaultLocale = language.Locale
		}
	}
	if defaults != 1 {
		t.Fatalf("default source rows = %d, want exactly 1 (corrupt state)", defaults)
	}
	if defaultLocale != wantDefault {
		t.Fatalf("default source = %q, want %q", defaultLocale, wantDefault)
	}
	if _, err := languages.OrderedLocales(ctx, applicationID); err != nil {
		t.Fatalf("OrderedLocales must read cleanly after concurrent mutators: %v", err)
	}
}

// localesOf renders the locale tags of a row list for failure messages.
func localesOf(list []Language) []string {
	locales := make([]string, 0, len(list))
	for _, language := range list {
		locales = append(locales, fmt.Sprintf("%s@%d", language.Locale, language.Position))
	}
	return locales
}

// ensureLanguagePresent adds the locale when it is absent (sequential reset
// between iterations).
func ensureLanguagePresent(t *testing.T, languages *LanguageStore, applicationID, locale string) {
	t.Helper()
	for _, language := range listLocales(t, languages, applicationID) {
		if language.Locale == locale {
			return
		}
	}
	if _, err := languages.Add(context.Background(), applicationID, locale, false); err != nil {
		t.Fatalf("reset Add(%s): %v", locale, err)
	}
}

// ensureLanguageAbsent removes the locale when it is present (sequential
// reset between iterations). The locale must not be the default source.
func ensureLanguageAbsent(t *testing.T, languages *LanguageStore, applicationID, locale string) {
	t.Helper()
	for _, language := range listLocales(t, languages, applicationID) {
		if language.Locale == locale {
			if err := languages.Remove(context.Background(), applicationID, locale); err != nil {
				t.Fatalf("reset Remove(%s): %v", locale, err)
			}
			return
		}
	}
}

// TestConcurrentSetDefaultSourceSerialization proves two concurrent source
// reassignments can never produce two default-source rows (review F1): the
// loser blocks on the revision-row lock, re-reads the winner's committed
// state, and the single-statement flag rewrite leaves exactly one default.
func TestConcurrentSetDefaultSourceSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-source-app")
		for _, locale := range []string{"en", "de", "fr"} {
			if _, err := languages.Add(ctx, application.ID, locale, false); err != nil {
				t.Fatalf("Add(%s): %v", locale, err)
			}
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return languages.SetDefaultSource(ctx, application.ID, "de") },
				func() error { return languages.SetDefaultSource(ctx, application.ID, "fr") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: SetDefaultSource errors = %v / %v, want both nil", iteration, errA, errB)
			}
			delta := revisionOf(t, applications, application.ID) - before
			if delta < 1 || delta > 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want 1 or 2 (one no-op at most)", iteration, delta)
			}
			list := listLocales(t, languages, application.ID)
			defaults := 0
			defaultLocale := ""
			for _, language := range list {
				if language.IsDefaultSource {
					defaults++
					defaultLocale = language.Locale
				}
			}
			if defaults != 1 {
				t.Fatalf("iteration %d: default source rows = %d, want exactly 1 (concurrent reassignment corrupted state)", iteration, defaults)
			}
			if defaultLocale != "de" && defaultLocale != "fr" {
				t.Fatalf("iteration %d: default source = %q, want the last writer de or fr", iteration, defaultLocale)
			}
			if _, err := languages.OrderedLocales(ctx, application.ID); err != nil {
				t.Fatalf("iteration %d: OrderedLocales after concurrent reassignment: %v", iteration, err)
			}
		}
	})
}

// TestConcurrentRemoveSerialization proves two concurrent removals of
// different locales both commit exactly once with contiguous positions
// (review F1): the loser re-reads the winner's committed state under the
// revision-row lock.
func TestConcurrentRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-remove-app")
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureLanguagePresent(t, languages, application.ID, "de")
			ensureLanguagePresent(t, languages, application.ID, "fr")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return languages.Remove(ctx, application.ID, "de") },
				func() error { return languages.Remove(ctx, application.ID, "fr") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Remove errors = %v / %v, want both nil (distinct locales)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2 (two real removals)", iteration, delta)
			}
			assertContiguousSet(t, languages, application.ID, []string{"en"}, "en")
		}
	})
}

// TestConcurrentRemoveSameLocale proves two concurrent removals of the SAME
// locale cannot both succeed: exactly one commits and the other observes the
// committed deletion under the lock and returns ErrLanguageNotFound, so the
// revision increments exactly once (review F1: Remove must check
// RowsAffected and re-read under the lock).
func TestConcurrentRemoveSameLocale(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-remove-same-app")
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureLanguagePresent(t, languages, application.ID, "de")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return languages.Remove(ctx, application.ID, "de") },
				func() error { return languages.Remove(ctx, application.ID, "de") },
			)
			succeeded := 0
			notFound := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrLanguageNotFound):
					notFound++
				default:
					t.Fatalf("iteration %d: unexpected Remove error: %v", iteration, err)
				}
			}
			if succeeded != 1 || notFound != 1 {
				t.Fatalf("iteration %d: results = %d succeeded / %d not-found, want exactly 1/1 (double-delete race)", iteration, succeeded, notFound)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 1 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 1 (one real removal)", iteration, delta)
			}
			assertContiguousSet(t, languages, application.ID, []string{"en"}, "en")
		}
	})
}

// TestConcurrentAddRemoveSerialization proves a concurrent add and remove
// cannot leave non-contiguous positions (review F1): the remove re-reads the
// add's committed row under the lock and closes the gap set-based.
func TestConcurrentAddRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-add-remove-app")
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureLanguageAbsent(t, languages, application.ID, "de")
			ensureLanguagePresent(t, languages, application.ID, "fr")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := languages.Add(ctx, application.ID, "de", false); return err },
				func() error { return languages.Remove(ctx, application.ID, "fr") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Add/Remove errors = %v / %v, want both nil", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			// Regardless of serialization order the final list is [en, de]
			// at contiguous positions 0,1 with en as default source.
			list := listLocales(t, languages, application.ID)
			if len(list) != 2 || list[0].Locale != "en" || list[1].Locale != "de" ||
				list[0].Position != 0 || list[1].Position != 1 {
				t.Fatalf("iteration %d: languages = %v, want [en@0 de@1] contiguous", iteration, localesOf(list))
			}
			assertContiguousSet(t, languages, application.ID, []string{"en", "de"}, "en")
		}
	})
}

// TestConcurrentAddSerialization proves two concurrent adds of distinct
// locales both commit at distinct contiguous positions (review F1).
func TestConcurrentAddSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-add-app")
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureLanguageAbsent(t, languages, application.ID, "de")
			ensureLanguageAbsent(t, languages, application.ID, "fr")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := languages.Add(ctx, application.ID, "de", false); return err },
				func() error { _, err := languages.Add(ctx, application.ID, "fr", false); return err },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Add errors = %v / %v, want both nil (distinct locales)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertContiguousSet(t, languages, application.ID, []string{"en", "de", "fr"}, "en")
		}
	})
}

// TestConcurrentAddSameLocale proves two concurrent adds of the SAME locale
// cannot both commit: exactly one succeeds and the other is classified
// ErrDuplicateLanguage by the primary-key backstop, with exactly one
// revision increment (review F1/F6).
func TestConcurrentAddSameLocale(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		languages := newTestLanguageStore(t, handle, clock)
		application := createTestApplication(t, applications, "conc-add-same-app")
		if _, err := languages.Add(ctx, application.ID, "en", false); err != nil {
			t.Fatalf("Add(en): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureLanguageAbsent(t, languages, application.ID, "de")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := languages.Add(ctx, application.ID, "de", false); return err },
				func() error { _, err := languages.Add(ctx, application.ID, "de", false); return err },
			)
			succeeded := 0
			duplicates := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrDuplicateLanguage):
					duplicates++
				default:
					t.Fatalf("iteration %d: unexpected Add error: %v", iteration, err)
				}
			}
			if succeeded != 1 || duplicates != 1 {
				t.Fatalf("iteration %d: results = %d succeeded / %d duplicate, want exactly 1/1", iteration, succeeded, duplicates)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 1 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 1", iteration, delta)
			}
			assertContiguousSet(t, languages, application.ID, []string{"en", "de"}, "en")
		}
	})
}
