package domain

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P1-008 mutator serialization discipline on both
// backends (P1-010 review round 1, M2): every namespace mutator — Add,
// Remove, and UpdateDisplayName — takes the application_revisions row lock as
// the FIRST statement of its transaction, before any namespace-row read or
// write, so concurrent mutators on one application serialize and never
// interleave on stale reads. This brings the namespace store to the same
// discipline P1-007 (languages_concurrency_test.go) and P1-009
// (environments_concurrency_test.go) established; previously the mutators ran
// a pre-transaction requireApplication query outside the lock.
//
// Each scenario runs barrier-synchronized goroutine pairs for
// concurrencyIterations iterations (the shared constant and the runPair /
// revisionOf helpers live in languages_concurrency_test.go) and asserts the
// post-condition invariants after every iteration: the exact namespace slug
// set and an exact structure-revision delta. Namespaces carry no position or
// default-source invariant (unlike languages), so the invariants here are slug
// uniqueness, set membership, and revision arithmetic.

// listNamespaceSlugs returns the application's namespace slugs sorted
// ascending in ASCII byte order.
func listNamespaceSlugs(t *testing.T, namespaces *NamespaceStore, applicationID string) []string {
	t.Helper()
	list, err := namespaces.ListForApplication(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	slugs := make([]string, 0, len(list))
	for _, namespace := range list {
		slugs = append(slugs, namespace.Slug)
	}
	sort.Strings(slugs)
	return slugs
}

// assertNamespaceSet asserts the application holds exactly the wanted slug
// set (ASCII-sorted) and that the NamespaceSlugs descriptor reads cleanly.
// The comparison is by length and elements, so a nil want and an empty got
// (zero namespaces) are correctly treated as equal.
func assertNamespaceSet(t *testing.T, namespaces *NamespaceStore, applicationID string, wantSlugs []string) {
	t.Helper()
	want := append([]string(nil), wantSlugs...)
	sort.Strings(want)
	got := listNamespaceSlugs(t, namespaces, applicationID)
	if len(got) != len(want) {
		t.Fatalf("namespace slugs = %v, want set %v", got, want)
	}
	for index := range got {
		if got[index] != want[index] {
			t.Fatalf("namespace slugs = %v, want set %v", got, want)
		}
	}
	if _, err := namespaces.NamespaceSlugs(context.Background(), applicationID); err != nil {
		t.Fatalf("NamespaceSlugs must read cleanly after concurrent mutators: %v", err)
	}
}

// ensureNamespacePresent adds the slug when it is absent (sequential reset
// between iterations).
func ensureNamespacePresent(t *testing.T, namespaces *NamespaceStore, applicationID, slug string) {
	t.Helper()
	for _, existing := range listNamespaceSlugs(t, namespaces, applicationID) {
		if existing == slug {
			return
		}
	}
	if _, err := namespaces.Add(context.Background(), applicationID, slug, "Name "+slug); err != nil {
		t.Fatalf("reset Add(%s): %v", slug, err)
	}
}

// ensureNamespaceAbsent removes the slug when it is present (sequential reset
// between iterations).
func ensureNamespaceAbsent(t *testing.T, namespaces *NamespaceStore, applicationID, slug string) {
	t.Helper()
	for _, existing := range listNamespaceSlugs(t, namespaces, applicationID) {
		if existing == slug {
			if err := namespaces.Remove(context.Background(), applicationID, slug); err != nil {
				t.Fatalf("reset Remove(%s): %v", slug, err)
			}
			return
		}
	}
}

// TestConcurrentNamespaceAddSerialization proves two concurrent adds of
// distinct slugs both commit exactly once (review M2): the loser blocks on
// the revision-row lock, then observes the winner's committed state.
func TestConcurrentNamespaceAddSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-add-app")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureNamespaceAbsent(t, namespaces, application.ID, "app")
			ensureNamespaceAbsent(t, namespaces, application.ID, "admin")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := namespaces.Add(ctx, application.ID, "app", "App"); return err },
				func() error { _, err := namespaces.Add(ctx, application.ID, "admin", "Admin"); return err },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Add errors = %v / %v, want both nil (distinct slugs)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertNamespaceSet(t, namespaces, application.ID, []string{"app", "admin"})
		}
	})
}

