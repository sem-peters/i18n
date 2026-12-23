package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Approved revision metadata defaults (DOM-011), matching the production
// migration 0003 column defaults: a new application starts at structure
// revision 1 and realtime sequence 0.
const (
	// InitialStructureRevision is the structure revision of a newly created
	// application.
	InitialStructureRevision int64 = 1
	// InitialRealtimeSequence is the realtime sequence of a newly created
	// application.
	InitialRealtimeSequence int64 = 0
)

// Application is one application row: the stable ID, the immutable
// instance-unique slug, the separate mutable display name, and the row
// timestamps (DOM-002).
type Application struct {
	ID          string
	Slug        string
	DisplayName string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Identity returns the pure application identity descriptor for this row.
func (a Application) Identity() ApplicationIdentity {
	return ApplicationIdentity{ID: a.ID, Slug: a.Slug, DisplayName: a.DisplayName}
}

// ApplicationRevisions is the approved revision metadata row of one
// application (DOM-011): the application structure revision and the monotonic
// per-application realtime sequence. The row is created atomically with its
// application and exists exactly for existing applications.
type ApplicationRevisions struct {
	ApplicationID     string
	StructureRevision int64
	RealtimeSequence  int64
	UpdatedAt         time.Time
}

// ApplicationStore is the application repository over the applications and
// application_revisions tables. The zero value is not usable; construct one
// with NewApplicationStore.
//
// The store performs no authorization decision: instance-administrator
// enforcement for application creation belongs to P2-001/P2-013, and this
// store is an internal primitive with no public endpoint.
type ApplicationStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	newID  func() (string, error)
	hooks  TxHooks
}

// NewApplicationStore builds the repository over db for the backend placeholder
// style described by rebind. db may be a *sql.DB, *contract.Handle, or
// *sql.Tx; atomic operations use the ambient-transaction pattern described in
// the package documentation. It panics on nil required dependencies, which are
// programmer errors.
func NewApplicationStore(db DBTX, rebind Rebinder, options ...StoreOption) *ApplicationStore {
	if db == nil {
		panic("domain: NewApplicationStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewApplicationStore requires a rebinder")
	}
	cfg := newStoreConfig(options)
	return &ApplicationStore{db: db, rebind: rebind, now: cfg.now, newID: cfg.newID, hooks: cfg.hooks}
}

// Create inserts an application row and its approved revision metadata row in
// one transaction. The slug must satisfy the ADR-0006 grammar and is
// instance-unique; a duplicate slug returns ErrDuplicateApplicationSlug. The
// display name is validated but mutable later. No language, namespace,
// environment, membership, or grant rows are created: explicit initial
// structure and the initial Owner belong to the callers (P2-013 orchestrates
// the full aggregate; DOM-003 forbids implicit resources).
func (s *ApplicationStore) Create(ctx context.Context, slug, displayName string) (Application, error) {
	if err := ValidateSlug(slug); err != nil {
		return Application{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Application{}, err
	}
	// The ID is generated before the transaction so the callback only ever
	// returns domain sentinels or raw driver errors, which markStorage can
	// classify precisely.
	id, err := s.newID()
	if err != nil {
		return Application{}, fmt.Errorf("domain: generate application id: %w", err)
	}
	now := s.now()
	application := Application{
		ID:          id,
		Slug:        slug,
		DisplayName: displayName,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err = storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		insertApplication := s.rebind.Rebind(
			"INSERT INTO applications (id, slug, display_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insertApplication, application.ID, application.Slug, application.DisplayName,
			formatTimestamp(application.CreatedAt), formatTimestamp(application.UpdatedAt)); err != nil {
			if isUniqueViolation(err) {
				// The primary key is a fresh 80-bit-random ULID, so the
				// instance-unique slug constraint is the only realistic path.
				return ErrDuplicateApplicationSlug
			}
			return err
		}
		insertRevisions := s.rebind.Rebind(
			"INSERT INTO application_revisions (application_id, structure_revision, realtime_sequence, updated_at) VALUES (?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insertRevisions, application.ID,
			InitialStructureRevision, InitialRealtimeSequence, formatTimestamp(now)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return Application{}, markStorage("create application", err)
	}
	return application, nil
}

// BySlug returns the application with this instance-unique slug.
func (s *ApplicationStore) BySlug(ctx context.Context, slug string) (Application, error) {
	query := s.rebind.Rebind(
		"SELECT id, slug, display_name, created_at, updated_at FROM applications WHERE slug = ?")
	row := s.db.QueryRowContext(ctx, query, slug)
	application, err := scanApplication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Application{}, ErrApplicationNotFound
	}
	if err != nil {
		return Application{}, storageError("read application by slug", err)
	}
	return application, nil
}

// ByID returns the application with this ID.
func (s *ApplicationStore) ByID(ctx context.Context, id string) (Application, error) {
	query := s.rebind.Rebind(
		"SELECT id, slug, display_name, created_at, updated_at FROM applications WHERE id = ?")
	row := s.db.QueryRowContext(ctx, query, id)
	application, err := scanApplication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Application{}, ErrApplicationNotFound
	}
	if err != nil {
		return Application{}, storageError("read application by id", err)
	}
	return application, nil
}

