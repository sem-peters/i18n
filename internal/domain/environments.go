package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// This file implements the linear environment primitives of implementation
// plan P1-009 (requirements DOM-006, DOM-011), consuming the P1-006 shared
// pure descriptors, implementing the P1-006 EnvironmentPort consumer
// declaration over the environments table created by production migration
// 0005, and wiring the first integrated virtual-only projection acceptance
// over the REAL P1-007 LanguagePort and P1-008 NamespacePort.
//
// Environments form the application's reorderable linear sequence with
// unique slugs (DOM-006). Only environment identity and linear-order metadata
// is persisted, in the environments table: slug, display name, position, and
// the content revision column (DOM-011; advanced by the P2-006 translation
// store on each actual content change in the environment). There are
// deliberately NO environment_languages or environment_namespaces rows, NO
// physical missing-value shell rows, and NO empty-shell key rows: a new
// environment has zero keys and zero value rows,
// and language/namespaces availability in an environment is the virtual
// projection synthesized at read time from the application-owned rows.
//
// "Previous environment" means the immediate predecessor at execution time
// (DOM-006): Predecessor reads the current linear order and resolves against
// it, so reorders and re-linking removals are reflected immediately.
// Creation, insertion, reordering, and removal never change values — no
// value storage exists yet — and removal re-links the linear order by closing
// the position gap without copying anything (confirmed cascading deletion
// with impact counts and confirmation belongs to P1-010/DOM-010).
//
// Structure-revision effects (DOM-011): every environment-order change
// (create, insert, remove, reorder) increments the application structure
// revision atomically with the row change, but leaves the export-structure
// hash unchanged, because the published canonical.ExportStructureHash input
// is exactly the ordered locale list plus the namespace set — environment
// identity and order are not part of that input. Display-name changes are
// display metadata and increment nothing (ADR-0017, the same rule
// NamespaceStore.UpdateDisplayName follows). Namespace-set or
// ordered-locale-list changes made through the real P1-007/P1-008 stores
// increment the structure revision and change only the exports whose
// declared sets change; default-source-only changes increment the structure
// revision without changing the hash. The store itself never computes export
// hashes — export time belongs to P3-001; the hash-semantics evidence lives
// in the package tests and the conformance suite, which exercise the
// published canonical algorithm over the descriptors these stores return.
//
// Concurrency discipline (the same review-round-1 F1 rule P1-007
// established): every mutator's FIRST statement inside its transaction is
// lockApplicationRevisionRowTx — Create, Insert, Remove, Reorder, and UpdateDisplayName
// alike (P1-009 review round 1, F1) — which takes the application_revisions
// row lock before any environment-row read. Concurrent mutators on one
// application therefore serialize on both backends (PostgreSQL row lock;
// SQLite WAL write lock) and always observe the latest committed state — no
// stale-read interleaving, no double insert, no double delete, no position
// gaps, no stale returned rows. The structure revision increments only on the
// actual-change path, as the last statement; no-op reorders and no-op display
// name reassignments increment nothing. environments_concurrency_test.go
// proves the discipline with barrier-synchronized goroutine pairs on both
// backends.
//
// Projection cost discipline (P1-009 review round 1, F2): key-input grammar
// is validated once at construction (NewEnvironmentKeyInputs), per-call
// projection validation touches only the projected environment's inputs with
// cheap checks, ForEnvironment uses a construction-time index, SynthesizeCells
// pre-groups keys by namespace and pre-allocates its result, the environment
// order read folds the application-existence check into its data read, the
// two application-set reads skip the redundant existence check through the
// stores' internal paths, and an optional revision-keyed cache
// (WithStructureRevisionSource) avoids re-reading unchanged application
// descriptors altogether. Reference-shape benchmarks live in
// environments_benchmark_test.go.
//
// The integrated virtual-only projection (the first integrated acceptance)
// is StructureProjector: it consumes the real EnvironmentPort, LanguagePort,
// and NamespacePort — wired to the real P1-007/P1-008/P1-009 stores by the
// caller — and assembles environment identity + application ordered locales +
// application namespaces sorted ASCII by slug + only the environment-local
// keys supplied as input. Adding a language or namespace through the real
// stores changes subsequent projections without any environment-shell write,
// and future environments use the then-current sets because every projection
// reads the current application-owned rows. Missing cells are synthesized at
// read/export time by SynthesizeCells, never stored and never represented as
// empty strings (an empty string is an intentional present value). The
// structure projection carries identity and cell state only — never values —
// so value-aware reads go through the P2-006 translation store, which owns the
// missing-versus-empty value semantics (DOM-009).
//
// The store performs no authorization decision and exposes no public
// endpoint: environment administration enforcement belongs to P2-001/P2-014.

// Environment is one environments row: the owning application, the immutable
// application-unique slug, the separate mutable display name, the linear-order
// position, the content revision (DOM-011; advanced by the P2-006 translation
// store on each actual content change), and the row timestamps (DOM-002,
// DOM-006).
type Environment struct {
	ApplicationID   string
	Slug            string
	DisplayName     string
	Position        int
	ContentRevision int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Identity returns the pure environment identity descriptor for this row.
func (e Environment) Identity() EnvironmentIdentity {
	return EnvironmentIdentity{Slug: e.Slug, DisplayName: e.DisplayName, Position: e.Position}
}

// EnvironmentStore is the linear environment repository over the environments
// table. It implements the P1-006 EnvironmentPort consumer declaration. The
// zero value is not usable; construct one with NewEnvironmentStore.
//
// The store performs no authorization decision: environment administration
// enforcement belongs to P2-001/P2-014, and this store is an internal
// primitive with no public endpoint.
type EnvironmentStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	hooks  TxHooks
}

// Compile-time proof that EnvironmentStore satisfies the P1-006
// EnvironmentPort consumer declaration.
var _ EnvironmentPort = (*EnvironmentStore)(nil)

