package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// This file implements the application-owned namespace primitives of
// implementation plan P1-008 (requirements DOM-005, DOM-011), consuming only
// the P1-006 shared pure descriptors plus caller-supplied (synthetic) locale
// input — never P1-007 service/files.
//
// Namespaces belong to the application and automatically exist in every
// current and future environment (DOM-005). Only application-owned namespace
// rows are persisted, in the application_namespaces table created by
// production migration 0004. There are deliberately NO
// environment_namespaces/environment_languages rows, no physical
// missing-value shell rows, and no key rows for empty shells: namespace
// availability in an environment is the virtual projection synthesized at
// read time by ProjectStructure.
//
// Namespace-set changes increment the application structure revision
// (DOM-011) atomically with the row change, so a committed add/remove and its
// revision increment can never diverge. Because the DOM-011 export-structure
// hash is computed from exactly the declared ordered locale list and
// namespace set, a namespace-set change changes only the exports whose
// declared namespace set changed; environment identity, display metadata, and
// key input do not affect it.
//
// Concurrency discipline (P1-010 review round 1, M2): every mutator's FIRST
// statement inside its transaction is lockApplicationRevisionRowTx — Add, Remove, and
// UpdateDisplayName alike — which takes the application_revisions row lock
// before any namespace-row read or write. Concurrent mutators on one
// application therefore serialize on both backends (PostgreSQL row lock;
// SQLite WAL write lock) and always observe the latest committed state — no
// stale-read interleaving, no double insert, no double delete. The structure
// revision increments only on the actual-change path, as the last statement;
// no-op display-name reassignments increment nothing.
// namespaces_concurrency_test.go proves the discipline with
// barrier-synchronized goroutine pairs on both backends. This brings the
// namespace store to the same discipline P1-007 (languages) and P1-009
// (environments) established; previously the mutators ran a pre-transaction
// requireApplication query, which added a round-trip and a TOCTOU window.
//
// The store performs no authorization decision and exposes no public
// endpoint: who may add or remove namespaces belongs to P2-001/P2-014, and
// confirmed cascading deletion of populated namespaces (impact counts,
// explicit confirmation, cascade across environments, audit event) belongs to
// P1-010/P7-006. Remove here is the basic application-owned row removal only.
// No translation values are implemented (P2-006 scope).

// Namespace is one application_namespaces row: the owning application, the
// immutable application-unique slug, the separate mutable display name, and
// the row timestamps (DOM-002, DOM-005).
type Namespace struct {
	ApplicationID string
	Slug          string
	DisplayName   string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// NamespaceStore is the application-owned namespace repository over the
// application_namespaces table. It implements the P1-006 NamespacePort
// consumer declaration. The zero value is not usable; construct one with
// NewNamespaceStore.
//
// The store performs no authorization decision: namespace administration
// enforcement belongs to P2-001/P2-014, and this store is an internal
// primitive with no public endpoint.
type NamespaceStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	hooks  TxHooks
}

// Compile-time proof that NamespaceStore satisfies the P1-006 NamespacePort
// consumer declaration.
var _ NamespacePort = (*NamespaceStore)(nil)

// NewNamespaceStore builds the repository over db for the backend placeholder
// style described by rebind. db may be a *sql.DB, *contract.Handle, or
// *sql.Tx; atomic operations use the ambient-transaction pattern described in
// the package documentation. It panics on nil required dependencies, which
// are programmer errors.
func NewNamespaceStore(db DBTX, rebind Rebinder, options ...StoreOption) *NamespaceStore {
	if db == nil {
		panic("domain: NewNamespaceStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewNamespaceStore requires a rebinder")
	}
	cfg := newStoreConfig(options)
	return &NamespaceStore{db: db, rebind: rebind, now: cfg.now, hooks: cfg.hooks}
}