// List returns every application ordered by slug ascending (ASCII byte
// order), a deterministic order for internal listings.
func (s *ApplicationStore) List(ctx context.Context) ([]Application, error) {
	query := s.rebind.Rebind(
		"SELECT id, slug, display_name, created_at, updated_at FROM applications ORDER BY slug ASC")
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, storageError("list applications", err)
	}
	defer func() { _ = rows.Close() }()
	var applications []Application
	for rows.Next() {
		application, err := scanApplication(rows)
		if err != nil {
			return nil, storageError("list applications", err)
		}
		applications = append(applications, application)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list applications", err)
	}
	return applications, nil
}

// Save persists the mutable fields of an existing application. Slug
// immutability (DOM-002, ADR-0006) is enforced here at the persistence layer:
// a desired slug that differs from the stored slug is rejected with
// ErrImmutableSlug before any write, and the UPDATE statement additionally
// guards on the stored slug. Display names are mutable. Save is the single
// write path after Create; UpdateDisplayName delegates to it.
func (s *ApplicationStore) Save(ctx context.Context, desired Application) (Application, error) {
	stored, err := s.ByID(ctx, desired.ID)
	if err != nil {
		return Application{}, err
	}
	if desired.Slug != stored.Slug {
		return Application{}, fmt.Errorf("%w: application %q slug %q cannot change to %q",
			ErrImmutableSlug, stored.ID, stored.Slug, desired.Slug)
	}
	if err := ValidateDisplayName(desired.DisplayName); err != nil {
		return Application{}, err
	}
	now := s.now()
	updated := stored
	updated.DisplayName = desired.DisplayName
	updated.UpdatedAt = now
	err = storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The WHERE clause guards on the immutable slug as well as the ID, so
		// the statement itself cannot express a slug change.
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE applications SET display_name = ?, updated_at = ? WHERE id = ? AND slug = ?"),
			updated.DisplayName, formatTimestamp(now), stored.ID, stored.Slug)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// The row vanished or its slug changed underneath us; reload
			// within the same transaction to classify honestly instead of
			// guessing.
			var existingSlug string
			err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
				"SELECT slug FROM applications WHERE id = ?"), stored.ID).Scan(&existingSlug)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrApplicationNotFound
			}
			if err != nil {
				return err
			}
			return ErrImmutableSlug
		}
		return nil
	})
	if err != nil {
		return Application{}, markStorage("save application", err)
	}
	return updated, nil
}

// UpdateDisplayName changes only the mutable display name of the application
// with this ID. The slug is untouched and remains immutable.
func (s *ApplicationStore) UpdateDisplayName(ctx context.Context, id, displayName string) (Application, error) {
	stored, err := s.ByID(ctx, id)
	if err != nil {
		return Application{}, err
	}
	return s.Save(ctx, Application{ID: stored.ID, Slug: stored.Slug, DisplayName: displayName})
}

