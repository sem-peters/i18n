package domain

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file proves the P1-009 mutator serialization discipline on both
// backends (the same review-round-1 F1 rule P1-007 established): every
// environment mutator takes the application_revisions row lock as the FIRST
// statement of its transaction, before any environment-row read, so
// concurrent mutators on one application serialize and never interleave on
// stale reads. Each scenario runs barrier-synchronized goroutine pairs for
// concurrencyIterations iterations and asserts the post-condition invariants
// after every iteration: contiguous positions 0..n-1, the exact environment
// set, a readable EnvironmentLinearOrder descriptor, and an exact
// structure-revision delta. The pair runner (runPair), the revision reader
// (revisionOf), and the iteration count are shared with
// languages_concurrency_test.go.

// listEnvironments returns the application's environment rows in stored
// position order.
func listEnvironments(t *testing.T, environments *EnvironmentStore, applicationID string) []Environment {
	t.Helper()
	list, err := environments.ListForApplication(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	return list
}

// environmentsOf renders the slugs and positions of a row list for failure
// messages.
func environmentsOf(list []Environment) []string {
	rendered := make([]string, 0, len(list))
	for _, environment := range list {
		rendered = append(rendered, fmt.Sprintf("%s@%d", environment.Slug, environment.Position))
	}
	return rendered
}

// assertContiguousEnvironmentSet asserts the application holds exactly the
// wanted environment set (any order) at contiguous positions 0..n-1, and that
// the EnvironmentOrder descriptor reads cleanly.
func assertContiguousEnvironmentSet(t *testing.T, environments *EnvironmentStore, applicationID string, wantSlugs []string) {
	t.Helper()
	ctx := context.Background()
	list := listEnvironments(t, environments, applicationID)
	if len(list) != len(wantSlugs) {
		t.Fatalf("environments = %v, want set %v", environmentsOf(list), wantSlugs)
	}
	want := make(map[string]struct{}, len(wantSlugs))
	for _, slug := range wantSlugs {
		want[slug] = struct{}{}
	}
	for index, environment := range list {
		if environment.Position != index {
			t.Fatalf("position gap: row %d (%s) has position %d; positions must be contiguous", index, environment.Slug, environment.Position)
		}
		if _, ok := want[environment.Slug]; !ok {
			t.Fatalf("unexpected environment %q; want set %v", environment.Slug, wantSlugs)
		}
		if environment.ContentRevision != 0 {
			t.Fatalf("environment %q content revision = %d, want 0 (reordering and removal never change values)", environment.Slug, environment.ContentRevision)
		}
	}
	if _, err := environments.EnvironmentOrder(ctx, applicationID); err != nil {
		t.Fatalf("EnvironmentOrder must read cleanly after concurrent mutators: %v", err)
	}
}

// ensureEnvironmentPresent creates the environment when it is absent
// (sequential reset between iterations).
func ensureEnvironmentPresent(t *testing.T, environments *EnvironmentStore, applicationID, slug string) {
	t.Helper()
	for _, environment := range listEnvironments(t, environments, applicationID) {
		if environment.Slug == slug {
			return
		}
	}
	if _, err := environments.Create(context.Background(), applicationID, slug, "Name "+slug); err != nil {
		t.Fatalf("reset Create(%s): %v", slug, err)
	}
}

// ensureEnvironmentAbsent removes the environment when it is present
// (sequential reset between iterations).
func ensureEnvironmentAbsent(t *testing.T, environments *EnvironmentStore, applicationID, slug string) {
	t.Helper()
	for _, environment := range listEnvironments(t, environments, applicationID) {
		if environment.Slug == slug {
			if err := environments.Remove(context.Background(), applicationID, slug); err != nil {
				t.Fatalf("reset Remove(%s): %v", slug, err)
			}
			return
		}
	}
}

// TestConcurrentEnvironmentCreateSerialization proves two concurrent creates
// of distinct slugs both commit at distinct contiguous positions (review F1).
func TestConcurrentEnvironmentCreateSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-create-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentAbsent(t, environments, application.ID, "staging")
			ensureEnvironmentAbsent(t, environments, application.ID, "prod")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := environments.Create(ctx, application.ID, "staging", "Staging"); return err },
				func() error { _, err := environments.Create(ctx, application.ID, "prod", "Production"); return err },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Create errors = %v / %v, want both nil (distinct slugs)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging", "prod"})
		}
	})
}