// TestConcurrentNamespaceAddSameSlug proves two concurrent adds of the SAME
// slug cannot both commit: exactly one succeeds and the other is classified
// ErrDuplicateNamespaceSlug by the primary-key backstop under the lock, with
// exactly one revision increment (review M2).
func TestConcurrentNamespaceAddSameSlug(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-add-same-app")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureNamespaceAbsent(t, namespaces, application.ID, "app")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := namespaces.Add(ctx, application.ID, "app", "App"); return err },
				func() error { _, err := namespaces.Add(ctx, application.ID, "app", "App"); return err },
			)
			succeeded := 0
			duplicates := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrDuplicateNamespaceSlug):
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
			assertNamespaceSet(t, namespaces, application.ID, []string{"app"})
		}
	})
}

// TestConcurrentNamespaceRemoveSerialization proves two concurrent removals
// of distinct slugs both commit exactly once (review M2).
func TestConcurrentNamespaceRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-remove-app")
		ensureNamespacePresent(t, namespaces, application.ID, "base")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureNamespacePresent(t, namespaces, application.ID, "app")
			ensureNamespacePresent(t, namespaces, application.ID, "admin")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return namespaces.Remove(ctx, application.ID, "app") },
				func() error { return namespaces.Remove(ctx, application.ID, "admin") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Remove errors = %v / %v, want both nil (distinct slugs)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertNamespaceSet(t, namespaces, application.ID, []string{"base"})
		}
	})
}

// TestConcurrentNamespaceRemoveSameSlug proves two concurrent removals of the
// SAME slug cannot both succeed: exactly one commits and the other observes
// the committed deletion under the lock and returns ErrNamespaceNotFound, so
// the revision increments exactly once (review M2: Remove must check
// RowsAffected under the lock).
func TestConcurrentNamespaceRemoveSameSlug(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-remove-same-app")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureNamespacePresent(t, namespaces, application.ID, "app")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return namespaces.Remove(ctx, application.ID, "app") },
				func() error { return namespaces.Remove(ctx, application.ID, "app") },
			)
			succeeded := 0
			notFound := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrNamespaceNotFound):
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
			assertNamespaceSet(t, namespaces, application.ID, nil)
		}
	})
}

// TestConcurrentNamespaceAddRemoveSerialization proves a concurrent add and
// remove of distinct slugs both commit exactly once (review M2): each
// mutator re-reads the other's committed state under the lock.
func TestConcurrentNamespaceAddRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-add-remove-app")
		ensureNamespacePresent(t, namespaces, application.ID, "base")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureNamespaceAbsent(t, namespaces, application.ID, "app")
			ensureNamespacePresent(t, namespaces, application.ID, "admin")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := namespaces.Add(ctx, application.ID, "app", "App"); return err },
				func() error { return namespaces.Remove(ctx, application.ID, "admin") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Add/Remove errors = %v / %v, want both nil", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertNamespaceSet(t, namespaces, application.ID, []string{"app", "base"})
		}
	})
}

// TestConcurrentNamespaceUpdateDisplayNameSerialization proves two concurrent
// display-name updates both commit without corrupting the row (review M2):
// display metadata never increments the structure revision (DOM-011), each
// mutator reads the row inside the transaction under the lock, and the final
// display name is the last writer's.
func TestConcurrentNamespaceUpdateDisplayNameSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, namespaces, _ := newNamespaceFixture(t, handle)
		application := createTestApplication(t, applications, "conc-ns-rename-app")
		ensureNamespacePresent(t, namespaces, application.ID, "app")

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := namespaces.UpdateDisplayName(ctx, application.ID, "app", "Name A"); return err },
				func() error { _, err := namespaces.UpdateDisplayName(ctx, application.ID, "app", "Name B"); return err },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: UpdateDisplayName errors = %v / %v, want both nil", iteration, errA, errB)
			}
			// Display metadata never moves the structure revision (DOM-011).
			if delta := revisionOf(t, applications, application.ID) - before; delta != 0 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want 0 (display metadata)", iteration, delta)
			}
			stored, err := namespaces.Get(ctx, application.ID, "app")
			if err != nil {
				t.Fatalf("iteration %d: Get: %v", iteration, err)
			}
			if stored.DisplayName != "Name A" && stored.DisplayName != "Name B" {
				t.Fatalf("iteration %d: display name = %q, want the last writer's (Name A or Name B)", iteration, stored.DisplayName)
			}
			if stored.Slug != "app" {
				t.Fatalf("iteration %d: slug = %q, want the immutable slug app", iteration, stored.Slug)
			}
		}
	})
}