// Revisions returns the approved revision metadata of the application with
// this ID. Because the metadata row is created atomically with the
// application, a missing row means the application does not exist.
func (s *ApplicationStore) Revisions(ctx context.Context, applicationID string) (ApplicationRevisions, error) {
	query := s.rebind.Rebind(
		"SELECT structure_revision, realtime_sequence, updated_at FROM application_revisions WHERE application_id = ?")
	row := s.db.QueryRowContext(ctx, query, applicationID)
	var (
		revisions ApplicationRevisions
		updated   string
	)
	err := row.Scan(&revisions.StructureRevision, &revisions.RealtimeSequence, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return ApplicationRevisions{}, ErrApplicationNotFound
	}
	if err != nil {
		return ApplicationRevisions{}, storageError("read application revisions", err)
	}
	parsed, err := parseTimestamp(updated)
	if err != nil {
		return ApplicationRevisions{}, storageError("read application revisions", fmt.Errorf("parse updated_at: %w", err))
	}
	revisions.ApplicationID = applicationID
	revisions.UpdatedAt = parsed
	return revisions, nil
}

// RevisionsForApplications returns the approved revision metadata of every
// listed application in one set-based read, keyed by application ID (P2-014
// round-1 MAJOR-4: collapses the per-application Revisions round-trips of the
// cross-application listing from N reads to ceil(N/bulkReadChunk)). An ID with
// no metadata row is absent from the map — the caller treats that as
// ErrApplicationNotFound, matching Revisions (the row is created atomically
// with the application, so a missing row means the application does not
// exist). An empty input returns an empty map and reads nothing.
func (s *ApplicationStore) RevisionsForApplications(ctx context.Context, applicationIDs []string) (map[string]ApplicationRevisions, error) {
	result := make(map[string]ApplicationRevisions, len(applicationIDs))
	// Single-column IN lists at the shared set-based read bound: very large IN
	// lists can hit PostgreSQL's parser stack depth limit (SQLSTATE 54000),
	// so chunks follow the same bulkReadChunk budget as the other set-based
	// reads (the languages.go check-languages-exist pattern).
	for _, chunk := range chunkSlice(applicationIDs, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT application_id, structure_revision, realtime_sequence, updated_at FROM application_revisions WHERE application_id IN (")
		args := make([]any, 0, len(chunk))
		for index, id := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("?")
			args = append(args, id)
		}
		query.WriteString(")")
		rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return nil, storageError("read application revisions batch", err)
		}
		for rows.Next() {
			var (
				revisions ApplicationRevisions
				updated   string
			)
			if err := rows.Scan(&revisions.ApplicationID, &revisions.StructureRevision, &revisions.RealtimeSequence, &updated); err != nil {
				_ = rows.Close()
				return nil, storageError("read application revisions batch", err)
			}
			parsed, err := parseTimestamp(updated)
			if err != nil {
				_ = rows.Close()
				return nil, storageError("read application revisions batch", fmt.Errorf("parse updated_at: %w", err))
			}
			revisions.UpdatedAt = parsed
			result[revisions.ApplicationID] = revisions
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, storageError("read application revisions batch", err)
		}
		_ = rows.Close()
	}
	return result, nil
}

// AdvanceStructureRevision atomically increments and returns the application
// structure revision (DOM-011). The increment and the read of the new value
// run in one transaction, so concurrent allocations are monotonic on both
// backends. Structure-revision increments for language, namespace, and
// environment changes are driven by P1-007/P1-008/P1-009; this primitive only
// persists and allocates.
func (s *ApplicationStore) AdvanceStructureRevision(ctx context.Context, applicationID string) (int64, error) {
	return s.advanceRevision(ctx, applicationID, "structure_revision", "advance structure revision")
}

// AdvanceRealtimeSequence atomically increments and returns the monotonic
// per-application realtime sequence (DOM-011). Event publication that drives
// the sequence belongs to P5-001; this primitive only persists and allocates.
func (s *ApplicationStore) AdvanceRealtimeSequence(ctx context.Context, applicationID string) (int64, error) {
	return s.advanceRevision(ctx, applicationID, "realtime_sequence", "advance realtime sequence")
}

// advanceRevision increments one revision column and reads back the new value
// inside a single transaction. The column name is selected by the two callers
// above, never by caller input.
func (s *ApplicationStore) advanceRevision(ctx context.Context, applicationID, column, op string) (int64, error) {
	var next int64
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE application_revisions SET "+column+" = "+column+" + 1, updated_at = ? WHERE application_id = ?"),
			formatTimestamp(s.now()), applicationID)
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
		row := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT "+column+" FROM application_revisions WHERE application_id = ?"), applicationID)
		if err := row.Scan(&next); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, markStorage(op, err)
	}
	return next, nil
}

