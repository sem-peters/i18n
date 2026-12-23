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

// This file implements the custom-role and direct-grant persistence
// primitives (implementation plan P2-002; requirement AUTH-004) over the
// production migration 0003 role tables (application_roles,
// application_role_assignments) and the migration 0012 role-grant mapping
// (application_role_grants).
//
// The store persists roles, their bundled scoped grants, and user role
// assignments only. It makes no authorization decision (the P2-001 engine
// evaluates the expanded grant union), performs no caller authorization
// (access.manage enforcement belongs to the consuming service/API layer),
// and applies no idempotency (the P2-002 access service composes the P2-001
// API-008 primitive around these primitives). Scope strings stay opaque
// here: ValidateScope checks only the storage shape; the ADR-0028
// vocabulary level rules are enforced at issuance by the service layer,
// which may import internal/authz while this package may not (ADR-0002).

// Role is one application-owned reusable named role row (AUTH-004). Slugs
// follow the ADR-0006 grammar and are unique within the application; the
// display name is separate mutable data. Roles are creation-time bundles:
// the Viewer/Translator/Maintainer/Owner templates stamp an initial grant
// set, after which the role is an ordinary mutable role and the template
// imposes no restriction.
type Role struct {
	ApplicationID string
	Slug          string
	DisplayName   string
	CreatedAt     time.Time
}

// RoleGrant is one scoped grant bundled into a role. The scope string is
// the same opaque vocabulary application_grants persists; the authorization
// engine interprets it identically whether it arrives directly or through a
// role (AUTH-002 allow union).
type RoleGrant struct {
	ApplicationID string
	RoleSlug      string
	Scope         Scope
	CreatedAt     time.Time
}

// RoleAssignment is one user-to-role assignment within an application.
// Users and API keys may receive roles or direct grants (AUTH-004); this
// store persists user assignments only — API-key assignments arrive with
// P2-004 over the same role tables' subject dimension.
type RoleAssignment struct {
	ApplicationID string
	UserID        string
	RoleSlug      string
	CreatedAt     time.Time
}

// RoleTemplate names one AUTH-004 creation template. Templates stamp an
// initial grant set at role creation; they are NOT immutable restrictions:
// a role created from a template is edited, granted, and revoked exactly
// like any other role, and editing it never affects other roles created
// from the same template.
type RoleTemplate string

const (
	// RoleTemplateViewer stamps read-only content access.
	RoleTemplateViewer RoleTemplate = "viewer"
	// RoleTemplateTranslator stamps content read/write/auto-translate.
	RoleTemplateTranslator RoleTemplate = "translator"
	// RoleTemplateMaintainer stamps translator powers plus environment
	// copy/exact-replace, structure and application management, and audit
	// reading — but not access.manage, the separate trusted
	// access-administration grant (AUTH-005/AUTH-006).
	RoleTemplateMaintainer RoleTemplate = "maintainer"
	// RoleTemplateOwner stamps the complete application-level grant set
	// (FullApplicationGrantScopes), matching the DOM-003 initial Owner.
	RoleTemplateOwner RoleTemplate = "owner"
)

// roleTemplateScopes maps each template to its initial application-scope
// grant set, derived from the AUTH-003 scope matrix. The sets are stable
// and ordered; they are creation-time defaults, not ceilings.
var roleTemplateScopes = map[RoleTemplate][]Scope{
	RoleTemplateViewer: {
		ScopeContentRead,
	},
	RoleTemplateTranslator: {
		ScopeContentRead,
		ScopeContentWrite,
		ScopeContentAutoTranslate,
	},
	RoleTemplateMaintainer: {
		ScopeContentRead,
		ScopeContentWrite,
		ScopeContentAutoTranslate,
		ScopeEnvironmentCopy,
		ScopeEnvironmentExactReplace,
		ScopeStructureManage,
		ScopeApplicationManage,
		ScopeAuditRead,
	},
	RoleTemplateOwner: fullApplicationGrantScopes,
}

// ParseRoleTemplate validates one template name. The error names the valid
// set so a caller can correct the request without consulting this package.
func ParseRoleTemplate(raw string) (RoleTemplate, error) {
	template := RoleTemplate(raw)
	if _, ok := roleTemplateScopes[template]; !ok {
		return "", fmt.Errorf("%w: %q (valid templates: %s)", ErrUnknownRoleTemplate, raw, validRoleTemplates())
	}
	return template, nil
}

