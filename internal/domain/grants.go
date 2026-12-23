package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Scope is one grant scope string persisted in application_grants. Scopes are
// opaque to the persistence layer: the authorization engine (P2-001) and the
// role/direct-grant task (P2-002) interpret them. P1-006 defines the
// application-level vocabulary below from the AUTH-003 scope matrix so the
// initial Owner's full-grant set (DOM-003) is explicit and stable; later
// tasks may refine the vocabulary without changing the storage primitive.
type Scope string

// Application-level grant scopes derived from the AUTH-003 scope matrix. Each
// constant names the matrix row it covers; application-scope grants include
// all descendants (environments and namespaces) per the matrix's inheritance
// rules.
const (
	// ScopeContentRead covers "Read content" (application scope includes all
	// environments and namespaces).
	ScopeContentRead Scope = "content.read"
	// ScopeContentWrite covers "Write/upsert" (read is not implied).
	ScopeContentWrite Scope = "content.write"
	// ScopeContentAutoTranslate covers "Auto-translate".
	ScopeContentAutoTranslate Scope = "content.auto-translate"
	// ScopeEnvironmentCopy covers "Copy previous environment" (application
	// scope includes all environments).
	ScopeEnvironmentCopy Scope = "environment.copy"
	// ScopeEnvironmentExactReplace covers "Exact replace".
	ScopeEnvironmentExactReplace Scope = "environment.exact-replace"
	// ScopeStructureManage covers "Manage namespaces/languages".
	ScopeStructureManage Scope = "structure.manage"
	// ScopeApplicationManage covers "Manage application/environments".
	ScopeApplicationManage Scope = "application.manage"
	// ScopeAccessManage covers "Manage members/roles/API keys".
	ScopeAccessManage Scope = "access.manage"
	// ScopeAuditRead covers "Read audit" at application scope.
	ScopeAuditRead Scope = "audit.read"
)

// maxScopeBytes bounds one scope string so grant rows stay well-formed.
// P2-001 (ADR-0028) refined the interpreted vocabulary with environment- and
// namespace-scoped forms (env:<slug>:<capability>, ns:<slug>:<slug>:<capability>);
// a namespace-scoped grant over two maximum-length 32-byte slugs with the
// longest capability (content.auto-translate) needs 90 bytes, so the bound is
// 128. P1-006 explicitly permits this vocabulary refinement without changing
// the storage primitive; the column is unconstrained TEXT on both backends.
const maxScopeBytes = 128

// bulkGrantWriteChunk bounds the grant rows per multi-row INSERT in
// insertAllTx. Both backends bound bind parameters per statement (SQLite
// 32766, PostgreSQL 65535); 2000 rows x 4 parameters stays safely under both.
// The initial-Owner grant set is 9 scopes, so one chunk always suffices in
// practice; the constant exists for symmetry with the translation bulk
// write constants and to bound any future larger grant set.
const bulkGrantWriteChunk = 2000

// fullApplicationGrantScopes is the complete application-level grant set the
// initial Owner receives (DOM-003, AUTH-010: full application grants but no
// instance grants). The order is stable and part of the persisted fixture
// contract for initial-Owner designation.
var fullApplicationGrantScopes = []Scope{
	ScopeContentRead,
	ScopeContentWrite,
	ScopeContentAutoTranslate,
	ScopeEnvironmentCopy,
	ScopeEnvironmentExactReplace,
	ScopeStructureManage,
	ScopeApplicationManage,
	ScopeAccessManage,
	ScopeAuditRead,
}

// FullApplicationGrantScopes returns the complete application-level grant set
// the initial Owner receives, in stable order. The returned slice is a copy.
func FullApplicationGrantScopes() []Scope {
	return append([]Scope(nil), fullApplicationGrantScopes...)
}

// ValidateScope validates one grant scope string: 1-128 bytes of printable
// non-space ASCII with no leading or trailing whitespace. The persistence
// layer stores scopes opaquely; interpretation belongs to P2-001/P2-002.
// The 128-byte bound (raised from 64 in P2-001) accommodates the
// namespace-scoped grammar (ns:<env>:<ns>:<capability>) from ADR-0028 §2.
func ValidateScope(scope Scope) error {
	if scope == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidScope)
	}
	if len(scope) > maxScopeBytes {
		return fmt.Errorf("%w: length %d exceeds %d bytes", ErrInvalidScope, len(scope), maxScopeBytes)
	}
	if strings.TrimSpace(string(scope)) != string(scope) {
		return fmt.Errorf("%w: leading or trailing whitespace is not allowed", ErrInvalidScope)
	}
	for _, r := range string(scope) {
		if r < 0x21 || r > 0x7e {
			return fmt.Errorf("%w: %q contains a non-printable or non-ASCII character", ErrInvalidScope, scope)
		}
	}
	return nil
}

