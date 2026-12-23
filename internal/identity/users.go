package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Email and display-name bounds keep directory rows well-formed without
// imposing a normalization the specification does not define. Emails are
// stored and compared exactly as supplied (no case folding): the uniqueness
// constraint is exact-match, and login lookups use the same exact value.
const (
	maxEmailBytes       = 254
	maxDisplayNameBytes = 200
)

// User is one instance-wide account row. The instance-administrator marker
// is identity data only: P1-005 persists it and P2-001 enforces it; this
// package performs no authorization decision with it.
type User struct {
	ID                      string
	Email                   string
	DisplayName             string
	IsInstanceAdministrator bool
	Disabled                bool
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// UserStore is the user directory over the users and local_credentials
// tables. The zero value is not usable; construct one with NewUserStore.
type UserStore struct {
	db      DB
	backend contract.Backend
	now     func() time.Time
	newID   func() (string, error)
}

// UserStoreOption customizes a UserStore.
type UserStoreOption func(*UserStore)

// WithUserClock overrides the time source (tests).
func WithUserClock(now func() time.Time) UserStoreOption {
	return func(s *UserStore) { s.now = now }
}

// WithUserIDGenerator overrides the user ID generator (tests).
func WithUserIDGenerator(newID func() (string, error)) UserStoreOption {
	return func(s *UserStore) { s.newID = newID }
}

// NewUserStore builds the directory over db for backend.
func NewUserStore(db DB, backend contract.Backend, options ...UserStoreOption) *UserStore {
	s := &UserStore{db: db, backend: backend, now: realClock}
	s.newID = func() (string, error) { return newULID(s.now()) }
	for _, option := range options {
		option(s)
	}
	return s
}

// validEmail reports whether email is a well-formed exact-match address:
// 3-254 bytes, no leading or trailing whitespace, exactly one @ with
// non-empty local and domain parts.
func validEmail(email string) bool {
	if len(email) < 3 || len(email) > maxEmailBytes {
		return false
	}
	if strings.TrimSpace(email) != email {
		return false
	}
	if strings.Count(email, "@") != 1 {
		return false
	}
	local, domain, _ := strings.Cut(email, "@")
	return local != "" && domain != ""
}

// Create inserts a user row and its local credential row in one transaction.
// passwordHash is the complete versioned PHC string produced by Hasher.Hash;
// the pepper never reaches the database. The instance-administrator marker
// defaults to false; persisting it is P1-005 bootstrap scope.
func (s *UserStore) Create(ctx context.Context, email, displayName, passwordHash string) (User, error) {
	if !validEmail(email) {
		return User{}, fmt.Errorf("%w: %q", ErrInvalidEmail, email)
	}
	if displayName == "" || len(displayName) > maxDisplayNameBytes || strings.TrimSpace(displayName) != displayName {
		return User{}, ErrInvalidDisplayName
	}
	if passwordHash == "" {
		return User{}, fmt.Errorf("identity: password hash must not be empty")
	}
	now := s.now()
	user := User{
		Email:       email,
		DisplayName: displayName,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	// The ID is generated before the transaction so the callback only ever
	// returns domain sentinels or raw driver errors, which markStorage can
	// classify precisely (ADR-0026 D2).
	id, err := s.newID()
	if err != nil {
		return User{}, fmt.Errorf("identity: generate user id: %w", err)
	}
	user.ID = id
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		insertUser := s.backend.Rebind(
			"INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insertUser, user.ID, user.Email, user.DisplayName, false, false,
			formatTimestamp(user.CreatedAt), formatTimestamp(user.UpdatedAt)); err != nil {
			if isUniqueViolation(err) {
				return ErrDuplicateEmail
			}
			return err
		}
		insertCredential := s.backend.Rebind(
			"INSERT INTO local_credentials (user_id, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insertCredential, user.ID, passwordHash,
			formatTimestamp(now), formatTimestamp(now)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return User{}, markStorage("create user", err)
	}
	return user, nil
}

// ByEmail returns the user with exactly this email address.
func (s *UserStore) ByEmail(ctx context.Context, email string) (User, error) {
	query := s.backend.Rebind(
		"SELECT id, email, display_name, is_instance_administrator, disabled, created_at, updated_at FROM users WHERE email = ?")
	row := s.db.QueryRowContext(ctx, query, email)
	user, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, storageError("read user by email", err)
	}
	return user, nil
}

// ByID returns the user with this ID. It is the identity-agnostic
// existing-user lookup other tasks build on (P1-006): it returns identity
// data only and makes no provider-specific mapping decision.
func (s *UserStore) ByID(ctx context.Context, id string) (User, error) {
	return s.ByIDTx(ctx, s.db, id)
}

// ByIDTx returns the user with this ID, reading through the given handle
// instead of the store's own pool handle. The handle may be an ambient
// *sql.Tx, so a caller inside a transaction reads through that transaction
// rather than acquiring a second pool connection (P2-013 round-1 PERF
// MAJOR-1: a pool-backed read inside an ambient DoTx transaction deadlocks
// when the pool is exhausted — with MaxOpenConns(1) the read blocks until
// the context deadline while the transaction holds the only connection).
// The read joins the caller's transaction, so it observes the same snapshot
// and commits or rolls back with it.
func (s *UserStore) ByIDTx(ctx context.Context, db contract.DBTX, id string) (User, error) {
	query := s.backend.Rebind(
		"SELECT id, email, display_name, is_instance_administrator, disabled, created_at, updated_at FROM users WHERE id = ?")
	row := db.QueryRowContext(ctx, query, id)
	user, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, storageError("read user by id", err)
	}
	return user, nil
}