// TestConcurrentEnvironmentCreateSameSlug proves two concurrent creates of
// the SAME slug cannot both commit: exactly one succeeds and the other is
// classified ErrDuplicateEnvironmentSlug by the primary-key backstop, with
// exactly one revision increment (review F1/F6).
func TestConcurrentEnvironmentCreateSameSlug(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-create-same-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentAbsent(t, environments, application.ID, "staging")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := environments.Create(ctx, application.ID, "staging", "Staging"); return err },
				func() error { _, err := environments.Create(ctx, application.ID, "staging", "Staging"); return err },
			)
			succeeded := 0
			duplicates := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrDuplicateEnvironmentSlug):
					duplicates++
				default:
					t.Fatalf("iteration %d: unexpected Create error: %v", iteration, err)
				}
			}
			if succeeded != 1 || duplicates != 1 {
				t.Fatalf("iteration %d: results = %d succeeded / %d duplicate, want exactly 1/1", iteration, succeeded, duplicates)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 1 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 1", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging"})
		}
	})
}

// TestConcurrentEnvironmentRemoveSerialization proves two concurrent removals
// of different environments both commit exactly once with contiguous
// positions (review F1): the loser re-reads the winner's committed state
// under the revision-row lock.
func TestConcurrentEnvironmentRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-remove-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentPresent(t, environments, application.ID, "staging")
			ensureEnvironmentPresent(t, environments, application.ID, "prod")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return environments.Remove(ctx, application.ID, "staging") },
				func() error { return environments.Remove(ctx, application.ID, "prod") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Remove errors = %v / %v, want both nil (distinct slugs)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2 (two real removals)", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev"})
		}
	})
}

// TestConcurrentEnvironmentRemoveSameSlug proves two concurrent removals of
// the SAME environment cannot both succeed: exactly one commits and the other
// observes the committed deletion under the lock and returns
// ErrEnvironmentNotFound, so the revision increments exactly once (review
// F1: Remove must check RowsAffected and re-read under the lock).
func TestConcurrentEnvironmentRemoveSameSlug(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-remove-same-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentPresent(t, environments, application.ID, "staging")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return environments.Remove(ctx, application.ID, "staging") },
				func() error { return environments.Remove(ctx, application.ID, "staging") },
			)
			succeeded := 0
			notFound := 0
			for _, err := range []error{errA, errB} {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, ErrEnvironmentNotFound):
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
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev"})
		}
	})
}

// TestConcurrentEnvironmentCreateRemoveSerialization proves a concurrent
// create and remove cannot leave non-contiguous positions (review F1): the
// remove re-reads the create's committed row under the lock and closes the
// gap set-based.
func TestConcurrentEnvironmentCreateRemoveSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-create-remove-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentAbsent(t, environments, application.ID, "staging")
			ensureEnvironmentPresent(t, environments, application.ID, "prod")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := environments.Create(ctx, application.ID, "staging", "Staging"); return err },
				func() error { return environments.Remove(ctx, application.ID, "prod") },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Create/Remove errors = %v / %v, want both nil", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging"})
		}
	})
}

// TestConcurrentEnvironmentInsertSerialization proves two concurrent inserts
// at the same explicit position both commit with contiguous positions
// (review F1): the loser re-reads the winner's committed state under the
// revision-row lock and opens its gap against the newest row versions.
func TestConcurrentEnvironmentInsertSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-insert-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentAbsent(t, environments, application.ID, "staging")
			ensureEnvironmentAbsent(t, environments, application.ID, "prod")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { _, err := environments.Insert(ctx, application.ID, "staging", "Staging", 0); return err },
				func() error { _, err := environments.Insert(ctx, application.ID, "prod", "Production", 0); return err },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Insert errors = %v / %v, want both nil (distinct slugs)", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging", "prod"})
		}
	})
}