// Grant is one application-level direct grant row: the application, the user,
// and the opaque scope string (DOM-001, DOM-003).
type Grant struct {
	ApplicationID string
	UserID        string
	Scope         Scope
	CreatedAt     time.Time
}

// GrantStore is the grant repository over the application_grants table. The
// zero value is not usable; construct one with NewGrantStore.
//
// The store persists grants only; it makes no authorization decision and
// performs no scope evaluation (P2-001).
type GrantStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	users  ExistingUserLookup
	hooks  TxHooks
}

// NewGrantStore builds the repository over db. users is the identity-agnostic
// existing-user lookup port over P1-003's user directory; grant issuance
// validates that the grantee is an existing instance-wide user (DOM-003). It
// panics on nil required dependencies, which are programmer errors.
func NewGrantStore(db DBTX, rebind Rebinder, users ExistingUserLookup, options ...StoreOption) *GrantStore {
	if db == nil {
		panic("domain: NewGrantStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewGrantStore requires a rebinder")
	}
	if users == nil {
		panic("domain: NewGrantStore requires an existing-user lookup port")
	}
	cfg := newStoreConfig(options)
	return &GrantStore{db: db, rebind: rebind, now: cfg.now, users: users, hooks: cfg.hooks}
}

// Grant inserts one direct application-level grant for an existing user.
// A duplicate (application, user, scope) returns ErrDuplicateGrant.
func (s *GrantStore) Grant(ctx context.Context, applicationID, userID string, scope Scope) (Grant, error) {
	if err := ValidateScope(scope); err != nil {
		return Grant{}, err
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Grant{}, err
	}
	if err := s.requireUser(ctx, userID); err != nil {
		return Grant{}, err
	}
	grant := Grant{
		ApplicationID: applicationID,
		UserID:        userID,
		Scope:         scope,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		return s.insertTx(txCtx, tx, grant)
	})
	if err != nil {
		return Grant{}, markStorage("grant scope", err)
	}
	return grant, nil
}

// insertTx writes one grant row inside the caller's transaction. It is the
// shared write path used by Grant and by initial-Owner designation, which
// persists the membership and the full grant set in one transaction.
//
// The insert uses the shared ON CONFLICT DO NOTHING path (ADR-0031 §5): a
// raised unique violation would abort the surrounding transaction on
// PostgreSQL (SQLSTATE 25P02) and poison ambient composition such as the
// API-008 DoTx handler, while the suppressed conflict affects 0 rows and
// leaves the transaction usable on both backends. application_grants
// carries exactly one unique constraint (its primary key), so a suppressed
// conflict is always the (application, user, scope) duplicate.
func (s *GrantStore) insertTx(ctx context.Context, tx DBTX, grant Grant) error {
	inserted, err := insertOnConflictDoNothing(ctx, tx, s.rebind,
		"INSERT INTO application_grants (application_id, user_id, scope, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
		grant.ApplicationID, grant.UserID, string(grant.Scope), formatTimestamp(grant.CreatedAt))
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("%w: application %q user %q scope %q", ErrDuplicateGrant, grant.ApplicationID, grant.UserID, grant.Scope)
	}
	return nil
}

// insertAllTx inserts multiple grants as chunked multi-row INSERTs
// (P2-013 round-1 PERF MAJOR-2b, round-2 quality M2). The caller holds the
// ambient transaction and has already verified the application and user
// exist. ON CONFLICT DO NOTHING matches the single-row insertTx discipline:
// a unique violation on the (application_id, user_id, scope) primary key
// must NOT abort an ambient PostgreSQL transaction (SQLSTATE 25P02) — the
// round-1 plain-INSERT + isUniqueViolation approach poisoned the tx. The
// RowsAffected check detects suppressed conflicts: fewer rows inserted than
// requested means at least one grant already existed, mapped to
// ErrDuplicateGrant. The multi-row form cannot identify which specific scope
// conflicted, so the error carries the application and user identity only.
func (s *GrantStore) insertAllTx(ctx context.Context, tx DBTX, grants []Grant) error {
	for _, chunk := range chunkSlice(grants, bulkGrantWriteChunk) {
		var query strings.Builder
		query.WriteString("INSERT INTO application_grants (application_id, user_id, scope, created_at) VALUES ")
		args := make([]any, 0, 4*len(chunk))
		for index, grant := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?, ?)")
			args = append(args, grant.ApplicationID, grant.UserID, string(grant.Scope), formatTimestamp(grant.CreatedAt))
		}
		query.WriteString(" ON CONFLICT DO NOTHING")
		result, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != int64(len(chunk)) && len(chunk) > 0 {
			return fmt.Errorf("%w: application %q user %q (%d of %d grants already existed)",
				ErrDuplicateGrant, chunk[0].ApplicationID, chunk[0].UserID, int64(len(chunk))-affected, len(chunk))
		}
	}
	return nil
}

