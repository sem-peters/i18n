package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ExistingUser is the identity-agnostic view of an instance-wide user that
// the domain needs for membership and initial-Owner designation: only the
// stable user ID. Provider-specific data (local credentials, OIDC links,
// emails) is deliberately absent — provider mapping remains P1-003/P1-004
// scope and never leaks through this port.
type ExistingUser struct {
	ID string
}

// ExistingUserLookup is the consumer-owned port over P1-003's user directory.
// It resolves existing instance-wide user IDs only and is independent of the
// identity provider: a local-password account and an OIDC-only account are
// indistinguishable through it. Implementations adapt the P1-003 directory
// (identity.UserStore.ByID) at the composition root or in tests; the domain
// package declares the port but never imports the identity package
// (ADR-0002). Unknown IDs must return ErrUserNotFound.
type ExistingUserLookup interface {
	ExistingUserByID(ctx context.Context, id string) (ExistingUser, error)
}

// ExistingUserLookupFunc adapts a function to the ExistingUserLookup port.
type ExistingUserLookupFunc func(ctx context.Context, id string) (ExistingUser, error)

// ExistingUserByID implements ExistingUserLookup.
func (f ExistingUserLookupFunc) ExistingUserByID(ctx context.Context, id string) (ExistingUser, error) {
	return f(ctx, id)
}

// Membership is one direct user-to-application membership row (DOM-001).
// Users authenticate instance-wide and receive memberships directly on
// applications; there is no organization tier or team layer.
type Membership struct {
	ApplicationID string
	UserID        string
	CreatedAt     time.Time
}

// MembershipStore is the direct-membership repository over the
// application_memberships table. The zero value is not usable; construct one
// with NewMembershipStore.
//
// The store performs no authorization decision: who may add members or
// designate owners belongs to P2-001/P2-002/P2-003.
type MembershipStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	users  ExistingUserLookup
	grants *GrantStore
	hooks  TxHooks
}

// NewMembershipStore builds the repository over db. users is the
// identity-agnostic existing-user lookup port; grants must be a GrantStore
// constructed over the same database handle, because initial-Owner
// designation persists the membership and the full grant set in one
// transaction. It panics on nil required dependencies, which are programmer
// errors.
func NewMembershipStore(db DBTX, rebind Rebinder, grants *GrantStore, users ExistingUserLookup, options ...StoreOption) *MembershipStore {
	if db == nil {
		panic("domain: NewMembershipStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewMembershipStore requires a rebinder")
	}
	if grants == nil {
		panic("domain: NewMembershipStore requires a grant store")
	}
	if users == nil {
		panic("domain: NewMembershipStore requires an existing-user lookup port")
	}
	cfg := newStoreConfig(options)
	return &MembershipStore{db: db, rebind: rebind, now: cfg.now, users: users, grants: grants, hooks: cfg.hooks}
}

// Add inserts one direct membership for an existing user in an existing
// application. A duplicate (application, user) pair returns
// ErrDuplicateMembership. Add creates no grants: grant issuance is a separate
// explicit primitive (GrantStore.Grant) except for initial-Owner designation.
func (s *MembershipStore) Add(ctx context.Context, applicationID, userID string) (Membership, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Membership{}, err
	}
	if err := s.requireUser(ctx, userID); err != nil {
		return Membership{}, err
	}
	membership := Membership{
		ApplicationID: applicationID,
		UserID:        userID,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		return s.insertTx(txCtx, tx, membership)
	})
	if err != nil {
		return Membership{}, markStorage("add membership", err)
	}
	return membership, nil
}

// insertTx writes one membership row inside the caller's transaction. It
// uses the shared ON CONFLICT DO NOTHING path (ADR-0031 §5) so a duplicate
// classifies as ErrDuplicateMembership without aborting the surrounding
// transaction on PostgreSQL (SQLSTATE 25P02) — the same ambient-composition
// safety GrantStore.insertTx and the role stores rely on. The table's
// primary key is its only unique constraint, so a suppressed conflict is
// always the (application, user) duplicate.
func (s *MembershipStore) insertTx(ctx context.Context, tx DBTX, membership Membership) error {
	inserted, err := insertOnConflictDoNothing(ctx, tx, s.rebind,
		"INSERT INTO application_memberships (application_id, user_id, created_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
		membership.ApplicationID, membership.UserID, formatTimestamp(membership.CreatedAt))
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("%w: application %q user %q", ErrDuplicateMembership, membership.ApplicationID, membership.UserID)
	}
	return nil
}

// Remove deletes one direct membership. A missing membership returns
// ErrMembershipNotFound. Grant revocation on removal is deliberate separate
// orchestration (P2-002/P2-003): grants are independent rows and this
// primitive removes only the membership.
func (s *MembershipStore) Remove(ctx context.Context, applicationID, userID string) error {
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_memberships WHERE application_id = ? AND user_id = ?"), applicationID, userID)
	if err != nil {
		return storageError("remove membership", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("remove membership rows affected", err)
	}
	if affected == 0 {
		return ErrMembershipNotFound
	}
	return nil
}

// Exists reports whether the (application, user) membership exists.
func (s *MembershipStore) Exists(ctx context.Context, applicationID, userID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM application_memberships WHERE application_id = ? AND user_id = ?"),
		applicationID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storageError("check membership", err)
	}
	return true, nil
}