// NewEnvironmentStore builds the repository over db for the backend
// placeholder style described by rebind. db may be a *sql.DB,
// *contract.Handle, or *sql.Tx; atomic operations use the ambient-transaction
// pattern described in the package documentation. It panics on nil required
// dependencies, which are programmer errors.
func NewEnvironmentStore(db DBTX, rebind Rebinder, options ...StoreOption) *EnvironmentStore {
	if db == nil {
		panic("domain: NewEnvironmentStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewEnvironmentStore requires a rebinder")
	}
	cfg := newStoreConfig(options)
	return &EnvironmentStore{db: db, rebind: rebind, now: cfg.now, hooks: cfg.hooks}
}

// EnvironmentOrder implements the P1-006 EnvironmentPort: it returns the
// application's linear environment order as the shared pure descriptor,
// sorted by ascending position with contiguous positions 0..n-1. An unknown
// application returns ErrApplicationNotFound; an application with zero
// environment rows returns the valid empty descriptor (DOM-003: zero
// environments unless explicitly defined). Persisted state that violates the
// descriptor invariants (for example a position gap) is reported as a storage
// integrity failure, not a domain rule violation.
//
// The application-existence check is FOLDED INTO the data read (P1-009 review
// round 1, F2): one LEFT JOIN query distinguishes "no such application" (zero
// rows) from "application with zero environments" (one NULL-extended row), so
// an integrated projection performs no separate requireApplication round-trip
// for this port. Rows are scanned NULL-safely; the NULL-extended row is
// skipped, and real rows are ordered by position among themselves regardless
// of where the backend sorts the NULL row.
func (s *EnvironmentStore) EnvironmentOrder(ctx context.Context, applicationID string) (EnvironmentLinearOrder, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT e.slug, e.display_name, e.position FROM applications a LEFT JOIN environments e ON e.application_id = a.id WHERE a.id = ? ORDER BY e.position ASC"),
		applicationID)
	if err != nil {
		return EnvironmentLinearOrder{}, storageError("read environment order", err)
	}
	defer func() { _ = rows.Close() }()
	var identities []EnvironmentIdentity
	rowCount := 0
	for rows.Next() {
		rowCount++
		var (
			slug        sql.NullString
			displayName sql.NullString
			position    sql.NullInt64
		)
		if err := rows.Scan(&slug, &displayName, &position); err != nil {
			return EnvironmentLinearOrder{}, storageError("read environment order", err)
		}
		if !slug.Valid {
			// The NULL-extended row: the application exists but owns zero
			// environments.
			continue
		}
		identities = append(identities, EnvironmentIdentity{
			Slug:        slug.String,
			DisplayName: displayName.String,
			Position:    int(position.Int64),
		})
	}
	if err := rows.Err(); err != nil {
		return EnvironmentLinearOrder{}, storageError("read environment order", err)
	}
	if rowCount == 0 {
		return EnvironmentLinearOrder{}, fmt.Errorf("%w: id %q", ErrApplicationNotFound, applicationID)
	}
	order, err := NewEnvironmentLinearOrder(identities)
	if err != nil {
		// Rows were validated at write time, so a construction failure here
		// means corrupted storage rather than a domain rule violation.
		return EnvironmentLinearOrder{}, storageError("read environment order", err)
	}
	return order, nil
}

// ListForApplication returns every environment row of the application ordered
// by ascending linear position. An unknown application returns
// ErrApplicationNotFound; an application with no environments returns an
// empty list.
func (s *EnvironmentStore) ListForApplication(ctx context.Context, applicationID string) ([]Environment, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return nil, err
	}
	return s.readEnvironments(ctx, s.db, applicationID)
}

// Get returns the environment with this slug in this application. The slug is
// validated against the ADR-0006 grammar first, exactly like Create and
// Remove, so an invalid slug returns ErrInvalidSlug rather than
// ErrEnvironmentNotFound. A missing environment returns
// ErrEnvironmentNotFound; an unknown application returns
// ErrApplicationNotFound.
func (s *EnvironmentStore) Get(ctx context.Context, applicationID, slug string) (Environment, error) {
	if err := ValidateSlug(slug); err != nil {
		return Environment{}, err
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Environment{}, err
	}
	row := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT application_id, slug, display_name, position, content_revision, created_at, updated_at FROM environments WHERE application_id = ? AND slug = ?"),
		applicationID, slug)
	environment, err := scanEnvironment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Environment{}, fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
	}
	if err != nil {
		return Environment{}, storageError("read environment", err)
	}
	return environment, nil
}

// Create inserts one environment row at the END of the application's linear
// order (position = current environment count) and increments the application
// structure revision in the same transaction (DOM-006, DOM-011). The slug
// must satisfy the ADR-0006 grammar and is unique within the application; a
// duplicate slug returns ErrDuplicateEnvironmentSlug and writes nothing,
// including no revision increment. The display name is validated. An unknown
// application returns ErrApplicationNotFound.
//
// Create persists only the environment identity/linear-order row: the new
// environment has zero keys and zero value rows (content_revision 0), and no
// environment_languages/environment_namespaces rows, physical missing-value
// shell rows, or empty-shell key rows are created. The new environment
// automatically contains every current application namespace and language
// through the virtual projection, so creation changes subsequent projections
// without any shell writes. The structure-revision increment leaves the
// export-structure hash unchanged (DOM-011: environment-only changes are not
// part of the hash input).
func (s *EnvironmentStore) Create(ctx context.Context, applicationID, slug, displayName string) (Environment, error) {
	if err := ValidateSlug(slug); err != nil {
		return Environment{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Environment{}, err
	}
	now := s.now()
	environment := Environment{
		ApplicationID:   applicationID,
		Slug:            slug,
		DisplayName:     displayName,
		ContentRevision: 0,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1): concurrent
		// mutators serialize here on both backends, so the count read below
		// observes every previously committed row. The lock doubles as the
		// application-existence backstop (review F4).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT COUNT(*) FROM environments WHERE application_id = ?"),
			applicationID).Scan(&count); err != nil {
			return err
		}
		environment.Position = count
		if err := s.insertEnvironmentTx(txCtx, tx, environment); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, now)
	})
	if err != nil {
		return Environment{}, markStorage("create environment", err)
	}
	return environment, nil
}