// Revoke deletes one direct grant. A missing grant returns ErrGrantNotFound.
// Revocation takes effect immediately because authorization reads current rows
// (P2-001); this store only persists the deletion.
func (s *GrantStore) Revoke(ctx context.Context, applicationID, userID string, scope Scope) error {
	if err := ValidateScope(scope); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_grants WHERE application_id = ? AND user_id = ? AND scope = ?"),
		applicationID, userID, string(scope))
	if err != nil {
		return storageError("revoke grant", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("revoke grant rows affected", err)
	}
	if affected == 0 {
		return ErrGrantNotFound
	}
	return nil
}

// Has reports whether the (application, user, scope) grant exists.
func (s *GrantStore) Has(ctx context.Context, applicationID, userID string, scope Scope) (bool, error) {
	query := s.rebind.Rebind(
		"SELECT 1 FROM application_grants WHERE application_id = ? AND user_id = ? AND scope = ?")
	var one int
	err := s.db.QueryRowContext(ctx, query, applicationID, userID, string(scope)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storageError("check grant", err)
	}
	return true, nil
}

// ListForUser returns the user's direct grants within one application,
// ordered by scope ascending for deterministic listings.
func (s *GrantStore) ListForUser(ctx context.Context, applicationID, userID string) ([]Grant, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, scope, created_at FROM application_grants WHERE application_id = ? AND user_id = ? ORDER BY scope ASC")
	return s.list(ctx, "list grants for user", query, applicationID, userID)
}

// ListEffectiveScopesForUser returns the distinct scope strings the user
// holds within one application from BOTH direct grants (application_grants)
// and role assignments (application_role_assignments joined with
// application_role_grants), computed in ONE statement (P2-002, ADR-0031 §6).
// A single SELECT observes one snapshot on both backends (ARC-003), so a
// concurrent grant or assignment mutation cannot tear the union between two
// separate reads (P2-002 review, quality m6). UNION (not UNION ALL)
// deduplicates scopes reachable through both paths; ORDER BY scope ascending
// keeps the result deterministic for the engine's decision-input cache. A
// user with no grants and no assignments returns an empty set, never an
// error, so evaluation stays default-deny. The store performs no coverage
// evaluation; interpretation belongs to internal/authz.
func (s *GrantStore) ListEffectiveScopesForUser(ctx context.Context, applicationID, userID string) ([]Scope, error) {
	query := s.rebind.Rebind(
		`SELECT scope FROM application_grants WHERE application_id = ? AND user_id = ?
		 UNION
		 SELECT g.scope FROM application_role_assignments a
		 JOIN application_role_grants g ON g.application_id = a.application_id AND g.role_slug = a.role_slug
		 WHERE a.application_id = ? AND a.user_id = ?
		 ORDER BY scope ASC`)
	rows, err := s.db.QueryContext(ctx, query, applicationID, userID, applicationID, userID)
	if err != nil {
		return nil, storageError("list effective scopes for user", err)
	}
	defer func() { _ = rows.Close() }()
	var scopes []Scope
	for rows.Next() {
		var scope string
		if err := rows.Scan(&scope); err != nil {
			return nil, storageError("list effective scopes for user", err)
		}
		scopes = append(scopes, Scope(scope))
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list effective scopes for user", err)
	}
	return scopes, nil
}

// ListForApplication returns every direct grant within one application,
// ordered by user ID then scope ascending for deterministic listings.
func (s *GrantStore) ListForApplication(ctx context.Context, applicationID string) ([]Grant, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, scope, created_at FROM application_grants WHERE application_id = ? ORDER BY user_id ASC, scope ASC")
	return s.list(ctx, "list grants for application", query, applicationID)
}

// list runs one of the ordered grant listing queries.
func (s *GrantStore) list(ctx context.Context, op, query string, args ...any) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, storageError(op, err)
	}
	defer func() { _ = rows.Close() }()
	var grants []Grant
	for rows.Next() {
		var (
			grant     Grant
			scope     string
			createdAt string
		)
		if err := rows.Scan(&grant.ApplicationID, &grant.UserID, &scope, &createdAt); err != nil {
			return nil, storageError(op, err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError(op, fmt.Errorf("parse created_at: %w", err))
		}
		grant.Scope = Scope(scope)
		grant.CreatedAt = parsed
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(op, err)
	}
	return grants, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists, giving callers a domain sentinel instead of a raw foreign-key
// violation. The foreign key remains the integrity backstop against
// concurrent deletes.
func (s *GrantStore) requireApplication(ctx context.Context, applicationID string) error {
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

// requireUser returns the port's error (ErrUserNotFound for unknown IDs)
// unless the user exists. The lookup is identity-agnostic: local and OIDC
// accounts are indistinguishable through the port.
func (s *GrantStore) requireUser(ctx context.Context, userID string) error {
	if userID == "" {
		return ErrUserNotFound
	}
	_, err := s.users.ExistingUserByID(ctx, userID)
	return err
}