// IsInstanceAdministrator reads only the P1-005 instance-administrator marker
// for one user, without fetching the full user row (email, display name,
// timestamps). The authz engine's marker port uses this on every user-subject
// evaluation; fetching the full row for one boolean was a wasted round trip
// (P2-001 review round 1, perf m5). Unknown users return (false, nil) — the
// fail-closed default for the marker port.
func (s *UserStore) IsInstanceAdministrator(ctx context.Context, id string) (bool, error) {
	return s.IsInstanceAdministratorTx(ctx, s.db, id)
}

// IsInstanceAdministratorTx reads the instance-administrator marker through
// the given handle (which may be an ambient transaction), so a caller inside
// a transaction never reads through the pool (the P2-013 round-1 PERF MAJOR-1
// rule that produced ByIDTx: a pool-backed read inside a DoTx handler
// deadlocks when the pool is exhausted). P4-006 uses it for the in-transaction
// authorization revalidation of the atomic copy apply (coordinator pin 5).
func (s *UserStore) IsInstanceAdministratorTx(ctx context.Context, db contract.DBTX, id string) (bool, error) {
	query := s.backend.Rebind(
		"SELECT is_instance_administrator FROM users WHERE id = ?")
	var raw any
	err := db.QueryRowContext(ctx, query, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storageError("read instance-administrator marker", err)
	}
	marker, err := scanBool(raw)
	if err != nil {
		return false, storageError("scan instance-administrator marker", err)
	}
	return marker, nil
}

// CredentialByEmail returns the user and the stored PHC password hash for
// login. A user without a local credential row returns ErrNoLocalCredential;
// an unknown email returns ErrUserNotFound. One LEFT JOIN query distinguishes
// the two so the service can run the same dummy-verification path for both.
func (s *UserStore) CredentialByEmail(ctx context.Context, email string) (User, string, error) {
	query := s.backend.Rebind(`SELECT u.id, u.email, u.display_name, u.is_instance_administrator, u.disabled, u.created_at, u.updated_at, c.password_hash
		FROM users u LEFT JOIN local_credentials c ON c.user_id = u.id
		WHERE u.email = ?`)
	row := s.db.QueryRowContext(ctx, query, email)
	var (
		user               User
		passwordHash       sql.NullString
		markerRaw          any
		disabledRaw        any
		createdAt, updated string
	)
	err := row.Scan(&user.ID, &user.Email, &user.DisplayName, &markerRaw, &disabledRaw, &createdAt, &updated, &passwordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", ErrUserNotFound
	}
	if err != nil {
		return User{}, "", storageError("read credential by email", err)
	}
	if err := fillUserBools(&user, markerRaw, disabledRaw, createdAt, updated); err != nil {
		return User{}, "", storageError("read credential by email", err)
	}
	if !passwordHash.Valid {
		return user, "", ErrNoLocalCredential
	}
	return user, passwordHash.String, nil
}

// SetDisabled disables or enables a user. Disabling takes effect immediately:
// session validation checks the current row on every request, and the service
// layer additionally revokes the user's sessions on disable.
func (s *UserStore) SetDisabled(ctx context.Context, id string, disabled bool) error {
	now := formatTimestamp(s.now())
	result, err := s.db.ExecContext(ctx, s.backend.Rebind(
		"UPDATE users SET disabled = ?, updated_at = ? WHERE id = ?"), disabled, now, id)
	if err != nil {
		return storageError("set disabled", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("set disabled rows affected", err)
	}
	if affected == 0 {
		return ErrUserNotFound
	}
	return nil
}

// scanUser reads one users row from a single-row query.
func scanUser(row *sql.Row) (User, error) {
	var (
		user               User
		markerRaw          any
		disabledRaw        any
		createdAt, updated string
	)
	if err := row.Scan(&user.ID, &user.Email, &user.DisplayName, &markerRaw, &disabledRaw, &createdAt, &updated); err != nil {
		return User{}, err
	}
	if err := fillUserBools(&user, markerRaw, disabledRaw, createdAt, updated); err != nil {
		return User{}, err
	}
	return user, nil
}

// fillUserBools normalizes the backend boolean representations and parses
// the stored timestamps.
func fillUserBools(user *User, markerRaw, disabledRaw any, createdAt, updated string) error {
	marker, err := scanBool(markerRaw)
	if err != nil {
		return err
	}
	disabled, err := scanBool(disabledRaw)
	if err != nil {
		return err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return fmt.Errorf("identity: parse created_at: %w", err)
	}
	updatedAt, err := parseTimestamp(updated)
	if err != nil {
		return fmt.Errorf("identity: parse updated_at: %w", err)
	}
	user.IsInstanceAdministrator = marker
	user.Disabled = disabled
	user.CreatedAt = created
	user.UpdatedAt = updatedAt
	return nil
}

// isUniqueViolation reports whether err is a backend unique-constraint
// violation. Both adapters surface the constraint in the error text. Create
// can only hit the users email uniqueness in practice: the primary key is a
// fresh 80-bit-random ULID, so a key collision is not a realistic path.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate")
}