// Insert inserts one environment row at the supplied linear-order position,
// shifting every environment currently at or above that position up by exactly
// one, and increments the application structure revision in the same
// transaction (DOM-006, DOM-011). The position must be within 0..count
// inclusive (position == count appends, exactly like Create); anything else
// returns ErrInvalidDescriptor and writes nothing. Slug, display-name,
// duplicate, and unknown-application behavior match Create.
//
// Insert persists only the environment identity/linear-order row; the new
// environment starts with zero keys and zero value rows, and the gap shift
// re-links the linear order without copying any values (DOM-006: creation,
// insertion, and reordering never change values).
func (s *EnvironmentStore) Insert(ctx context.Context, applicationID, slug, displayName string, position int) (Environment, error) {
	if err := ValidateSlug(slug); err != nil {
		return Environment{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Environment{}, err
	}
	if position < 0 {
		return Environment{}, fmt.Errorf("%w: insert environment: negative position %d", ErrInvalidDescriptor, position)
	}
	now := s.now()
	environment := Environment{
		ApplicationID:   applicationID,
		Slug:            slug,
		DisplayName:     displayName,
		ContentRevision: 0,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// environment-row read.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT COUNT(*) FROM environments WHERE application_id = ?"),
			applicationID).Scan(&count); err != nil {
			return err
		}
		if position > count {
			return fmt.Errorf("%w: insert environment: position %d outside 0..%d for application %q",
				ErrInvalidDescriptor, position, count, applicationID)
		}
		environment.Position = position
		if err := s.openPositionGapTx(txCtx, tx, applicationID, position); err != nil {
			return err
		}
		if err := s.insertEnvironmentTx(txCtx, tx, environment); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, now)
	})
	if err != nil {
		return Environment{}, markStorage("insert environment", err)
	}
	return environment, nil
}

// Remove deletes one environment row and re-links the linear order by closing
// the position gap — every environment above the removed position shifts down
// by exactly one, preserving relative order — and increments the application
// structure revision in the same transaction (DOM-006, DOM-011). Removal
// re-links the order without copying values to any other environment
// (DOM-006); the removed environment's own translation rows, if any exist
// (P2-006 storage), are removed by the production ON DELETE CASCADE foreign
// keys — a storage effect, not an orchestration decision. Confirmed cascading
// deletion (impact counts, explicit confirmation, audit event) belongs to
// P1-010/P7-006. A missing environment returns ErrEnvironmentNotFound and
// writes nothing, including no revision increment. An unknown application
// returns ErrApplicationNotFound.
func (s *EnvironmentStore) Remove(ctx context.Context, applicationID, slug string) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// environment-row read, so a concurrent mutator's committed state is
		// always observed.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		var position int64
		err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT position FROM environments WHERE application_id = ? AND slug = ?"),
			applicationID, slug).Scan(&position)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
		}
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM environments WHERE application_id = ? AND slug = ?"),
			applicationID, slug)
		if err != nil {
			return err
		}
		// Review F1: check RowsAffected so a concurrent deletion observed
		// under the lock can never be reported as a second successful remove.
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
		}
		if err := s.closePositionGapTx(txCtx, tx, applicationID, int(position)); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("remove environment", err)
	}
	return nil
}

// Reorder sets the explicit linear environment order and increments the
// application structure revision in the same transaction (DOM-006, DOM-011).
// The supplied list must name every current environment exactly once —
// reorder changes order only, never membership. Validation runs in a fixed
// order so the reported error is deterministic: a list whose LENGTH differs
// from the current environment count returns ErrInvalidDescriptor (this
// covers both omissions and extra names); within a correct-length list, a
// duplicate slug returns ErrInvalidDescriptor and a slug outside the
// application returns ErrEnvironmentNotFound (which also covers a list that
// omits a current environment while naming an unknown one, since the length
// still matches). An identical order is an actual-change no-op and increments
// nothing. Reordering never changes values or content revisions. An unknown
// application returns ErrApplicationNotFound.
func (s *EnvironmentStore) Reorder(ctx context.Context, applicationID string, orderedSlugs []string) error {
	for index, slug := range orderedSlugs {
		if err := ValidateSlug(slug); err != nil {
			return fmt.Errorf("reorder environments[%d]: %w", index, err)
		}
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// environment-row read.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		environments, err := s.readEnvironments(txCtx, tx, applicationID)
		if err != nil {
			return err
		}
		current := make(map[string]int, len(environments))
		currentOrder := make([]string, 0, len(environments))
		for index, environment := range environments {
			current[environment.Slug] = index
			currentOrder = append(currentOrder, environment.Slug)
		}
		if len(orderedSlugs) != len(environments) {
			return fmt.Errorf("%w: reorder must name every current environment exactly once: application %q has %d environments, got %d",
				ErrInvalidDescriptor, applicationID, len(environments), len(orderedSlugs))
		}
		seen := make(map[string]struct{}, len(orderedSlugs))
		for _, slug := range orderedSlugs {
			if _, duplicate := seen[slug]; duplicate {
				return fmt.Errorf("%w: reorder: duplicate environment slug %q", ErrInvalidDescriptor, slug)
			}
			seen[slug] = struct{}{}
			if _, ok := current[slug]; !ok {
				return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
			}
		}
		identical := true
		for index, slug := range orderedSlugs {
			if currentOrder[index] != slug {
				identical = false
				break
			}
		}
		if identical {
			// Actual-change rule: an identical order changes nothing,
			// including the structure revision.
			return nil
		}
		if err := s.applyOrderTx(txCtx, tx, applicationID, orderedSlugs); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("reorder environments", err)
	}
	return nil
}