// validRoleTemplates returns the comma-separated valid template names in
// stable (sorted) order for error messages. The names are DERIVED from the
// roleTemplateScopes map keys so the error text can never drift from the
// templates the map actually defines (P2-002 R2, quality minor 1: the former
// hardcoded string duplicated the map keys).
func validRoleTemplates() string {
	names := make([]string, 0, len(roleTemplateScopes))
	for name := range roleTemplateScopes {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Scopes returns the template's initial grant set in stable order, or an
// ErrUnknownRoleTemplate error for an unrecognized template (P2-002 review,
// quality m5: the former signature returned nil for unknown templates,
// which callers could misread as an empty grant set). The returned slice is
// a copy.
func (t RoleTemplate) Scopes() ([]Scope, error) {
	scopes, ok := roleTemplateScopes[t]
	if !ok {
		return nil, fmt.Errorf("%w: %q (valid templates: %s)", ErrUnknownRoleTemplate, t, validRoleTemplates())
	}
	return append([]Scope(nil), scopes...), nil
}

// RoleStore is the role repository over the application_roles,
// application_role_grants, and application_role_assignments tables. The
// zero value is not usable; construct one with NewRoleStore.
//
// Verb families follow the package convention (P2-002 review, ux minor 6):
//   - role identity: Create / CreateFromTemplate (shared unexported create
//     path), Get, List, UpdateDisplayName, Delete (slugs immutable, DOM-002);
//   - role grants: AddGrant / RemoveGrant / ListGrants;
//   - assignments: Assign / Unassign / ListAssignmentsForUser /
//     ListAssignmentsForRole.
//
// The effective-scopes union read the engine consumes lives on GrantStore
// (ListEffectiveScopesForUser, ADR-0031 §6), not here.
type RoleStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	users  ExistingUserLookup
	hooks  TxHooks
}

// NewRoleStore builds the repository over db. users is the identity-agnostic
// existing-user lookup port; role assignment validates that the assignee is
// an existing instance-wide user, exactly like grant issuance. It panics on
// nil required dependencies, which are programmer errors.
func NewRoleStore(db DBTX, rebind Rebinder, users ExistingUserLookup, options ...StoreOption) *RoleStore {
	if db == nil {
		panic("domain: NewRoleStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewRoleStore requires a rebinder")
	}
	if users == nil {
		panic("domain: NewRoleStore requires an existing-user lookup port")
	}
	cfg := newStoreConfig(options)
	return &RoleStore{db: db, rebind: rebind, now: cfg.now, users: users, hooks: cfg.hooks}
}

// Create inserts one empty role. A duplicate (application, slug) returns
// ErrDuplicateRoleSlug. Create bundles no grants; template stamping belongs
// to CreateFromTemplate and later editing to AddGrant/RemoveGrant.
func (s *RoleStore) Create(ctx context.Context, applicationID, slug, displayName string) (Role, error) {
	return s.create(ctx, applicationID, slug, displayName, nil)
}

// CreateFromTemplate inserts one role stamped with the template's initial
// grant set in a single transaction (AUTH-004 template creation). Any
// failure rolls back both the role and every grant row. The template is a
// creation-time default only: afterwards the role is ordinary mutable data.
func (s *RoleStore) CreateFromTemplate(ctx context.Context, applicationID, slug, displayName string, template RoleTemplate) (Role, error) {
	scopes, err := template.Scopes()
	if err != nil {
		return Role{}, err
	}
	return s.create(ctx, applicationID, slug, displayName, scopes)
}

// create is the shared role-creation path (P2-002 review, ux minor 6): both
// exported constructors validate identically and differ only in the initial
// grant set, so the duality lives in one unexported method. A nil scopes
// slice creates an empty role.
func (s *RoleStore) create(ctx context.Context, applicationID, slug, displayName string, scopes []Scope) (Role, error) {
	if err := ValidateSlug(slug); err != nil {
		return Role{}, err
	}
	if err := ValidateDisplayName(displayName); err != nil {
		return Role{}, err
	}
	for _, scope := range scopes {
		if err := ValidateScope(scope); err != nil {
			return Role{}, err
		}
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return Role{}, err
	}
	role := Role{ApplicationID: applicationID, Slug: slug, DisplayName: displayName, CreatedAt: s.now()}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		if err := s.insertRoleTx(txCtx, tx, role); err != nil {
			return err
		}
		for _, scope := range scopes {
			grant := RoleGrant{
				ApplicationID: applicationID,
				RoleSlug:      slug,
				Scope:         scope,
				CreatedAt:     role.CreatedAt,
			}
			if err := s.insertRoleGrantTx(txCtx, tx, grant); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Role{}, markStorage("create role", err)
	}
	return role, nil
}

// insertRoleTx writes one role row inside the caller's transaction using the
// shared ON CONFLICT DO NOTHING path (ADR-0031 §5): a raised unique
// violation would abort the surrounding transaction on PostgreSQL (SQLSTATE
// 25P02) and poison ambient composition such as the API-008 DoTx handler,
// while the suppressed conflict affects 0 rows and leaves the transaction
// usable on both backends. The table's primary key is its only unique
// constraint, so a suppressed conflict is always the (application, slug)
// duplicate.
func (s *RoleStore) insertRoleTx(ctx context.Context, tx DBTX, role Role) error {
	inserted, err := insertOnConflictDoNothing(ctx, tx, s.rebind,
		"INSERT INTO application_roles (application_id, slug, display_name, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
		role.ApplicationID, role.Slug, role.DisplayName, formatTimestamp(role.CreatedAt))
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("%w: application %q slug %q", ErrDuplicateRoleSlug, role.ApplicationID, role.Slug)
	}
	return nil
}