// Add inserts one application-owned namespace row and increments the
// application structure revision in the same transaction (DOM-005, DOM-011).
// The slug must satisfy the ADR-0006 grammar and is unique within the
// application; a duplicate slug returns ErrDuplicateNamespaceSlug and writes
// nothing, including no revision increment. The display name is validated.
// An unknown application returns ErrApplicationNotFound.
//
// Add creates no per-environment rows of any kind: the new namespace
// automatically exists in every current and future environment through the
// virtual projection (ProjectStructure), so namespace addition changes
// subsequent projections without environment-shell writes.
//
// Concurrency discipline (P1-010 review round 1, M2): the FIRST statement
// inside the transaction is lockApplicationRevisionRowTx, which takes the
// application_revisions row lock before any namespace-row write and doubles
// as the application-existence backstop — the same discipline P1-007 and
// P1-009 established. There is no pre-transaction requireApplication
// round-trip, so concurrent mutators serialize on both backends instead of
// interleaving on stale reads.
func (s *NamespaceStore) Add(ctx context.Context, applicationID, slug, displayName string) (Namespace, error) {
	if err := ValidateSlug(slug); err != nil {
		return Namespace{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Namespace{}, err
	}
	now := s.now()
	namespace := Namespace{
		ApplicationID: applicationID,
		Slug:          slug,
		DisplayName:   displayName,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review M2): concurrent
		// mutators serialize here on both backends. The lock doubles as the
		// application-existence backstop (review F4).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"INSERT INTO application_namespaces (application_id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)"),
			namespace.ApplicationID, namespace.Slug, namespace.DisplayName,
			formatTimestamp(namespace.CreatedAt), formatTimestamp(namespace.UpdatedAt))
		if err != nil {
			if isUniqueViolation(err) {
				// The primary key is (application_id, slug) and existence was
				// proven by the revision-row lock above, so the duplicate slug
				// is the only realistic unique path.
				return fmt.Errorf("%w: application %q slug %q", ErrDuplicateNamespaceSlug, applicationID, slug)
			}
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, now)
	})
	if err != nil {
		return Namespace{}, markStorage("add namespace", err)
	}
	return namespace, nil
}

// Remove deletes one application-owned namespace row and increments the
// application structure revision in the same transaction (DOM-005, DOM-011).
// This is the basic removal only: confirmed cascading deletion of populated
// namespaces — impact counts, explicit confirmation, cascade across every
// environment, and the audit event — belongs to P1-010/P7-006. A missing
// namespace returns ErrNamespaceNotFound and writes nothing, including no
// revision increment. An unknown application returns ErrApplicationNotFound.
//
// Concurrency discipline (review M2): the FIRST statement inside the
// transaction is lockApplicationRevisionRowTx (before the DELETE), so a concurrent
// mutator's committed state is always observed and two concurrent removals
// of the same slug cannot both succeed — the RowsAffected check under the
// lock classifies the loser as ErrNamespaceNotFound. There is no
// pre-transaction requireApplication round-trip.
func (s *NamespaceStore) Remove(ctx context.Context, applicationID, slug string) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review M2), before the
		// DELETE, so a concurrent mutator's committed state is always observed.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM application_namespaces WHERE application_id = ? AND slug = ?"), applicationID, slug)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("remove namespace", err)
	}
	return nil
}

// UpdateDisplayName changes only the mutable display name of the namespace
// with this slug in this application (DOM-002: slugs are immutable, display
// names are separate mutable data). The slug is validated against the
// ADR-0006 grammar and the display name against the display-name rules; a
// missing namespace returns ErrNamespaceNotFound and an unknown application
// returns ErrApplicationNotFound.
//
// Display metadata changes do NOT increment the application structure
// revision (DOM-011, ADR-0017: structureRevision increments only for
// namespace-set, ordered-language/default-source, or environment-order
// changes; display names never do), so UpdatedAt is the only field that
// moves. This is what makes Namespace.UpdatedAt meaningful beyond Add.
//
// Concurrency discipline (review M2): the FIRST statement inside the
// transaction is lockApplicationRevisionRowTx, and the row is read INSIDE the
// transaction under that lock — the same in-tx-read pattern the sibling
// structure stores use for display-name updates — so a concurrent mutator can
// never make the returned Namespace stale and a missing application is
// classified ErrApplicationNotFound by the lock itself rather than by an
// out-of-transaction pre-read. Reassigning the current display name is an
// actual-change no-op: no UPDATE runs, UpdatedAt stays put, and the stored
// row is returned as is.
func (s *NamespaceStore) UpdateDisplayName(ctx context.Context, applicationID, slug, displayName string) (Namespace, error) {
	if err := ValidateSlug(slug); err != nil {
		return Namespace{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Namespace{}, err
	}
	now := s.now()
	var updated Namespace
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review M2), before any
		// namespace-row read; it doubles as the application-existence backstop.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		row := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT application_id, slug, display_name, created_at, updated_at FROM application_namespaces WHERE application_id = ? AND slug = ?"),
			applicationID, slug)
		stored, err := scanNamespace(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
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
			"UPDATE application_namespaces SET display_name = ?, updated_at = ? WHERE application_id = ? AND slug = ?"),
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
			return fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
		}
		updated = stored
		updated.DisplayName = displayName
		updated.UpdatedAt = now
		return nil
	})
	if err != nil {
		return Namespace{}, markStorage("update namespace display name", err)
	}
	return updated, nil
}

