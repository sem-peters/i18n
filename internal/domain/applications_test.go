package domain

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestApplicationCreateAndLookup covers application CRUD on both backends:
// create, get by slug, get by ID, list, and display-name mutation.
func TestApplicationCreateAndLookup(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, clock := newTestStores(t, handle)

		application, err := applications.Create(ctx, "my-app", "My App")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if application.ID == "" || len(application.ID) != 26 {
			t.Errorf("application ID = %q, want a 26-character ULID", application.ID)
		}
		if application.Slug != "my-app" || application.DisplayName != "My App" {
			t.Errorf("application = %+v", application)
		}
		if !application.CreatedAt.Equal(clock.Now()) || !application.UpdatedAt.Equal(clock.Now()) {
			t.Errorf("timestamps = %v/%v, want the injected clock %v", application.CreatedAt, application.UpdatedAt, clock.Now())
		}

		bySlug, err := applications.BySlug(ctx, "my-app")
		if err != nil {
			t.Fatalf("BySlug: %v", err)
		}
		if bySlug.ID != application.ID {
			t.Errorf("BySlug ID = %q, want %q", bySlug.ID, application.ID)
		}
		byID, err := applications.ByID(ctx, application.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if byID.Slug != "my-app" {
			t.Errorf("ByID slug = %q, want my-app", byID.Slug)
		}

		// A second application lists in deterministic slug order.
		if _, err := applications.Create(ctx, "another-app", "Another App"); err != nil {
			t.Fatalf("Create second: %v", err)
		}
		list, err := applications.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) != 2 || list[0].Slug != "another-app" || list[1].Slug != "my-app" {
			t.Errorf("List = %+v, want [another-app my-app] in slug order", list)
		}

		// Display names are mutable; the slug is not (see the immutability
		// test below).
		clock.Advance(1000)
		updated, err := applications.UpdateDisplayName(ctx, application.ID, "Renamed App")
		if err != nil {
			t.Fatalf("UpdateDisplayName: %v", err)
		}
		if updated.DisplayName != "Renamed App" || updated.Slug != "my-app" {
			t.Errorf("updated = %+v, want display name change only", updated)
		}
		if !updated.UpdatedAt.Equal(clock.Now()) {
			t.Errorf("UpdatedAt = %v, want the advanced clock %v", updated.UpdatedAt, clock.Now())
		}
		if !updated.CreatedAt.Equal(application.CreatedAt) {
			t.Errorf("CreatedAt changed: %v -> %v", application.CreatedAt, updated.CreatedAt)
		}
		reloaded, err := applications.ByID(ctx, application.ID)
		if err != nil {
			t.Fatalf("ByID after update: %v", err)
		}
		if reloaded.DisplayName != "Renamed App" || reloaded.Slug != "my-app" {
			t.Errorf("reloaded = %+v", reloaded)
		}
	})
}