// ListForApplication returns the application's direct memberships ordered by
// user ID ascending for deterministic listings.
func (s *MembershipStore) ListForApplication(ctx context.Context, applicationID string) ([]Membership, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, created_at FROM application_memberships WHERE application_id = ? ORDER BY user_id ASC")
	return s.list(ctx, "list memberships for application", query, applicationID)
}

// ListForUser returns the user's direct memberships across applications,
// ordered by application ID ascending for deterministic listings.
func (s *MembershipStore) ListForUser(ctx context.Context, userID string) ([]Membership, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, created_at FROM application_memberships WHERE user_id = ? ORDER BY application_id ASC")
	return s.list(ctx, "list memberships for user", query, userID)
}

// list runs one of the ordered membership listing queries.
func (s *MembershipStore) list(ctx context.Context, op, query string, args ...any) ([]Membership, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, storageError(op, err)
	}
	defer func() { _ = rows.Close() }()
	var memberships []Membership
	for rows.Next() {
		var (
			membership Membership
			createdAt  string
		)
		if err := rows.Scan(&membership.ApplicationID, &membership.UserID, &createdAt); err != nil {
			return nil, storageError(op, err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError(op, fmt.Errorf("parse created_at: %w", err))
		}
		membership.CreatedAt = parsed
		memberships = append(memberships, membership)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(op, err)
	}
	return memberships, nil
}

// DesignateInitialOwner designates the initial Owner of an application
// (DOM-003): one transaction persists the direct membership and the complete
// application-level grant set (FullApplicationGrantScopes). The user must
// already exist instance-wide — the identity-agnostic lookup port resolves
// the ID independent of local/OIDC provider — and the application must exist.
// A user who is already a member returns ErrDuplicateMembership; any failure
// rolls back both the membership and every grant row.
//
// DesignateInitialOwner makes no authorization decision: verifying that the
// caller is an instance administrator belongs to P2-001/P2-013, and no public
// endpoint exists here. It also creates no other implicit membership,
// language, namespace, or environment (DOM-003).
func (s *MembershipStore) DesignateInitialOwner(ctx context.Context, applicationID, userID string) (Membership, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Membership{}, err
	}
	if err := s.requireUser(ctx, userID); err != nil {
		return Membership{}, err
	}
	return s.designateInitialOwnerTx(ctx, applicationID, userID, "designate initial owner")
}

// DesignateInitialOwnerVerified is the creation-context variant of
// DesignateInitialOwner (P2-013 round-1 PERF MAJOR-2b). The caller has
// already verified the application exists (it was INSERTed earlier in the
// same ambient transaction) and the user exists (verified at service step 0
// through the same transaction handle), so the requireApplication and
// requireUser reads are skipped — they would be redundant round-trips inside
// the same transaction. The application_memberships and application_grants
// foreign keys remain the integrity backstop against a concurrent delete
// between the service's step-0 check and these writes.
//
// This method must only be called from the application-creation aggregate
// where both preconditions are guaranteed by the caller. All other callers
// must use DesignateInitialOwner, which performs the full existence checks.
func (s *MembershipStore) DesignateInitialOwnerVerified(ctx context.Context, applicationID, userID string) (Membership, error) {
	return s.designateInitialOwnerTx(ctx, applicationID, userID, "designate initial owner (verified)")
}

// designateInitialOwnerTx is the shared write path for both
// DesignateInitialOwner variants: one membership INSERT plus the full
// application grant set as a single multi-row INSERT (P2-013 round-1 PERF
// MAJOR-2b, collapsing nine individual grant INSERTs into one round-trip).
// The caller holds the ambient transaction; the application_memberships and
// application_grants foreign keys are the integrity backstop.
func (s *MembershipStore) designateInitialOwnerTx(ctx context.Context, applicationID, userID, op string) (Membership, error) {
	membership := Membership{
		ApplicationID: applicationID,
		UserID:        userID,
		CreatedAt:     s.now(),
	}
	scopes := FullApplicationGrantScopes()
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		if err := s.insertTx(txCtx, tx, membership); err != nil {
			return err
		}
		grants := make([]Grant, 0, len(scopes))
		for _, scope := range scopes {
			grants = append(grants, Grant{
				ApplicationID: applicationID,
				UserID:        userID,
				Scope:         scope,
				CreatedAt:     membership.CreatedAt,
			})
		}
		return s.grants.insertAllTx(txCtx, tx, grants)
	})
	if err != nil {
		return Membership{}, markStorage(op, err)
	}
	return membership, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists; the foreign key remains the integrity backstop against concurrent
// deletes.
func (s *MembershipStore) requireApplication(ctx context.Context, applicationID string) error {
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

// requireUser resolves the user through the identity-agnostic port.
func (s *MembershipStore) requireUser(ctx context.Context, userID string) error {
	if userID == "" {
		return ErrUserNotFound
	}
	_, err := s.users.ExistingUserByID(ctx, userID)
	return err
}