// Get returns the namespace with this slug in this application. The slug is
// validated against the ADR-0006 grammar first, exactly like Add and Remove,
// so an invalid slug returns ErrInvalidSlug rather than ErrNamespaceNotFound.
// A missing namespace returns ErrNamespaceNotFound; an unknown application
// returns ErrApplicationNotFound.
func (s *NamespaceStore) Get(ctx context.Context, applicationID, slug string) (Namespace, error) {
	if err := ValidateSlug(slug); err != nil {
		return Namespace{}, err
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Namespace{}, err
	}
	row := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT application_id, slug, display_name, created_at, updated_at FROM application_namespaces WHERE application_id = ? AND slug = ?"),
		applicationID, slug)
	namespace, err := scanNamespace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Namespace{}, fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
	}
	if err != nil {
		return Namespace{}, storageError("read namespace", err)
	}
	return namespace, nil
}

// ListForApplication returns every namespace row of the application sorted
// ascending by slug in ASCII byte order, the canonical namespace order for
// projections and export-structure hashes. The sort is applied in Go after
// the scan so the ASCII-order guarantee holds on both backends independently
// of the backend collation. An unknown application returns
// ErrApplicationNotFound; an application with no namespaces returns an empty
// list (DOM-003: zero namespaces unless explicitly defined).
func (s *NamespaceStore) ListForApplication(ctx context.Context, applicationID string) ([]Namespace, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, slug, display_name, created_at, updated_at FROM application_namespaces WHERE application_id = ? ORDER BY slug ASC"),
		applicationID)
	if err != nil {
		return nil, storageError("list namespaces for application", err)
	}
	defer func() { _ = rows.Close() }()
	var namespaces []Namespace
	for rows.Next() {
		namespace, err := scanNamespace(rows)
		if err != nil {
			return nil, storageError("list namespaces for application", err)
		}
		namespaces = append(namespaces, namespace)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list namespaces for application", err)
	}
	sort.Slice(namespaces, func(i, j int) bool { return namespaces[i].Slug < namespaces[j].Slug })
	return namespaces, nil
}

// NamespaceSlugs implements the P1-006 NamespacePort: it returns the
// application's namespace slugs as the shared pure descriptor sorted
// ascending by ASCII byte order. The descriptor constructor re-sorts in Go,
// so the ASCII-order contract holds on both backends independently of the
// backend collation. An unknown application returns ErrApplicationNotFound;
// an application with no namespaces returns the valid empty descriptor.
func (s *NamespaceStore) NamespaceSlugs(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return NamespaceSlugs{}, err
	}
	return s.namespaceSlugsForExistingApplication(ctx, applicationID)
}

// namespaceSlugsForExistingApplication is the internal read path
// StructureProjector uses after the environment-port read has verified
// application existence: it skips the redundant requireApplication
// round-trip so one integrated projection performs one existence check
// instead of three (P1-009 review round 1, F2). It is deliberately NOT part
// of the NamespacePort declaration — foreign port implementations simply do
// not satisfy the projector's internal assertion and fall back to the public
// NamespaceSlugs method, which re-checks existence harmlessly. An application
// with no namespaces returns the valid empty descriptor.
func (s *NamespaceStore) namespaceSlugsForExistingApplication(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	return namespaceSlugsForExistingApplicationOn(ctx, s.db, s.rebind, applicationID)
}