// TestApplicationCreateValidation covers slug and display-name validation and
// instance-unique slug enforcement.
func TestApplicationCreateValidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, _ := newTestStores(t, handle)

		for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b", strings.Repeat("a", 33)} {
			if _, err := applications.Create(ctx, slug, "Name"); !errors.Is(err, ErrInvalidSlug) {
				t.Errorf("Create(%q) error = %v, want ErrInvalidSlug", slug, err)
			}
		}
		for _, name := range []string{"", " padded", strings.Repeat("x", 201)} {
			if _, err := applications.Create(ctx, "valid-slug", name); !errors.Is(err, ErrInvalidDisplayName) {
				t.Errorf("Create(name %q) error = %v, want ErrInvalidDisplayName", name, err)
			}
		}
		if countRows(t, handle, "applications") != 0 {
			t.Error("invalid creates persisted rows")
		}

		if _, err := applications.Create(ctx, "dup-slug", "First"); err != nil {
			t.Fatalf("Create first: %v", err)
		}
		if _, err := applications.Create(ctx, "dup-slug", "Second"); !errors.Is(err, ErrDuplicateApplicationSlug) {
			t.Errorf("duplicate slug error = %v, want ErrDuplicateApplicationSlug", err)
		}
		// The same slug text is instance-unique, so a second application must
		// use a different slug; environment/namespace uniqueness within an
		// application is exercised by the P1-008/P1-009 tasks.
		if countRows(t, handle, "applications") != 1 {
			t.Error("duplicate create persisted a row")
		}

		if _, err := applications.BySlug(ctx, "missing"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("BySlug missing error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := applications.ByID(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ByID missing error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestApplicationSlugImmutability proves slugs are immutable at the
// persistence layer: an explicit slug-change attempt is rejected with
// ErrImmutableSlug and nothing is written, while display names remain
// mutable through the same guarded path.
func TestApplicationSlugImmutability(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "immutable-app")

		// A full-row save that changes the slug is rejected before any write.
		_, err := applications.Save(ctx, Application{
			ID:          application.ID,
			Slug:        "renamed-app",
			DisplayName: "Renamed",
		})
		if !errors.Is(err, ErrImmutableSlug) {
			t.Fatalf("Save with changed slug error = %v, want ErrImmutableSlug", err)
		}
		stored, err := applications.ByID(ctx, application.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if stored.Slug != "immutable-app" || stored.DisplayName != "Test Application" {
			t.Errorf("stored row changed after rejected save: %+v", stored)
		}

		// The same guarded path accepts a display-name-only change.
		updated, err := applications.Save(ctx, Application{
			ID:          application.ID,
			Slug:        "immutable-app",
			DisplayName: "New Name",
		})
		if err != nil {
			t.Fatalf("Save with same slug: %v", err)
		}
		if updated.Slug != "immutable-app" || updated.DisplayName != "New Name" {
			t.Errorf("updated = %+v", updated)
		}

		// Unknown applications are reported honestly through the same path.
		if _, err := applications.Save(ctx, Application{ID: "01MISSING000000000000000001", Slug: "x", DisplayName: "X"}); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Save unknown ID error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := applications.UpdateDisplayName(ctx, "01MISSING000000000000000001", "X"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("UpdateDisplayName unknown ID error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := applications.UpdateDisplayName(ctx, application.ID, ""); !errors.Is(err, ErrInvalidDisplayName) {
			t.Errorf("UpdateDisplayName empty error = %v, want ErrInvalidDisplayName", err)
		}
	})
}

// TestApplicationRevisions covers the approved revision metadata primitive
// (DOM-011): defaults at creation, atomic allocation, and per-application
// isolation.
func TestApplicationRevisions(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		applications, _, _, _, _ := newTestStores(t, handle)
		application := createTestApplication(t, applications, "revision-app")
		other := createTestApplication(t, applications, "other-app")

		revisions, err := applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if revisions.StructureRevision != InitialStructureRevision || revisions.RealtimeSequence != InitialRealtimeSequence {
			t.Errorf("initial revisions = %+v, want structure %d sequence %d",
				revisions, InitialStructureRevision, InitialRealtimeSequence)
		}
		if revisions.ApplicationID != application.ID {
			t.Errorf("revisions application ID = %q, want %q", revisions.ApplicationID, application.ID)
		}

		next, err := applications.AdvanceStructureRevision(ctx, application.ID)
		if err != nil {
			t.Fatalf("AdvanceStructureRevision: %v", err)
		}
		if next != 2 {
			t.Errorf("AdvanceStructureRevision = %d, want 2", next)
		}
		next, err = applications.AdvanceStructureRevision(ctx, application.ID)
		if err != nil {
			t.Fatalf("AdvanceStructureRevision second: %v", err)
		}
		if next != 3 {
			t.Errorf("second AdvanceStructureRevision = %d, want 3", next)
		}
		sequence, err := applications.AdvanceRealtimeSequence(ctx, application.ID)
		if err != nil {
			t.Fatalf("AdvanceRealtimeSequence: %v", err)
		}
		if sequence != 1 {
			t.Errorf("AdvanceRealtimeSequence = %d, want 1", sequence)
		}

		revisions, err = applications.Revisions(ctx, application.ID)
		if err != nil {
			t.Fatalf("Revisions after advances: %v", err)
		}
		if revisions.StructureRevision != 3 || revisions.RealtimeSequence != 1 {
			t.Errorf("revisions after advances = %+v, want structure 3 sequence 1", revisions)
		}

		// Unrelated applications must not invalidate an operation (DOM-011).
		otherRevisions, err := applications.Revisions(ctx, other.ID)
		if err != nil {
			t.Fatalf("Revisions other: %v", err)
		}
		if otherRevisions.StructureRevision != 1 || otherRevisions.RealtimeSequence != 0 {
			t.Errorf("other application revisions = %+v, want untouched defaults", otherRevisions)
		}

		if _, err := applications.Revisions(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("Revisions missing error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := applications.AdvanceStructureRevision(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("AdvanceStructureRevision missing error = %v, want ErrApplicationNotFound", err)
		}
		if _, err := applications.AdvanceRealtimeSequence(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("AdvanceRealtimeSequence missing error = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestApplicationCreateAtomicity proves the application row and its approved
// revision metadata row commit atomically: a before-commit failure leaves
// neither row, on both backends.
func TestApplicationCreateAtomicity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		clock := newManualClock()
		hooks := &failBeforeCommitHooks{err: errors.New("injected before-commit failure")}
		applications := NewApplicationStore(handle.DB, handle.Backend,
			WithClock(clock.Now), WithTxHooks(hooks))

		if _, err := applications.Create(ctx, "atomic-app", "Atomic App"); err == nil {
			t.Fatal("Create with injected before-commit failure succeeded, want error")
		}
		if countRows(t, handle, "applications") != 0 {
			t.Error("application row persisted despite rolled-back transaction")
		}
		if countRows(t, handle, "application_revisions") != 0 {
			t.Error("revision row persisted despite rolled-back transaction")
		}
	})
}

// TestApplicationStoreAmbientTransaction proves the ambient-transaction
// pattern P2-013 will use for full aggregate orchestration: a store
// constructed over a caller-owned *sql.Tx joins that transaction, so a
// rollback undoes the create and a commit persists it.
func TestApplicationStoreAmbientTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		clock := newManualClock()

		// Rolled-back ambient transaction: nothing persists.
		rollbackTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin rollback tx: %v", err)
		}
		rollbackStore := NewApplicationStore(rollbackTx, handle.Backend, WithClock(clock.Now))
		if _, err := rollbackStore.Create(ctx, "tx-app", "Tx App"); err != nil {
			t.Fatalf("Create inside ambient tx: %v", err)
		}
		if err := rollbackTx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if countRows(t, handle, "applications") != 0 {
			t.Error("application persisted despite ambient transaction rollback")
		}

		// Committed ambient transaction: the row persists with its revisions.
		commitTx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin commit tx: %v", err)
		}
		commitStore := NewApplicationStore(commitTx, handle.Backend, WithClock(clock.Now))
		created, err := commitStore.Create(ctx, "tx-app", "Tx App")
		if err != nil {
			t.Fatalf("Create inside ambient tx: %v", err)
		}
		if err := commitTx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		applications := NewApplicationStore(handle.DB, handle.Backend, WithClock(clock.Now))
		if _, err := applications.ByID(ctx, created.ID); err != nil {
			t.Errorf("committed ambient create not visible: %v", err)
		}
		if _, err := applications.Revisions(ctx, created.ID); err != nil {
			t.Errorf("committed ambient revisions not visible: %v", err)
		}
	})
}

// failBeforeCommitHooks is a TxHooks test double that fails every before-commit
// boundary, forcing a rollback.
type failBeforeCommitHooks struct {
	err error
}

func (h *failBeforeCommitHooks) BeforeBegin(ctx context.Context) error  { return nil }
func (h *failBeforeCommitHooks) AfterBegin(ctx context.Context) error   { return nil }
func (h *failBeforeCommitHooks) BeforeCommit(ctx context.Context) error { return h.err }
func (h *failBeforeCommitHooks) AfterCommit(ctx context.Context) error  { return nil }
func (h *failBeforeCommitHooks) BeforeRollback(ctx context.Context) error {
	return nil
}
func (h *failBeforeCommitHooks) AfterRollback(ctx context.Context) error { return nil }