// UpdateDisplayName changes only the mutable display name of the environment
// with this slug in this application (DOM-002: slugs are immutable, display
// names are separate mutable data). A missing environment returns
// ErrEnvironmentNotFound and an unknown application returns
// ErrApplicationNotFound.
//
// Display metadata changes do NOT increment the application structure
// revision (DOM-011, ADR-0017: structureRevision increments only for
// namespace-set, ordered-language/default-source, or environment-order
// changes; display names never do), so UpdatedAt is the only field that
// moves. Reassigning the current display name is an actual-change no-op: no
// UPDATE runs, UpdatedAt stays put, and the stored row is returned as is.
//
// Like every other mutator, the FIRST statement inside the transaction is
// lockApplicationRevisionRowTx (P1-009 review round 1, F1): the row is read INSIDE the
// transaction under the lock and the returned Environment is that in-tx row,
// so a concurrent reorder can never make the returned Position stale and a
// missing application is classified ErrApplicationNotFound by the lock itself
// rather than by an out-of-transaction pre-read.
func (s *EnvironmentStore) UpdateDisplayName(ctx context.Context, applicationID, slug, displayName string) (Environment, error) {
	if err := ValidateSlug(slug); err != nil {
		return Environment{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Environment{}, err
	}
	now := s.now()
	var updated Environment
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before
		// any environment-row read; it doubles as the application-existence
		// backstop (review F4).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		row := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT application_id, slug, display_name, position, content_revision, created_at, updated_at FROM environments WHERE application_id = ? AND slug = ?"),
			applicationID, slug)
		stored, err := scanEnvironment(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
		}
		if err != nil {
			return err
		}
		if stored.DisplayName == displayName {
			// Actual-change no-op: nothing changes, including UpdatedAt and
			// the structure revision.
			updated = stored
			return nil
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE environments SET display_name = ?, updated_at = ? WHERE application_id = ? AND slug = ?"),
			displayName, formatTimestamp(now), applicationID, slug)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// The row vanished under the lock; classify honestly instead of
			// guessing.
			return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
		}
		updated = stored
		updated.DisplayName = displayName
		updated.UpdatedAt = now
		return nil
	})
	if err != nil {
		return Environment{}, markStorage("update environment display name", err)
	}
	return updated, nil
}

// Predecessor resolves the immediate predecessor of the environment with this
// slug at execution time (DOM-006: "previous environment" means the immediate
// predecessor in the CURRENT linear order, not at creation time). It reads the
// current order fresh, so reorders and re-linking removals are reflected
// immediately. The first environment has no predecessor and returns ok=false;
// an unknown slug returns ErrEnvironmentNotFound; an unknown application
// returns ErrApplicationNotFound.
func (s *EnvironmentStore) Predecessor(ctx context.Context, applicationID, slug string) (EnvironmentIdentity, bool, error) {
	if err := ValidateSlug(slug); err != nil {
		return EnvironmentIdentity{}, false, err
	}
	order, err := s.EnvironmentOrder(ctx, applicationID)
	if err != nil {
		return EnvironmentIdentity{}, false, err
	}
	if _, ok := order.BySlug(slug); !ok {
		return EnvironmentIdentity{}, false, fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
	}
	predecessor, ok := order.Predecessor(slug)
	return predecessor, ok, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists. It is used only by the read paths (EnvironmentOrder,
// ListForApplication, Get, Predecessor), which take no revision-row lock and
// must distinguish an unknown application from an application with zero
// environments. The mutators do not call it: their first statement is
// lockApplicationRevisionRowTx, whose zero-rows-affected result is the transactional
// existence backstop (review F4), eliminating the pre-transaction round-trip
// and its TOCTOU window.
func (s *EnvironmentStore) requireApplication(ctx context.Context, applicationID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM applications WHERE id = ?"), applicationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrApplicationNotFound
	}
	if err != nil {
		return storageError("check application exists", err)
	}
	return nil
}

// readEnvironments reads the application's environment rows ordered by
// ascending position from the given handle (the store's database or a
// caller's transaction).
func (s *EnvironmentStore) readEnvironments(ctx context.Context, db DBTX, applicationID string) ([]Environment, error) {
	rows, err := db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, slug, display_name, position, content_revision, created_at, updated_at FROM environments WHERE application_id = ? ORDER BY position ASC"),
		applicationID)
	if err != nil {
		return nil, storageError("list environments for application", err)
	}
	defer func() { _ = rows.Close() }()
	var environments []Environment
	for rows.Next() {
		environment, err := scanEnvironment(rows)
		if err != nil {
			return nil, storageError("list environments for application", err)
		}
		environments = append(environments, environment)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list environments for application", err)
	}
	return environments, nil
}

// insertEnvironmentTx inserts one environment row inside the caller's
// transaction. A unique violation is classified as ErrDuplicateEnvironmentSlug:
// position allocation is serialized by the revision-row lock every mutator
// takes first, so the (application_id, slug) primary key is the only
// realistic unique path (the same reasoning isUniqueViolation documents for
// the other stores). The failed insert rolls back any gap shift, the lock
// write, and any revision increment with the rest of the transaction.
func (s *EnvironmentStore) insertEnvironmentTx(ctx context.Context, tx DBTX, environment Environment) error {
	_, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"INSERT INTO environments (application_id, slug, display_name, position, content_revision, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
		environment.ApplicationID, environment.Slug, environment.DisplayName, environment.Position,
		environment.ContentRevision, formatTimestamp(environment.CreatedAt), formatTimestamp(environment.UpdatedAt))
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: application %q slug %q", ErrDuplicateEnvironmentSlug, environment.ApplicationID, environment.Slug)
	}
	return err
}