// NamespaceSlugsOn reads the application's namespace slug set (sorted ASCII)
// on any DBTX — a pool handle or a caller's ambient transaction — in ONE
// query, with no application-existence re-check. P3-001 round-1 MAJOR-2: the
// export snapshot proves application existence through the
// application_revisions read earlier in the same transaction, so re-proving
// it here would be a pure-waste round trip; this skip-check form serves that
// path (the same existing-application pattern as
// namespaceSlugsForExistingApplication).
//
// Skip-check contract: the caller MUST have proven application existence on
// the same handle; a missing application reads as the valid empty set rather
// than ErrApplicationNotFound. Callers that have not proven existence should
// use NamespaceStore.NamespaceSlugs. An application with no namespaces
// returns the valid empty descriptor.
func NamespaceSlugsOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID string) (NamespaceSlugs, error) {
	return namespaceSlugsForExistingApplicationOn(ctx, db, rebind, applicationID)
}

// namespaceSlugsForExistingApplicationOn is the package-level form of
// namespaceSlugsForExistingApplication, running on any DBTX with an explicit
// rebinder so package-level readers (NamespaceSlugsOn) share exactly one SQL
// text with the store methods.
func namespaceSlugsForExistingApplicationOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID string) (NamespaceSlugs, error) {
	rows, err := db.QueryContext(ctx, rebind.Rebind(
		"SELECT slug FROM application_namespaces WHERE application_id = ? ORDER BY slug ASC"), applicationID)
	if err != nil {
		return NamespaceSlugs{}, storageError("list namespace slugs", err)
	}
	defer func() { _ = rows.Close() }()
	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return NamespaceSlugs{}, storageError("list namespace slugs", err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return NamespaceSlugs{}, storageError("list namespace slugs", err)
	}
	descriptor, err := NewNamespaceSlugs(slugs)
	if err != nil {
		// Stored slugs were validated against the ADR-0006 grammar at Add
		// time, so a construction failure here means corrupted storage rather
		// than a domain rule violation.
		return NamespaceSlugs{}, storageError("list namespace slugs", err)
	}
	return descriptor, nil
}

// requireApplication returns ErrApplicationNotFound wrapped with the
// application ID unless the application exists; the foreign key and the
// revision-row backstop inside the transaction remain the integrity guards
// against concurrent deletes.
func (s *NamespaceStore) requireApplication(ctx context.Context, applicationID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM applications WHERE id = ?"), applicationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: id %q", ErrApplicationNotFound, applicationID)
	}
	if err != nil {
		return storageError("check application exists", err)
	}
	return nil
}

// requireNamespaceRow reports ErrNamespaceNotFound unless the application-owned
// namespace with this slug exists. It is a package-level helper so the P2-006
// translation store can classify a missing namespace precisely (key creation is
// allowed only in existing namespaces, API-004) without running SQL against
// the application_namespaces table outside its owning file (the P1-006
// table-ownership boundary asserted by TestNoAggregateOrchestration). It runs
// on any DBTX — the store's pool for read paths or a caller's ambient
// transaction for mutators, where the revision-row lock already serializes
// concurrent structure mutators.
func requireNamespaceRow(ctx context.Context, db DBTX, rebind Rebinder, applicationID, slug string) error {
	var one int
	err := db.QueryRowContext(ctx, rebind.Rebind(
		"SELECT 1 FROM application_namespaces WHERE application_id = ? AND slug = ?"), applicationID, slug).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
	}
	if err != nil {
		return storageError("check namespace exists", err)
	}
	return nil
}