// scanApplication reads one applications row from a single-row query or a
// rows iterator.
func scanApplication(row interface{ Scan(...any) error }) (Application, error) {
	var (
		application        Application
		createdAt, updated string
	)
	if err := row.Scan(&application.ID, &application.Slug, &application.DisplayName, &createdAt, &updated); err != nil {
		return Application{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return Application{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	updatedAt, err := parseTimestamp(updated)
	if err != nil {
		return Application{}, fmt.Errorf("domain: parse updated_at: %w", err)
	}
	application.CreatedAt = created
	application.UpdatedAt = updatedAt
	return application, nil
}

// lockApplicationRevisionRowTx takes the application_revisions row lock as the
// FIRST statement of every mutator transaction that touches application-owned
// rows (review round 1, F1; extracted to one package-level function in review
// round 2, quality minor 1, so the four stores no longer carry divergent
// copies), before any application-row read or write. The statement is a
// logical no-op — it never changes the stored structure revision — but on
// PostgreSQL the UPDATE blocks until any concurrent holder of the row lock
// commits and then re-evaluates against the newest row version, and on SQLite
// (WAL) the first write statement acquires the database write lock, blocking
// concurrent writers up to the busy timeout. Every later read in the
// transaction therefore observes the latest committed state, so concurrent
// mutators on one application serialize instead of interleaving on stale
// reads. Because the revision row is created atomically with its application
// (P1-006), zero affected rows mean the application does not exist: the lock
// doubles as the application-existence backstop (review F4), and no separate
// pre-transaction existence query is needed.
//
// Why a no-op UPDATE and not SELECT ... FOR UPDATE (review round 1,
// "consider" item, re-confirmed in review round 2, F5): SQLite has no
// row-level locks and does not support FOR UPDATE at all — its writer
// serialization begins with the first WRITE statement — so a portable lock
// across both backends (ARC-003) must be a write statement. On PostgreSQL
// the no-op UPDATE costs one dead tuple per locked mutator call, reclaimed by
// ordinary autovacuum; review round 2 (F5) additionally removed that cost
// from the actual-change no-op paths by detecting no-ops with an optimistic
// pre-check read OUTSIDE the transaction before the lock is ever taken (see
// TranslationStore.PutKey / putValue / BulkUpsert), so dead tuples now accrue
// only on calls that actually write. Replacing the lock itself with FOR
// UPDATE would be a cross-cutting change to every store behind a
// backend-conditional SQL dialect, which remains out of scope.
//
// The error text convention for the application-existence backstop is
// "%w: application %q" (review round 2, quality minor 1: the four former
// copies diverged between "application %q" and "id %q"; the contextual
// "application %q" form used by requireEnvironmentRow and friends wins).
func lockApplicationRevisionRowTx(ctx context.Context, tx DBTX, rebind Rebinder, applicationID string) error {
	result, err := tx.ExecContext(ctx, rebind.Rebind(
		"UPDATE application_revisions SET structure_revision = structure_revision WHERE application_id = ?"),
		applicationID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("%w: application %q", ErrApplicationNotFound, applicationID)
	}
	return nil
}

// LockApplicationRevisionRowTx is the exported form of
// lockApplicationRevisionRowTx for service-layer orchestrations that must
// read validated state UNDER the application revision-row lock before
// delegating writes to the store (P4-006 atomic copy apply: the apply
// transaction takes the lock as its first statement, then re-resolves the
// predecessor, revalidates authorization, re-reads the content snapshot, and
// consumes the receipt — all under the lock, so every read describes one
// coherent state on both backends). It is the same no-op UPDATE every domain
// mutator applies as its first statement (review round-1 F1): on PostgreSQL
// it takes the application_revisions row lock until the transaction ends, on
// SQLite the adapter's immediate transaction already holds the write lock.
// A missing application returns ErrApplicationNotFound (the
// application-existence backstop).
func LockApplicationRevisionRowTx(ctx context.Context, tx DBTX, rebind Rebinder, applicationID string) error {
	return lockApplicationRevisionRowTx(ctx, tx, rebind, applicationID)
}