// Environment mutators take the application_revisions row lock as their
// FIRST in-transaction statement through the package-level
// lockApplicationRevisionRowTx (applications.go owns the application_revisions
// table and the canonical lock documentation).

// advanceStructureRevisionTx increments the application structure revision
// inside the caller's transaction (DOM-011: environment-order changes
// increment structureRevision, atomically with the row change so a committed
// change and its revision increment can never diverge). A missing revision row
// means the application does not exist, because the row is created atomically
// with its application (P1-006); this is the transactional backstop behind
// requireApplication.
func (s *EnvironmentStore) advanceStructureRevisionTx(ctx context.Context, tx DBTX, applicationID string, now time.Time) error {
	result, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_revisions SET structure_revision = structure_revision + 1, updated_at = ? WHERE application_id = ?"),
		formatTimestamp(now), applicationID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrApplicationNotFound
	}
	return nil
}

// requireEnvironmentRow reports ErrEnvironmentNotFound unless the environment
// with this slug exists in the application. It is a package-level helper so
// the P2-006 translation store can classify a missing environment precisely
// without running SQL against the environments table outside its owning file
// (the P1-006 table-ownership boundary asserted by TestNoAggregateOrchestration).
// It runs on any DBTX — the store's pool for read paths or a caller's
// ambient transaction for mutators, where the revision-row lock already
// serializes concurrent structure mutators. An unknown application surfaces
// as ErrEnvironmentNotFound here; mutators take the revision-row lock first,
// which classifies an unknown application as ErrApplicationNotFound before
// this helper runs.
func requireEnvironmentRow(ctx context.Context, db DBTX, rebind Rebinder, applicationID, slug string) error {
	var one int
	err := db.QueryRowContext(ctx, rebind.Rebind(
		"SELECT 1 FROM environments WHERE application_id = ? AND slug = ?"), applicationID, slug).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
	}
	if err != nil {
		return storageError("check environment exists", err)
	}
	return nil
}

// advanceEnvironmentContentRevisionTx increments the environment content
// revision inside the caller's transaction (DOM-011: the environment content
// revision tracks content changes for snapshots and eligibility checks). The
// P2-006 translation store calls it on the actual-change path of every
// content mutation, as the last statement, atomically with the row changes —
// the same discipline advanceStructureRevisionTx applies to the structure
// revision. It deliberately does NOT touch the row's updated_at: that column
// tracks environment identity/display metadata (P1-009), while content
// changes are tracked by content_revision alone. A missing environment
// returns ErrEnvironmentNotFound.
func advanceEnvironmentContentRevisionTx(ctx context.Context, tx DBTX, rebind Rebinder, applicationID, slug string) error {
	result, err := tx.ExecContext(ctx, rebind.Rebind(
		"UPDATE environments SET content_revision = content_revision + 1 WHERE application_id = ? AND slug = ?"),
		applicationID, slug)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
	}
	return nil
}

// environmentContentRevisionRow reads the environment content revision
// (DOM-011). A missing environment returns ErrEnvironmentNotFound. It runs on
// any DBTX and lives in this owning file so the translation store never runs
// SQL against the environments table outside its owner.
func environmentContentRevisionRow(ctx context.Context, db DBTX, rebind Rebinder, applicationID, slug string) (int64, error) {
	var revision int64
	err := db.QueryRowContext(ctx, rebind.Rebind(
		"SELECT content_revision FROM environments WHERE application_id = ? AND slug = ?"),
		applicationID, slug).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, slug)
	}
	if err != nil {
		return 0, storageError("read environment content revision", err)
	}
	return revision, nil
}

// EnvironmentContentRevisionOn reads one environment's content revision on any
// DBTX — a pool handle or a caller's ambient transaction — in ONE query, with
// no application-existence re-check. P3-001 round-1 MAJOR-2: the export
// snapshot proves application existence through the application_revisions read
// earlier in the same transaction, so re-proving it here would be a pure-waste
// round trip; this skip-check form serves that path (the same
// existing-application pattern as orderedLocalesForExistingApplication).
//
// Skip-check contract: the caller MUST have proven application existence on
// the same handle. A missing environment still returns ErrEnvironmentNotFound
// (the row read itself classifies it), so environment classification is
// preserved; only the redundant application check is skipped. Callers that
// have not proven application existence should use EnvironmentStore.Get.
func EnvironmentContentRevisionOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID, slug string) (int64, error) {
	return environmentContentRevisionRow(ctx, db, rebind, applicationID, slug)
}

// openPositionGapTx opens a gap at insertPosition: every row at or above the
// insertion point shifts up by exactly one, preserving relative order and
// restoring the contiguous 0..n-1 invariant once the new row takes the freed
// position. It runs as two set-based statements (review F2) instead of
// per-row UPDATEs: phase 1 parks every row at or above the gap at a temporary
// negative position (an injective map into negative values, so the UNIQUE
// (application_id, position) constraint cannot collide mid-statement), and
// phase 2 shifts the parked rows up by one (sources are all negative, targets
// all positive and distinct, and every untouched row sits below the gap, so
// no mid-statement collision is possible on either backend). When inserting at
// the end, both statements match zero rows and the positions are already
// contiguous.
func (s *EnvironmentStore) openPositionGapTx(ctx context.Context, tx DBTX, applicationID string, insertPosition int) error {
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE environments SET position = -(position + 1) WHERE application_id = ? AND position >= ?"),
		applicationID, insertPosition); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE environments SET position = -position WHERE application_id = ? AND position < 0"),
		applicationID); err != nil {
		return err
	}
	return nil
}