// requireNamespaceRowsTx is the set-based form of requireNamespaceRow (P2-006
// review round 2, F1): chunked SELECTs with an IN list validate every slug in
// one round trip per chunk instead of one query per slug, and the first
// missing slug in ascending order is classified with the same sentinel and
// message format as requireNamespaceRow, so bulk callers keep the
// deterministic sentinel ordering the single-row path guarantees. The SQL
// against application_namespaces stays in this owning file, preserving the
// table-ownership boundary.
func requireNamespaceRowsTx(ctx context.Context, db DBTX, rebind Rebinder, applicationID string, slugs []string) error {
	if len(slugs) == 0 {
		return nil
	}
	ordered := append([]string(nil), slugs...)
	sort.Strings(ordered)
	present := make(map[string]struct{}, len(ordered))
	// Plain single-column IN lists at the shared set-based read bound: very
	// large IN lists can hit PostgreSQL's parser stack depth limit
	// (SQLSTATE 54001). bulkReadChunk is declared in translations.go with
	// the other set-based statement budgets (review round 3, m3).
	for _, chunk := range chunkSlice(ordered, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT slug FROM application_namespaces WHERE application_id = ? AND slug IN (")
		args := make([]any, 0, 1+len(chunk))
		args = append(args, applicationID)
		for index, slug := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("?")
			args = append(args, slug)
		}
		query.WriteString(")")
		rows, err := db.QueryContext(ctx, rebind.Rebind(query.String()), args...)
		if err != nil {
			return storageError("check namespaces exist", err)
		}
		for rows.Next() {
			var slug string
			if err := rows.Scan(&slug); err != nil {
				_ = rows.Close()
				return storageError("check namespaces exist", err)
			}
			present[slug] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return storageError("check namespaces exist", err)
		}
		_ = rows.Close()
	}
	for _, slug := range ordered {
		if _, ok := present[slug]; !ok {
			return fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, applicationID, slug)
		}
	}
	return nil
}

// Namespace mutators take the application_revisions row lock as their
// FIRST in-transaction statement through the package-level
// lockApplicationRevisionRowTx (applications.go owns the application_revisions
// table and the canonical lock documentation).

// advanceStructureRevisionTx increments the application structure revision
// inside the caller's transaction (DOM-011: namespace-set changes increment
// structureRevision, atomically with the namespace-row change so a committed
// row change and its revision increment can never diverge). A missing
// revision row means the application does not exist, because the row is
// created atomically with its application (P1-006); this is the transactional
// backstop behind requireApplication.
func (s *NamespaceStore) advanceStructureRevisionTx(ctx context.Context, tx DBTX, applicationID string, now time.Time) error {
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
		return fmt.Errorf("%w: id %q", ErrApplicationNotFound, applicationID)
	}
	return nil
}