// Get reads one role. A missing role returns ErrRoleNotFound.
func (s *RoleStore) Get(ctx context.Context, applicationID, slug string) (Role, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, slug, display_name, created_at FROM application_roles WHERE application_id = ? AND slug = ?")
	row := s.db.QueryRowContext(ctx, query, applicationID, slug)
	var (
		role      Role
		createdAt string
	)
	err := row.Scan(&role.ApplicationID, &role.Slug, &role.DisplayName, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrRoleNotFound
	}
	if err != nil {
		return Role{}, storageError("get role", err)
	}
	parsed, err := parseTimestamp(createdAt)
	if err != nil {
		return Role{}, storageError("get role", fmt.Errorf("parse created_at: %w", err))
	}
	role.CreatedAt = parsed
	return role, nil
}

// List returns the application's roles ordered by slug ascending for
// deterministic listings.
func (s *RoleStore) List(ctx context.Context, applicationID string) ([]Role, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, slug, display_name, created_at FROM application_roles WHERE application_id = ? ORDER BY slug ASC")
	rows, err := s.db.QueryContext(ctx, query, applicationID)
	if err != nil {
		return nil, storageError("list roles", err)
	}
	defer func() { _ = rows.Close() }()
	var roles []Role
	for rows.Next() {
		var (
			role      Role
			createdAt string
		)
		if err := rows.Scan(&role.ApplicationID, &role.Slug, &role.DisplayName, &createdAt); err != nil {
			return nil, storageError("list roles", err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError("list roles", fmt.Errorf("parse created_at: %w", err))
		}
		role.CreatedAt = parsed
		roles = append(roles, role)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list roles", err)
	}
	return roles, nil
}

// UpdateDisplayName updates the mutable display name of one role. A missing
// role returns ErrRoleNotFound. Slugs are immutable in v1 (DOM-002); there
// is deliberately no slug-update path.
func (s *RoleStore) UpdateDisplayName(ctx context.Context, applicationID, slug, displayName string) (Role, error) {
	if err := ValidateDisplayName(displayName); err != nil {
		return Role{}, err
	}
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_roles SET display_name = ? WHERE application_id = ? AND slug = ?"),
		displayName, applicationID, slug)
	if err != nil {
		return Role{}, storageError("update role display name", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Role{}, storageError("update role display name rows affected", err)
	}
	if affected == 0 {
		return Role{}, ErrRoleNotFound
	}
	return s.Get(ctx, applicationID, slug)
}

// Delete removes one role. The composite foreign keys cascade the deletion
// to the role's grants (application_role_grants) and assignments
// (application_role_assignments), so deleting a role revokes it from every
// assignee immediately. A missing role returns ErrRoleNotFound.
func (s *RoleStore) Delete(ctx context.Context, applicationID, slug string) error {
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_roles WHERE application_id = ? AND slug = ?"), applicationID, slug)
	if err != nil {
		return storageError("delete role", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("delete role rows affected", err)
	}
	if affected == 0 {
		return ErrRoleNotFound
	}
	return nil
}

// AddGrant bundles one scoped grant into an existing role. A duplicate
// (application, role, scope) returns ErrDuplicateRoleGrant; a missing role
// returns ErrRoleNotFound. The scope shape is validated here; the
// interpreted vocabulary level rules are enforced at issuance by the
// service layer (ADR-0002 keeps this package driver- and authz-free).
func (s *RoleStore) AddGrant(ctx context.Context, applicationID, roleSlug string, scope Scope) (RoleGrant, error) {
	if err := ValidateScope(scope); err != nil {
		return RoleGrant{}, err
	}
	if err := s.requireRole(ctx, applicationID, roleSlug); err != nil {
		return RoleGrant{}, err
	}
	grant := RoleGrant{
		ApplicationID: applicationID,
		RoleSlug:      roleSlug,
		Scope:         scope,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		return s.insertRoleGrantTx(txCtx, tx, grant)
	})
	if err != nil {
		return RoleGrant{}, markStorage("add role grant", err)
	}
	return grant, nil
}

// insertRoleGrantTx writes one role-grant row inside the caller's
// transaction using the shared ON CONFLICT DO NOTHING path (ADR-0031 §5),
// for the same ambient-transaction safety as insertRoleTx.
func (s *RoleStore) insertRoleGrantTx(ctx context.Context, tx DBTX, grant RoleGrant) error {
	inserted, err := insertOnConflictDoNothing(ctx, tx, s.rebind,
		"INSERT INTO application_role_grants (application_id, role_slug, scope, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
		grant.ApplicationID, grant.RoleSlug, string(grant.Scope), formatTimestamp(grant.CreatedAt))
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("%w: application %q role %q scope %q", ErrDuplicateRoleGrant, grant.ApplicationID, grant.RoleSlug, grant.Scope)
	}
	return nil
}