// closePositionGapTx closes the gap left by deleting the row at
// removedPosition: every row above the gap shifts down by exactly one,
// preserving relative order and restoring the contiguous 0..n-1 invariant.
// It runs as two set-based statements (review F2) instead of per-row UPDATEs:
// phase 1 parks every row above the gap at a temporary negative position (an
// injective map into negative values, so the UNIQUE (application_id, position)
// constraint cannot collide mid-statement), and phase 2 shifts the parked rows
// down by one (sources are all negative, targets all non-negative and
// distinct, so no mid-statement collision is possible on either backend). When
// the removed row was last, both statements match zero rows and the positions
// are already contiguous.
func (s *EnvironmentStore) closePositionGapTx(ctx context.Context, tx DBTX, applicationID string, removedPosition int) error {
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE environments SET position = -(position + 1) WHERE application_id = ? AND position > ?"),
		applicationID, removedPosition); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE environments SET position = -position - 2 WHERE application_id = ? AND position < 0"),
		applicationID); err != nil {
		return err
	}
	return nil
}

// applyOrderTx rewrites positions so the rows follow the supplied order in
// two set-based statements (review F2) instead of 2N per-row UPDATEs: phase 1
// parks every row of the application at a temporary negative position, and
// phase 2 maps each slug to its final position with one CASE statement. After
// phase 1 every source position is negative while every target is a distinct
// non-negative index, so the UNIQUE (application_id, position) constraint
// cannot collide mid-statement on either backend. Every supplied slug must
// already exist; callers validate the permutation before invoking this
// helper. A row no WHEN clause matches would set position to NULL and fail
// the NOT NULL constraint, rolling back loudly instead of corrupting
// silently.
func (s *EnvironmentStore) applyOrderTx(ctx context.Context, tx DBTX, applicationID string, orderedSlugs []string) error {
	if len(orderedSlugs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE environments SET position = -(position + 1) WHERE application_id = ?"),
		applicationID); err != nil {
		return err
	}
	var query strings.Builder
	query.WriteString("UPDATE environments SET position = CASE slug")
	args := make([]any, 0, 2*len(orderedSlugs)+1)
	for index, slug := range orderedSlugs {
		// CAST pins the parameter type: without it PostgreSQL infers the
		// THEN parameters as text and rejects the integer assignment
		// (SQLSTATE 42804). CAST(? AS INTEGER) is valid on both backends.
		query.WriteString(" WHEN ? THEN CAST(? AS INTEGER)")
		args = append(args, slug, index)
	}
	query.WriteString(" END WHERE application_id = ?")
	args = append(args, applicationID)
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
		return err
	}
	return nil
}