// scanNamespace reads one application_namespaces row from a single-row query
// or a rows iterator.
func scanNamespace(row interface{ Scan(...any) error }) (Namespace, error) {
	var (
		namespace          Namespace
		createdAt, updated string
	)
	if err := row.Scan(&namespace.ApplicationID, &namespace.Slug, &namespace.DisplayName, &createdAt, &updated); err != nil {
		return Namespace{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return Namespace{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	updatedAt, err := parseTimestamp(updated)
	if err != nil {
		return Namespace{}, fmt.Errorf("domain: parse updated_at: %w", err)
	}
	namespace.CreatedAt = created
	namespace.UpdatedAt = updatedAt
	return namespace, nil
}

// StructureProjection is the virtual-only structure projection output
// published by P1-008 and consumed by P1-009: environment identity +
// application ordered locales + application namespaces sorted ASCII by slug +
// only the environment-local keys supplied as input.
//
// The projection is a plain value. It holds no database handle, runs no SQL,
// and creates no environment_namespaces/environment_languages rows, no
// physical missing-value shell rows, and no key rows for empty shells:
// namespace and language availability in an environment is synthesized at
// read time from the application-owned rows plus the caller-supplied
// environment-local key input. Missing cells are synthesized at read/export
// time, never stored (P1-009/P2-006 scope).
type StructureProjection struct {
	// Environment is the projected environment's identity and linear-order
	// position.
	Environment EnvironmentIdentity
	// Locales is the application's ordered locale list with its default
	// source, preserved exactly in application order.
	Locales OrderedLocales
	// Namespaces is the application's namespace set sorted ascending by ASCII
	// byte order.
	Namespaces NamespaceSlugs
	// keys holds only the environment-local key inputs supplied for the
	// projected environment, in input order. It is unexported so callers
	// cannot mutate the projection through a shared slice; Keys returns a
	// copy.
	keys []EnvironmentLocalKeyInput
}

// Keys returns the environment-local key inputs supplied for the projected
// environment, in input order. Keys supplied for other environments are
// excluded. The returned slice is a copy; mutating it cannot change the
// projection. The slice is nil when no key input was supplied for this
// environment (a new environment has zero keys).
func (p StructureProjection) Keys() []EnvironmentLocalKeyInput {
	return append([]EnvironmentLocalKeyInput(nil), p.keys...)
}

// ProjectStructure assembles the virtual-only structure projection for one
// environment (DOM-005, DOM-011). It is a pure function: no database row is
// read or written, and no shell or key row of any kind is created.
//
// P1-008 consumes only the P1-006 shared pure descriptors plus synthetic
// locale input, not P1-007 service/files: the application ordered locales
// arrive as an OrderedLocales descriptor supplied by the caller (synthetic in
// P1-008 tests; from the real P1-007 language port in P1-009's integrated
// acceptance), and the application namespaces arrive as the ASCII-sorted
// NamespaceSlugs descriptor (from NamespaceStore.NamespaceSlugs or
// synthetic). Only the key inputs whose environment slug matches the
// projected environment appear in the output, in input order.
//
// Every input is validated, not just the environment identity: the
// descriptors' unexported fields keep their invariants for values built
// through the validating constructors, but P1-009 wires real ports into this
// function and a zero-value or otherwise bypassed descriptor must not
// silently project an invalid structure. ProjectStructure therefore
// re-establishes each descriptor invariant and rejects:
//   - an environment with an invalid slug, invalid display name, or negative
//     position;
//   - an ordered locale list with fewer than one locale (DOM-003), an
//     invalid locale tag, a duplicate locale, or a default source outside
//     the list;
//   - a namespace set with an invalid slug, a duplicate slug, or slugs not
//     sorted ascending by ASCII byte order;
//   - a key input OF THE PROJECTED ENVIRONMENT with an empty key, a duplicate
//     (environment, namespace, key) identity within that environment, or a
//     namespace outside the declared set (a ghost-namespace key).
//
// Key-input slug grammar and duplicate identities are validated ONCE at
// construction by NewEnvironmentKeyInputs — the single grammar-validation
// point. The descriptor's unexported fields make bypass impossible outside
// this package and its zero value is the valid empty set, so repeating regex
// grammar validation per call would be pure overhead: at the PERF-001
// reference shape it cost ~10ms and ~9MiB per projection over ALL
// cross-environment inputs (P1-009 review round 1, F2). Per call, only the
// projected environment's inputs are re-checked, and only with cheap
// checks (no regex, no full-set copy): construction cannot know the declared
// namespace set, so ghost-namespace membership is verified per call for
// exactly the inputs that can appear in the output. Inputs belonging to
// other environments are excluded from the output and are validated when
// their own environment is projected, so per-call cost is proportional to
// the projected environment's keys, not to the total input count.
//
// Namespace addition changes subsequent projections without environment-shell
// writes: re-reading NamespaceSlugs after NamespaceStore.Add and projecting
// again yields the new namespace set with no per-environment row written.
// Because the DOM-011 export-structure hash is computed from exactly the
// declared ordered locale list and namespace set carried by this projection,
// a namespace-set change changes only the exports whose declared namespace
// set changed; environment identity, display metadata, and key input do not
// affect it.
func ProjectStructure(environment EnvironmentIdentity, locales OrderedLocales, namespaces NamespaceSlugs, keys EnvironmentKeyInputs) (StructureProjection, error) {
	if err := ValidateSlug(environment.Slug); err != nil {
		return StructureProjection{}, fmt.Errorf("structure projection environment: %w", err)
	}
	if err := ValidateDisplayName(environment.DisplayName); err != nil {
		return StructureProjection{}, fmt.Errorf("structure projection environment: %w", err)
	}
	if environment.Position < 0 {
		return StructureProjection{}, fmt.Errorf("%w: structure projection environment: negative position %d", ErrInvalidDescriptor, environment.Position)
	}
	if err := validateProjectionLocales(locales); err != nil {
		return StructureProjection{}, err
	}
	if err := validateProjectionNamespaces(namespaces); err != nil {
		return StructureProjection{}, err
	}
	// Only the projected environment's inputs can appear in the output, so
	// only they are re-validated per call (see the function doc).
	projected := keys.ForEnvironment(environment.Slug)
	if err := validateProjectedKeys(projected, namespaces); err != nil {
		return StructureProjection{}, err
	}
	return StructureProjection{
		Environment: environment,
		Locales:     locales,
		Namespaces:  namespaces,
		keys:        projected,
	}, nil
}

// validateProjectionLocales re-establishes the OrderedLocales invariant for
// the projector: at least one locale (DOM-003), every tag valid against the
// ADR-0007 grammar, no duplicates, and the default source a member of the
// list. A zero-value OrderedLocales fails the at-least-one-locale rule.
func validateProjectionLocales(locales OrderedLocales) error {
	list := locales.Locales()
	if len(list) == 0 {
		return fmt.Errorf("%w: structure projection locales: at least one locale is required", ErrInvalidDescriptor)
	}
	seen := make(map[string]struct{}, len(list))
	for index, locale := range list {
		if err := ValidateLocale(locale); err != nil {
			return fmt.Errorf("structure projection locales[%d]: %w", index, err)
		}
		if _, duplicate := seen[locale]; duplicate {
			return fmt.Errorf("%w: structure projection locales: duplicate locale %q", ErrInvalidDescriptor, locale)
		}
		seen[locale] = struct{}{}
	}
	if _, ok := locales.Position(locales.DefaultSource()); !ok {
		return fmt.Errorf("%w: structure projection locales: default source %q is not in the locale list", ErrInvalidDescriptor, locales.DefaultSource())
	}
	return nil
}

// validateProjectionNamespaces re-establishes the NamespaceSlugs invariant
// for the projector: every slug valid against the ADR-0006 grammar, no
// duplicates, and the set sorted ascending by ASCII byte order — the
// canonical namespace order the projection output declares. An empty set is
// valid (DOM-003: zero namespaces unless explicitly defined).
func validateProjectionNamespaces(namespaces NamespaceSlugs) error {
	slugs := namespaces.Slugs()
	seen := make(map[string]struct{}, len(slugs))
	for index, slug := range slugs {
		if err := ValidateSlug(slug); err != nil {
			return fmt.Errorf("structure projection namespaces[%d]: %w", index, err)
		}
		if _, duplicate := seen[slug]; duplicate {
			return fmt.Errorf("%w: structure projection namespaces: duplicate slug %q", ErrInvalidDescriptor, slug)
		}
		seen[slug] = struct{}{}
		if index > 0 && slugs[index-1] >= slug {
			return fmt.Errorf("%w: structure projection namespaces: slugs must be sorted ascending by ASCII byte order (got %q before %q)", ErrInvalidDescriptor, slugs[index-1], slug)
		}
	}
	return nil
}

// validateProjectedKeys re-checks the cheap EnvironmentKeyInputs invariants
// for exactly the projected environment's inputs — the only inputs that can
// appear in the projection output: every key non-empty, no duplicate
// (environment, namespace, key) identity within the projected environment,
// and every referenced namespace a member of the declared application
// namespace set (ghost-namespace rejection). Slug grammar and duplicate
// identities across the whole input set are construction-time invariants
// (NewEnvironmentKeyInputs is the single grammar-validation point), so no
// regex runs per call; an input whose namespace slug is grammatically
// invalid cannot be a member of the validated declared set and is therefore
// rejected here as a ghost-namespace key. Inputs belonging to other
// environments never reach this check: they are excluded from the output and
// validated when their own environment is projected.
func validateProjectedKeys(projected []EnvironmentLocalKeyInput, namespaces NamespaceSlugs) error {
	seen := make(map[EnvironmentLocalKeyInput]struct{}, len(projected))
	for index, input := range projected {
		if input.Key == "" {
			return fmt.Errorf("%w: structure projection key inputs[%d]: key must not be empty", ErrInvalidDescriptor, index)
		}
		if !namespaces.Contains(input.NamespaceSlug) {
			return fmt.Errorf("%w: structure projection key inputs[%d]: namespace %q is not in the declared namespace set", ErrInvalidDescriptor, index, input.NamespaceSlug)
		}
		if _, duplicate := seen[input]; duplicate {
			return fmt.Errorf("%w: structure projection key inputs: duplicate key %q in namespace %q of environment %q",
				ErrInvalidDescriptor, input.Key, input.NamespaceSlug, input.EnvironmentSlug)
		}
		seen[input] = struct{}{}
	}
	return nil
}