// TestConcurrentEnvironmentUpdateDisplayNameSerialization proves two
// concurrent display-name updates on the SAME environment serialize under the
// revision-row lock (P1-009 review round 1, F1): both commit, the final name
// is one of the two writers, the structure revision never moves (display
// metadata never increments it, DOM-011/ADR-0017), and the row stays
// consistent. Before the F1 fix this method pre-read outside the transaction,
// which could return a stale row under a concurrent reorder.
func TestConcurrentEnvironmentUpdateDisplayNameSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-rename-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error {
					_, err := environments.UpdateDisplayName(ctx, application.ID, "dev", "Alpha")
					return err
				},
				func() error {
					_, err := environments.UpdateDisplayName(ctx, application.ID, "dev", "Beta")
					return err
				},
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: UpdateDisplayName errors = %v / %v, want both nil", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 0 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want 0 (display metadata never increments it)", iteration, delta)
			}
			stored, err := environments.Get(ctx, application.ID, "dev")
			if err != nil {
				t.Fatalf("iteration %d: Get: %v", iteration, err)
			}
			if stored.DisplayName != "Alpha" && stored.DisplayName != "Beta" {
				t.Fatalf("iteration %d: display name = %q, want the last writer Alpha or Beta", iteration, stored.DisplayName)
			}
			if stored.Position != 0 || stored.ContentRevision != 0 {
				t.Fatalf("iteration %d: row = %+v, want position 0 and content revision 0 untouched", iteration, stored)
			}
		}
	})
}

// TestConcurrentEnvironmentUpdateDisplayNameReorder proves a concurrent
// display-name update and reorder serialize cleanly (P1-009 review round 1,
// F1): both commit, the rename is durable, positions stay contiguous, and
// every error is honestly classified — never a stale read and never a
// misclassified sentinel.
func TestConcurrentEnvironmentUpdateDisplayNameReorder(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-rename-reorder-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			// Reset to the canonical order and name so every iteration starts
			// from the same state.
			if err := environments.Reorder(ctx, application.ID, []string{"dev", "staging", "prod"}); err != nil {
				t.Fatalf("iteration %d: reset Reorder: %v", iteration, err)
			}
			if _, err := environments.UpdateDisplayName(ctx, application.ID, "dev", "Name dev"); err != nil {
				t.Fatalf("iteration %d: reset UpdateDisplayName: %v", iteration, err)
			}
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error {
					_, err := environments.UpdateDisplayName(ctx, application.ID, "dev", "Renamed")
					return err
				},
				func() error {
					return environments.Reorder(ctx, application.ID, []string{"prod", "staging", "dev"})
				},
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: UpdateDisplayName/Reorder errors = %v / %v, want both nil", iteration, errA, errB)
			}
			// Exactly one structure-revision increment: the reorder's; the
			// display-name update never increments it.
			if delta := revisionOf(t, applications, application.ID) - before; delta != 1 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 1 (the reorder)", iteration, delta)
			}
			// The rename is durable regardless of serialization order, and
			// the order is exactly the reorder target at contiguous positions.
			stored, err := environments.Get(ctx, application.ID, "dev")
			if err != nil {
				t.Fatalf("iteration %d: Get: %v", iteration, err)
			}
			if stored.DisplayName != "Renamed" {
				t.Fatalf("iteration %d: display name = %q, want Renamed (durable under concurrent reorder)", iteration, stored.DisplayName)
			}
			if stored.Position != 2 {
				t.Fatalf("iteration %d: dev position = %d, want 2 (reorder target)", iteration, stored.Position)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging", "prod"})
		}
	})
}