// scanEnvironment reads one environments row from a single-row query or a rows
// iterator.
func scanEnvironment(row interface{ Scan(...any) error }) (Environment, error) {
	var (
		environment Environment
		position    int64
		createdAt   string
		updatedAt   string
	)
	if err := row.Scan(&environment.ApplicationID, &environment.Slug, &environment.DisplayName,
		&position, &environment.ContentRevision, &createdAt, &updatedAt); err != nil {
		return Environment{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return Environment{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	updated, err := parseTimestamp(updatedAt)
	if err != nil {
		return Environment{}, fmt.Errorf("domain: parse updated_at: %w", err)
	}
	environment.Position = int(position)
	environment.CreatedAt = created
	environment.UpdatedAt = updated
	return environment, nil
}

// StructureRevisionSource returns the application's current structure
// revision (DOM-011). StructureProjector uses it to key the optional
// descriptor cache introduced in P1-009 review round 1 (F2).
//
// Contract obligation: an unknown application returns ErrApplicationNotFound
// (wrapping with %w context is permitted; callers classify with errors.Is).
// The revision row is created atomically with its application (P1-006), so
// the revision read doubles as the application-existence proof for the
// skip-check read paths: P1-010's DeletionImpactProjector.Impact treats the
// revision read as exactly that proof (review M1) — an unknown application
// returns ErrApplicationNotFound from the revision source.
//
// The composition root adapts ApplicationStore.Revisions directly:
//
//	source := func(ctx context.Context, id string) (int64, error) {
//		revisions, err := applications.Revisions(ctx, id)
//		return revisions.StructureRevision, err
//	}
type StructureRevisionSource func(ctx context.Context, applicationID string) (int64, error)

// ProjectorOption customizes a StructureProjector.
type ProjectorOption func(*StructureProjector)

// WithStructureRevisionSource enables the revision-keyed descriptor cache
// (P1-009 review round 1, F2): the application-level OrderedLocales and
// NamespaceSlugs descriptors are cached per application and only re-read when
// the structure revision moved, so a read-heavy workload stops re-querying
// unchanged structure on every projection. Without this option the projector
// reads both descriptors through the ports on every call, exactly as before.
func WithStructureRevisionSource(source StructureRevisionSource) ProjectorOption {
	return func(p *StructureProjector) {
		if source != nil {
			p.revisions = source
		}
	}
}

// existingApplicationLanguages is the internal extension StructureProjector
// asserts on to skip the redundant requireApplication round-trip after the
// environment-port read verified application existence (P1-009 review round
// 1, F2). It is deliberately unexported and NOT part of the LanguagePort
// declaration: foreign port implementations do not satisfy it and fall back
// to the public OrderedLocales method, which re-checks existence harmlessly.
type existingApplicationLanguages interface {
	orderedLocalesForExistingApplication(ctx context.Context, applicationID string) (OrderedLocales, error)
}

// existingApplicationNamespaces is the NamespacePort-side twin of
// existingApplicationLanguages; see there.
type existingApplicationNamespaces interface {
	namespaceSlugsForExistingApplication(ctx context.Context, applicationID string) (NamespaceSlugs, error)
}

// StructureProjector is the integrated virtual-only structure projector of
// P1-009 — the first integrated acceptance. It consumes the REAL consumer
// ports declared in P1-006: the P1-009 EnvironmentPort for the environment
// identity and linear order, the P1-007 LanguagePort for the application's
// ordered locale list with its default source, and the P1-008 NamespacePort
// for the application's ASCII-sorted namespace set. Callers wire the real
// stores (EnvironmentStore, LanguageStore, NamespaceStore) into the
// constructor; the projector itself runs no SQL and holds no database handle.
//
// Every projection reads the then-current application-owned rows through the
// ports, so adding a language or namespace through the real P1-007/P1-008
// stores changes subsequent projections without any environment-shell write,
// and future environments automatically use the then-current sets. The
// projection output is exactly environment identity + application ordered
// locales + application namespaces sorted ASCII by slug + only the
// environment-local keys supplied as input; missing cells are synthesized at
// read/export time by SynthesizeCells, never stored and never represented as
// empty strings.
//
// Snapshot consistency limitation (P1-009 review round 1; owned by P3-001):
// the port reads are NOT snapshot-atomic — a structural mutation committing
// between two port reads can produce a projection that mixes the states
// before and after that mutation, exactly as any set of independent reads
// can. Consistent snapshot reads with a single atomic revision vector are
// P3-001's deliverable, not this projector's. The optional revision-keyed
// cache never weakens this: it only serves descriptors whose revision was
// confirmed unchanged across their read, and on revision churn it falls back
// to the same per-call reads the uncached path performs.
//
// The environment order is always read fresh through the public port method
// and is NEVER served from the revision-keyed cache: environment display
// names are part of the order descriptor but do not move the structure
// revision (ADR-0017), so a revision-keyed order cache could serve a stale
// display name. Only the two revision-determined descriptors (OrderedLocales
// and NamespaceSlugs) are cacheable.
//
// The projector is safe for concurrent use; the cache holds at most one
// entry per application (bounded memory) guarded by a mutex.
type StructureProjector struct {
	environments EnvironmentPort
	languages    LanguagePort
	namespaces   NamespacePort
	revisions    StructureRevisionSource
	mu           sync.Mutex
	cache        map[string]structureDescriptorCacheEntry
}

// structureDescriptorCacheEntry is one cached pair of revision-determined
// application descriptors. The descriptors are immutable values (their
// accessors return copies), so sharing them between the cache and callers is
// safe.
type structureDescriptorCacheEntry struct {
	revision   int64
	locales    OrderedLocales
	namespaces NamespaceSlugs
}

// maxDescriptorCacheAttempts bounds the revision-confirmation retries on a
// cache miss before the projector falls back to returning the last-read
// descriptors uncached (the same consistency the uncached path provides).
const maxDescriptorCacheAttempts = 3

// NewStructureProjector builds the integrated projector over the three real
// consumer ports. It panics on nil required dependencies, which are
// programmer errors.
func NewStructureProjector(environments EnvironmentPort, languages LanguagePort, namespaces NamespacePort, options ...ProjectorOption) *StructureProjector {
	if environments == nil {
		panic("domain: NewStructureProjector requires an environment port")
	}
	if languages == nil {
		panic("domain: NewStructureProjector requires a language port")
	}
	if namespaces == nil {
		panic("domain: NewStructureProjector requires a namespace port")
	}
	projector := &StructureProjector{environments: environments, languages: languages, namespaces: namespaces}
	for _, option := range options {
		if option != nil {
			option(projector)
		}
	}
	return projector
}

// Project assembles the virtual-only structure projection for one environment
// from the then-current application-owned rows read through the real ports
// (DOM-005, DOM-006, DOM-011). The output is environment identity +
// application ordered locales + application namespaces sorted ASCII by slug +
// only the environment-local keys supplied as input; key inputs supplied for
// other environments are excluded by the P1-008 projector. An unknown
// application returns ErrApplicationNotFound from the ports; an unknown
// environment slug returns ErrEnvironmentNotFound; an invalid slug returns
// ErrInvalidSlug. Project creates no rows of any kind: it is a read-time
// synthesis, and an empty projection (zero environment-local keys) changes no
// contentRevision, no structureRevision, and no translation values.
//
// Query shape (P1-009 review round 1, F2): the environment order is read
// through the public port method whose existence check is folded into its
// data read, and the two application-set descriptors are read through the
// stores' internal skip-check paths when the ports offer them — with the real
// stores an uncached projection therefore performs three data reads and no
// separate existence-check round-trips (foreign ports fall back to their
// public methods, which re-check existence harmlessly). With
// WithStructureRevisionSource enabled, a cache hit additionally avoids both
// set reads; a miss confirms the revision across the read before caching.
func (p *StructureProjector) Project(ctx context.Context, applicationID, environmentSlug string, keys EnvironmentKeyInputs) (StructureProjection, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return StructureProjection{}, fmt.Errorf("structure projector environment: %w", err)
	}
	// The order is always read fresh (display names do not move the structure
	// revision, so it must never come from the cache); the public method's
	// folded read also performs the application-existence check.
	order, err := p.environments.EnvironmentOrder(ctx, applicationID)
	if err != nil {
		return StructureProjection{}, err
	}
	identity, ok := order.BySlug(environmentSlug)
	if !ok {
		return StructureProjection{}, fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, applicationID, environmentSlug)
	}
	locales, namespaces, err := p.applicationSets(ctx, applicationID)
	if err != nil {
		return StructureProjection{}, err
	}
	return ProjectStructure(identity, locales, namespaces, keys)
}

// applicationSets returns the application's ordered locales and namespace
// slugs, either read fresh through the ports or served from the optional
// revision-keyed cache.
func (p *StructureProjector) applicationSets(ctx context.Context, applicationID string) (OrderedLocales, NamespaceSlugs, error) {
	if p.revisions == nil {
		locales, err := p.readLocales(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		namespaces, err := p.readNamespaces(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		return locales, namespaces, nil
	}
	var locales OrderedLocales
	var namespaces NamespaceSlugs
	for attempt := 0; attempt < maxDescriptorCacheAttempts; attempt++ {
		revision, err := p.revisions(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		p.mu.Lock()
		entry, ok := p.cache[applicationID]
		p.mu.Unlock()
		if ok && entry.revision == revision {
			return entry.locales, entry.namespaces, nil
		}
		locales, err = p.readLocales(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		namespaces, err = p.readNamespaces(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		confirmed, err := p.revisions(ctx, applicationID)
		if err != nil {
			return OrderedLocales{}, NamespaceSlugs{}, err
		}
		if confirmed != revision {
			// The structure revision moved while the descriptors were read;
			// retry so a cached entry never mixes revisions.
			continue
		}
		p.mu.Lock()
		if p.cache == nil {
			p.cache = make(map[string]structureDescriptorCacheEntry)
		}
		p.cache[applicationID] = structureDescriptorCacheEntry{
			revision:   confirmed,
			locales:    locales,
			namespaces: namespaces,
		}
		p.mu.Unlock()
		return locales, namespaces, nil
	}
	// Revision churn persisted across every attempt: return the last-read
	// descriptors WITHOUT caching them. This is exactly the consistency the
	// uncached path provides; snapshot-atomic reads belong to P3-001.
	return locales, namespaces, nil
}

// readLocales reads the ordered locale list through the language port,
// skipping the redundant existence check when the store offers the internal
// path (existence was verified by the environment-order read in Project).
func (p *StructureProjector) readLocales(ctx context.Context, applicationID string) (OrderedLocales, error) {
	if port, ok := p.languages.(existingApplicationLanguages); ok {
		return port.orderedLocalesForExistingApplication(ctx, applicationID)
	}
	return p.languages.OrderedLocales(ctx, applicationID)
}

// readNamespaces reads the namespace slugs through the namespace port,
// skipping the redundant existence check when the store offers the internal
// path (existence was verified by the environment-order read in Project).
func (p *StructureProjector) readNamespaces(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	if port, ok := p.namespaces.(existingApplicationNamespaces); ok {
		return port.namespaceSlugsForExistingApplication(ctx, applicationID)
	}
	return p.namespaces.NamespaceSlugs(ctx, applicationID)
}

// CellState is the read/export-time state of one projection cell (DOM-009:
// missing means no value has been supplied). Missing is synthesized at
// read/export time and is never stored and never represented as an empty
// string — an empty string is an intentional PRESENT value. The structure
// projection carries identity and cell state only, never values, so every
// cell it synthesizes is CellMissing; value-aware reads (present versus
// missing versus empty) go through the P2-006 translation store, which owns
// the missing-versus-empty value semantics (DOM-009).
type CellState int

const (
	// CellStateInvalid is the zero value of CellState. It is deliberately NOT
	// a synthesizable state (P1-009 review round 1): a zero-value
	// ProjectionCell must not silently read as "missing", so every
	// synthesized cell sets its state explicitly.
	CellStateInvalid CellState = iota
	// CellMissing is a synthesized missing cell: no value has been supplied
	// for this (namespace, key, locale) cell in this environment. It is
	// distinct from an empty string, which is an intentional value.
	CellMissing
)

// String returns the stable wire name of the cell state.
func (s CellState) String() string {
	switch s {
	case CellStateInvalid:
		return "invalid"
	case CellMissing:
		return "missing"
	default:
		return fmt.Sprintf("CellState(%d)", int(s))
	}
}

// ProjectionCell is one (namespace, key, locale) cell of the virtual-only
// structure projection, synthesized at read/export time. It carries identity
// and state only — never a value — so a missing cell cannot accidentally be
// rendered as an empty string.
type ProjectionCell struct {
	NamespaceSlug string
	Key           string
	Locale        string
	State         CellState
}

// SynthesizeCells enumerates the complete cell matrix of a projection at
// read/export time: every application namespace × every environment-local key
// supplied for the projected environment in that namespace × every
// application ordered locale. Because the structure projection carries
// identity and cell state only — never values — every cell is synthesized as
// CellMissing; the synthesis writes no rows and never emits an empty string
// for a missing cell. (Value storage exists as of P2-006, but this structure
// projection deliberately does not read it; value-aware export belongs to
// P3-001.) Namespaces without environment-local keys contribute no cells (no
// empty-shell key rows), and a projection with zero environment-local keys
// yields zero cells — an empty
// projection changes no contentRevision and no translation values.
//
// Output order contract (P1-009 review round 1): deterministic and total —
// namespaces in ascending ASCII slug order (the projection's declared order),
// within one namespace the environment-local keys in their input order,
// within one key the locales in application order. The synthesis runs in
// O(keys + cells): keys are pre-grouped by namespace once and the result
// slice is pre-allocated to the exact cell count (keys × locales), instead of
// scanning every key for every namespace (P1-009 review round 1, F2).
//
// The projection must come from ProjectStructure (directly or through
// StructureProjector.Project), which validates every declared set; the
// synthesis itself is a pure function over that validated value.
func SynthesizeCells(projection StructureProjection) []ProjectionCell {
	locales := projection.Locales.Locales()
	keys := projection.keys
	if len(keys) == 0 || len(locales) == 0 {
		return nil
	}
	byNamespace := make(map[string][]EnvironmentLocalKeyInput, len(projection.Namespaces.Slugs()))
	for _, key := range keys {
		byNamespace[key.NamespaceSlug] = append(byNamespace[key.NamespaceSlug], key)
	}
	cells := make([]ProjectionCell, 0, len(keys)*len(locales))
	for _, namespace := range projection.Namespaces.Slugs() {
		for _, key := range byNamespace[namespace] {
			for _, locale := range locales {
				cells = append(cells, ProjectionCell{
					NamespaceSlug: namespace,
					Key:           key.Key,
					Locale:        locale,
					State:         CellMissing,
				})
			}
		}
	}
	return cells
}