// RemoveGrant removes one scoped grant from a role. Grant removal takes
// effect immediately because authorization reads current rows (P2-001);
// every assignee loses the scope unless another grant or role covers it
// (AUTH-002 allow union). A missing row returns ErrRoleGrantNotFound.
func (s *RoleStore) RemoveGrant(ctx context.Context, applicationID, roleSlug string, scope Scope) error {
	if err := ValidateScope(scope); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_role_grants WHERE application_id = ? AND role_slug = ? AND scope = ?"),
		applicationID, roleSlug, string(scope))
	if err != nil {
		return storageError("remove role grant", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("remove role grant rows affected", err)
	}
	if affected == 0 {
		return ErrRoleGrantNotFound
	}
	return nil
}

// ListGrants returns the role's bundled grants ordered by scope ascending
// for deterministic listings.
func (s *RoleStore) ListGrants(ctx context.Context, applicationID, roleSlug string) ([]RoleGrant, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, role_slug, scope, created_at FROM application_role_grants WHERE application_id = ? AND role_slug = ? ORDER BY scope ASC")
	rows, err := s.db.QueryContext(ctx, query, applicationID, roleSlug)
	if err != nil {
		return nil, storageError("list role grants", err)
	}
	defer func() { _ = rows.Close() }()
	var grants []RoleGrant
	for rows.Next() {
		var (
			grant     RoleGrant
			scope     string
			createdAt string
		)
		if err := rows.Scan(&grant.ApplicationID, &grant.RoleSlug, &scope, &createdAt); err != nil {
			return nil, storageError("list role grants", err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError("list role grants", fmt.Errorf("parse created_at: %w", err))
		}
		grant.Scope = Scope(scope)
		grant.CreatedAt = parsed
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list role grants", err)
	}
	return grants, nil
}

// Assign assigns one existing role to one existing user within the
// application. A duplicate (application, user, role) returns
// ErrDuplicateRoleAssignment; a missing role returns ErrRoleNotFound and an
// unknown user returns the lookup port's ErrUserNotFound. Assignment
// creates no membership and no direct grant rows: effective access comes
// from the engine's union over direct and role-expanded grants.
func (s *RoleStore) Assign(ctx context.Context, applicationID, userID, roleSlug string) (RoleAssignment, error) {
	if err := s.requireRole(ctx, applicationID, roleSlug); err != nil {
		return RoleAssignment{}, err
	}
	if err := s.requireUser(ctx, userID); err != nil {
		return RoleAssignment{}, err
	}
	assignment := RoleAssignment{
		ApplicationID: applicationID,
		UserID:        userID,
		RoleSlug:      roleSlug,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// Shared ON CONFLICT DO NOTHING path (ADR-0031 §5), for the same
		// ambient-transaction safety as insertRoleTx.
		inserted, err := insertOnConflictDoNothing(txCtx, tx, s.rebind,
			"INSERT INTO application_role_assignments (application_id, user_id, role_slug, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
			assignment.ApplicationID, assignment.UserID, assignment.RoleSlug, formatTimestamp(assignment.CreatedAt))
		if err != nil {
			return err
		}
		if !inserted {
			return fmt.Errorf("%w: application %q user %q role %q", ErrDuplicateRoleAssignment, assignment.ApplicationID, assignment.UserID, assignment.RoleSlug)
		}
		return nil
	})
	if err != nil {
		return RoleAssignment{}, markStorage("assign role", err)
	}
	return assignment, nil
}