// TestConcurrentEnvironmentUpdateDisplayNameRemove proves a concurrent
// display-name update and removal of the SAME environment classify honestly
// (P1-009 review round 1, F1): the removal always commits; the update either
// commits first or observes the committed deletion under the lock and returns
// ErrEnvironmentNotFound — never ErrApplicationNotFound and never a silent
// success on a deleted row.
func TestConcurrentEnvironmentUpdateDisplayNameRemove(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-rename-remove-app")
		if _, err := environments.Create(ctx, application.ID, "dev", "Development"); err != nil {
			t.Fatalf("Create(dev): %v", err)
		}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			ensureEnvironmentPresent(t, environments, application.ID, "staging")
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error {
					_, err := environments.UpdateDisplayName(ctx, application.ID, "staging", "Renamed")
					return err
				},
				func() error { return environments.Remove(ctx, application.ID, "staging") },
			)
			if errB != nil {
				t.Fatalf("iteration %d: Remove error = %v, want nil (the row exists)", iteration, errB)
			}
			switch {
			case errA == nil:
				// The update serialized first and committed; the remove then
				// deleted the row.
			case errors.Is(errA, ErrEnvironmentNotFound):
				// The remove serialized first; the update observed the
				// committed deletion under the lock.
			default:
				t.Fatalf("iteration %d: unexpected UpdateDisplayName error: %v (want nil or ErrEnvironmentNotFound, never a misclassified sentinel)", iteration, errA)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 1 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 1 (the removal)", iteration, delta)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev"})
		}
	})
}

// TestConcurrentEnvironmentReorderSerialization proves two concurrent
// reorders both commit as serialized last-writer-wins with contiguous
// positions (review F1): each reorder validates its permutation against the
// latest committed state under the revision-row lock.
func TestConcurrentEnvironmentReorderSerialization(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)
		environments := NewEnvironmentStore(handle.DB, handle.Backend, WithClock(clock.Now))
		application := createTestApplication(t, applications, "conc-env-reorder-app")
		for _, slug := range []string{"dev", "staging", "prod"} {
			if _, err := environments.Create(ctx, application.ID, slug, "Name "+slug); err != nil {
				t.Fatalf("Create(%q): %v", slug, err)
			}
		}
		orderA := []string{"prod", "staging", "dev"}
		orderB := []string{"staging", "dev", "prod"}

		for iteration := 0; iteration < concurrencyIterations; iteration++ {
			// Reset to the canonical order so both target orders are real
			// changes regardless of serialization order.
			if err := environments.Reorder(ctx, application.ID, []string{"dev", "staging", "prod"}); err != nil {
				t.Fatalf("iteration %d: reset Reorder: %v", iteration, err)
			}
			before := revisionOf(t, applications, application.ID)
			errA, errB := runPair(
				func() error { return environments.Reorder(ctx, application.ID, orderA) },
				func() error { return environments.Reorder(ctx, application.ID, orderB) },
			)
			if errA != nil || errB != nil {
				t.Fatalf("iteration %d: Reorder errors = %v / %v, want both nil", iteration, errA, errB)
			}
			if delta := revisionOf(t, applications, application.ID) - before; delta != 2 {
				t.Fatalf("iteration %d: structureRevision delta = %d, want exactly 2 (two real reorders)", iteration, delta)
			}
			// The final order is exactly one of the two targets (serialized
			// last writer wins), at contiguous positions.
			list := listEnvironments(t, environments, application.ID)
			got := make([]string, 0, len(list))
			for _, environment := range list {
				got = append(got, environment.Slug)
			}
			matchesA := len(got) == len(orderA)
			matchesB := len(got) == len(orderB)
			for index := range got {
				if got[index] != orderA[index] {
					matchesA = false
				}
				if got[index] != orderB[index] {
					matchesB = false
				}
			}
			if !matchesA && !matchesB {
				t.Fatalf("iteration %d: final order = %v, want exactly %v or %v", iteration, got, orderA, orderB)
			}
			assertContiguousEnvironmentSet(t, environments, application.ID, []string{"dev", "staging", "prod"})
		}
	})
}