// Unassign removes one role assignment. Revocation takes effect immediately
// because authorization reads current rows (P2-001). A missing assignment
// returns ErrRoleAssignmentNotFound.
func (s *RoleStore) Unassign(ctx context.Context, applicationID, userID, roleSlug string) error {
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_role_assignments WHERE application_id = ? AND user_id = ? AND role_slug = ?"),
		applicationID, userID, roleSlug)
	if err != nil {
		return storageError("unassign role", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("unassign role rows affected", err)
	}
	if affected == 0 {
		return ErrRoleAssignmentNotFound
	}
	return nil
}

// ListAssignmentsForUser returns the user's role assignments within one
// application, ordered by role slug ascending for deterministic listings.
func (s *RoleStore) ListAssignmentsForUser(ctx context.Context, applicationID, userID string) ([]RoleAssignment, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, role_slug, created_at FROM application_role_assignments WHERE application_id = ? AND user_id = ? ORDER BY role_slug ASC")
	return s.listAssignments(ctx, "list role assignments for user", query, applicationID, userID)
}

// ListAssignmentsForRole returns every assignment of one role within the
// application, ordered by user ID ascending for deterministic listings.
func (s *RoleStore) ListAssignmentsForRole(ctx context.Context, applicationID, roleSlug string) ([]RoleAssignment, error) {
	query := s.rebind.Rebind(
		"SELECT application_id, user_id, role_slug, created_at FROM application_role_assignments WHERE application_id = ? AND role_slug = ? ORDER BY user_id ASC")
	return s.listAssignments(ctx, "list role assignments for role", query, applicationID, roleSlug)
}

// listAssignments runs one of the ordered assignment listing queries.
func (s *RoleStore) listAssignments(ctx context.Context, op, query string, args ...any) ([]RoleAssignment, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, storageError(op, err)
	}
	defer func() { _ = rows.Close() }()
	var assignments []RoleAssignment
	for rows.Next() {
		var (
			assignment RoleAssignment
			createdAt  string
		)
		if err := rows.Scan(&assignment.ApplicationID, &assignment.UserID, &assignment.RoleSlug, &createdAt); err != nil {
			return nil, storageError(op, err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError(op, fmt.Errorf("parse created_at: %w", err))
		}
		assignment.CreatedAt = parsed
		assignments = append(assignments, assignment)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(op, err)
	}
	return assignments, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists; the foreign key remains the integrity backstop against concurrent
// deletes.
func (s *RoleStore) requireApplication(ctx context.Context, applicationID string) error {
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

// requireRole returns ErrRoleNotFound unless the role exists in the
// application; the composite foreign key remains the integrity backstop.
func (s *RoleStore) requireRole(ctx context.Context, applicationID, slug string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM application_roles WHERE application_id = ? AND slug = ?"), applicationID, slug).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRoleNotFound
	}
	if err != nil {
		return storageError("check role exists", err)
	}
	return nil
}

// requireUser resolves the user through the identity-agnostic port.
func (s *RoleStore) requireUser(ctx context.Context, userID string) error {
	if userID == "" {
		return ErrUserNotFound
	}
	_, err := s.users.ExistingUserByID(ctx, userID)
	return err
}
