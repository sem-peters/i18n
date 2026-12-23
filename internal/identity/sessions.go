package identity

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Session defaults from ADR-0018 sections 3.1 and 3.2, mirroring the P1-001
// configuration defaults: 7-day idle expiry, 30-day absolute expiry,
// 24-hour rotation, and 24-hour CSRF token rotation.
const (
	DefaultSessionIdleTimeout      = 7 * 24 * time.Hour
	DefaultSessionAbsoluteTimeout  = 30 * 24 * time.Hour
	DefaultSessionRotationInterval = 24 * time.Hour
	DefaultCSRFTokenTTL            = 24 * time.Hour
	// DefaultIdleRefreshInterval bounds how often Validate persists the
	// sliding last_seen refresh (F10): one write per minute per session
	// instead of one write per authenticated request.
	DefaultIdleRefreshInterval = 60 * time.Second
)

// SessionState is the sessions.state value. The migration CHECK constraint
// allows exactly these values on both backends.
type SessionState string

const (
	StateActive  SessionState = "active"
	StateRotated SessionState = "rotated"
	StateRevoked SessionState = "revoked"
	StateExpired SessionState = "expired"
)

// RevocationReason records why a session was revoked. self_logout is the
// ADR-0018 section 7 reason the deferred P2-001 logout replay recognizes;
// the remaining reasons are ineligible for that replay by construction.
type RevocationReason string

const (
	ReasonSelfLogout          RevocationReason = "self_logout"
	ReasonAdminDisable        RevocationReason = "admin_disable"
	ReasonSecurityRevocation  RevocationReason = "security_revocation"
	ReasonRotationFamilyReuse RevocationReason = "rotation_family_reuse"
	ReasonPasswordChange      RevocationReason = "password_change"
	ReasonRecovery            RevocationReason = "recovery"
)

// SessionConfig holds the session lifetimes. IdleTimeout is the sliding
// inactivity limit, AbsoluteTimeout bounds the whole family lifetime
// (rotation never extends it), RotationInterval is the age of the current
// session ID after which rotation is due, CSRFTokenTTL bounds a
// session-bound CSRF token, and IdleRefreshInterval throttles how often
// Validate persists the sliding last_seen refresh (F10).
type SessionConfig struct {
	IdleTimeout         time.Duration
	AbsoluteTimeout     time.Duration
	RotationInterval    time.Duration
	CSRFTokenTTL        time.Duration
	IdleRefreshInterval time.Duration
}

// DefaultSessionConfig returns the ADR-0018 defaults.
func DefaultSessionConfig() SessionConfig {
	return SessionConfig{
		IdleTimeout:         DefaultSessionIdleTimeout,
		AbsoluteTimeout:     DefaultSessionAbsoluteTimeout,
		RotationInterval:    DefaultSessionRotationInterval,
		CSRFTokenTTL:        DefaultCSRFTokenTTL,
		IdleRefreshInterval: DefaultIdleRefreshInterval,
	}
}

// withDefaults applies the zero-value defaults: a fully zero config selects
// DefaultSessionConfig, and an unset IdleRefreshInterval selects
// DefaultIdleRefreshInterval.
func (c SessionConfig) withDefaults() SessionConfig {
	if c == (SessionConfig{}) {
		return DefaultSessionConfig()
	}
	if c.IdleRefreshInterval == 0 {
		c.IdleRefreshInterval = DefaultIdleRefreshInterval
	}
	return c
}

// valid reports whether the lifetimes are positive and correctly ordered,
// mirroring the P1-001 configuration validation rules.
func (c SessionConfig) valid() bool {
	return c.IdleTimeout > 0 && c.AbsoluteTimeout > 0 && c.RotationInterval > 0 && c.CSRFTokenTTL > 0 &&
		c.IdleRefreshInterval > 0 &&
		c.RotationInterval <= c.IdleTimeout && c.IdleTimeout <= c.AbsoluteTimeout &&
		c.IdleRefreshInterval <= c.IdleTimeout
}

// Session is one server-side session row. The raw session ID is never part
// of this type: only its SHA-256 hash is stored (ADR-0018 section 3.1).
type Session struct {
	IDHash            string
	UserID            string
	FamilyID          string
	State             SessionState
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	RotatedToHash     string
	RevocationReason  RevocationReason
	RevokedAt         *time.Time
}

// NeedsRotation reports whether the current session ID is older than the
// rotation interval at now. Rotation creates a fresh ID whose CreatedAt
// restarts this clock; the family absolute expiry is unchanged.
func (s Session) NeedsRotation(now time.Time, interval time.Duration) bool {
	return !now.Before(s.CreatedAt.Add(interval))
}

// SessionStore manages opaque SPA sessions and their session-bound CSRF
// tokens over the sessions and session_csrf_tokens tables. The zero value is
// not usable; construct one with NewSessionStore.
type SessionStore struct {
	db       DB
	backend  contract.Backend
	now      func() time.Time
	cfg      SessionConfig
	newToken func() (string, error)
	newID    func() (string, error)
	audit    AuditRecorder
}

// SessionStoreOption customizes a SessionStore.
type SessionStoreOption func(*SessionStore)

// WithSessionClock overrides the time source (tests).
func WithSessionClock(now func() time.Time) SessionStoreOption {
	return func(s *SessionStore) { s.now = now }
}

// WithSessionTokenGenerator overrides the raw session/CSRF token generator
// (tests).
func WithSessionTokenGenerator(newToken func() (string, error)) SessionStoreOption {
	return func(s *SessionStore) { s.newToken = newToken }
}

// WithSessionIDGenerator overrides the family ID generator (tests).
func WithSessionIDGenerator(newID func() (string, error)) SessionStoreOption {
	return func(s *SessionStore) { s.newID = newID }
}

// WithSessionAuditRecorder wires the contract audit recorder into the store
// so the rotation-family-reuse revocation emits its identity.session.revoked
// event at the detection point (ADR-0026 D4). Nil keeps the no-op recorder.
func WithSessionAuditRecorder(recorder AuditRecorder) SessionStoreOption {
	return func(s *SessionStore) {
		if recorder != nil {
			s.audit = recorder
		}
	}
}

// NewSessionStore builds the session store over db for backend. A zero
// SessionConfig selects DefaultSessionConfig; an invalid explicit config is
// rejected by NewService.
func NewSessionStore(db DB, backend contract.Backend, cfg SessionConfig, options ...SessionStoreOption) *SessionStore {
	cfg = cfg.withDefaults()
	s := &SessionStore{db: db, backend: backend, now: realClock, cfg: cfg, newToken: newRandomToken, audit: NoopAuditRecorder}
	s.newID = func() (string, error) { return newULID(s.now()) }
	for _, option := range options {
		option(s)
	}
	return s
}

// Config returns the store's session lifetimes.
func (s *SessionStore) Config() SessionConfig { return s.cfg }

// Create inserts a new active session for userID in a fresh family. It
// returns the stored record and the raw session ID; the raw ID is returned
// exactly once and only its hash is persisted.
func (s *SessionStore) Create(ctx context.Context, userID string) (Session, string, error) {
	now := s.now()
	rawID, err := s.newToken()
	if err != nil {
		return Session{}, "", err
	}
	familyID, err := s.newID()
	if err != nil {
		return Session{}, "", err
	}
	session := Session{
		IDHash:            hashToken(rawID),
		UserID:            userID,
		FamilyID:          familyID,
		State:             StateActive,
		CreatedAt:         now,
		LastSeenAt:        now,
		IdleExpiresAt:     now.Add(s.cfg.IdleTimeout),
		AbsoluteExpiresAt: now.Add(s.cfg.AbsoluteTimeout),
	}
	insert := s.backend.Rebind(`INSERT INTO sessions
		(id_hash, user_id, family_id, state, created_at, last_seen_at, idle_expires_at, absolute_expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := s.db.ExecContext(ctx, insert, session.IDHash, session.UserID, session.FamilyID, string(session.State),
		formatTimestamp(session.CreatedAt), formatTimestamp(session.LastSeenAt),
		formatTimestamp(session.IdleExpiresAt), formatTimestamp(session.AbsoluteExpiresAt)); err != nil {
		return Session{}, "", storageError("insert session", err)
	}
	return session, rawID, nil
}

// Validate resolves a raw session ID and returns the active session,
// refreshing its sliding idle expiry. Outcomes:
//
//   - unknown ID: ErrSessionNotFound.
//   - rotated ID: rotated-ID reuse is detected, every active session in the
//     family is revoked with ReasonRotationFamilyReuse, and ErrSessionRevoked
//     is returned (ADR-0018 section 3.1).
//   - revoked ID: ErrSessionRevoked.
//   - idle- or absolute-expired ID: the row is marked expired and
//     ErrSessionExpired is returned.
//   - disabled user: ErrUserDisabled (disable takes effect immediately).
//
// The sliding refresh is throttled (F10): last_seen_at and idle_expires_at
// are persisted at most once per IdleRefreshInterval per session instead of
// on every authenticated request, removing the write from the common read
// path. Because the stored deadline can then lag actual activity by up to
// one interval, the idle check adds that interval back as grace — a session
// is never expired early, only at most one IdleRefreshInterval late. The
// absolute expiry is a hard bound with no grace. The returned record always
// carries the in-memory refreshed values.
func (s *SessionStore) Validate(ctx context.Context, rawID string) (Session, error) {
	now := s.now()
	session, userDisabled, err := s.load(ctx, hashToken(rawID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, storageError("load session", err)
	}
	switch session.State {
	case StateRotated:
		// Old-ID reuse: revoke the whole family before rejecting, and emit
		// the contract audit event at the detection point (ADR-0026 D4) —
		// but only when this call actually revoked rows, so repeated
		// presentations of the same rotated ID do not re-emit.
		revoked, err := s.revokeFamilyByID(ctx, session.FamilyID, ReasonRotationFamilyReuse, now)
		if err != nil {
			return Session{}, err
		}
		if revoked {
			s.audit.RecordAudit(ctx, AuditEvent{
				Action:        ActionSessionRevoked,
				ActorUserID:   session.UserID,
				SessionFamily: session.FamilyID,
				Metadata:      map[string]string{"reason": string(ReasonRotationFamilyReuse), "scope": "family"},
			})
		}
		return Session{}, ErrSessionRevoked
	case StateRevoked:
		return Session{}, ErrSessionRevoked
	case StateExpired:
		return Session{}, ErrSessionExpired
	case StateActive:
	default:
		return Session{}, storageError("validate session", fmt.Errorf("unknown session state %q", session.State))
	}
	if userDisabled {
		return Session{}, ErrUserDisabled
	}
	if !now.Before(session.AbsoluteExpiresAt) {
		if err := s.markExpired(ctx, session.IDHash, now); err != nil {
			return Session{}, err
		}
		return Session{}, ErrSessionExpired
	}
	if !now.Before(session.IdleExpiresAt.Add(s.cfg.IdleRefreshInterval)) {
		if err := s.markExpired(ctx, session.IDHash, now); err != nil {
			return Session{}, err
		}
		return Session{}, ErrSessionExpired
	}
	storedLastSeen := session.LastSeenAt
	// Refresh the sliding idle window in memory.
	session.LastSeenAt = now
	session.IdleExpiresAt = now.Add(s.cfg.IdleTimeout)
	if now.Sub(storedLastSeen) < s.cfg.IdleRefreshInterval {
		// Throttle-skip path: no write means the UPDATE's WHERE-state guard
		// does not run, so re-check the row is still active with a cheap
		// indexed read before reporting success (round-2 F6). The row
		// loaded above may have been rotated or revoked concurrently since.
		var state string
		err := s.db.QueryRowContext(ctx, s.backend.Rebind("SELECT state FROM sessions WHERE id_hash = ?"), session.IDHash).Scan(&state)
		if err != nil {
			return Session{}, storageError("re-check session state", err)
		}
		if SessionState(state) != StateActive {
			return Session{}, ErrSessionNotActive
		}
		return session, nil
	}
	update := s.backend.Rebind("UPDATE sessions SET last_seen_at = ?, idle_expires_at = ? WHERE id_hash = ? AND state = ?")
	result, err := s.db.ExecContext(ctx, update, formatTimestamp(session.LastSeenAt), formatTimestamp(session.IdleExpiresAt),
		session.IDHash, string(StateActive))
	if err != nil {
		return Session{}, storageError("refresh session", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Session{}, storageError("refresh session rows affected", err)
	}
	if affected != 1 {
		// TOCTOU: a concurrent rotation or revocation moved the row out of
		// active between the read and this write; do not report success.
		return Session{}, ErrSessionNotActive
	}
	return session, nil
}

// Rotate atomically replaces the current active session ID with a fresh ID
// in the same family: the old row is marked rotated with rotated_to_hash
// pointing at the successor, and the successor inherits the family absolute
// expiry (rotation never extends it). It returns the new record and the new
// raw ID. Presenting the old ID afterwards is reuse and revokes the family
// through Validate.
func (s *SessionStore) Rotate(ctx context.Context, rawID string) (Session, string, error) {
	now := s.now()
	newRawID, err := s.newToken()
	if err != nil {
		return Session{}, "", err
	}
	var newSession Session
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		current, userDisabled, err := s.loadTx(txCtx, tx, hashToken(rawID), true)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		if err != nil {
			return err
		}
		if current.State != StateActive {
			return ErrSessionNotActive
		}
		if userDisabled {
			return ErrUserDisabled
		}
		if !now.Before(current.AbsoluteExpiresAt) ||
			!now.Before(current.IdleExpiresAt.Add(s.cfg.IdleRefreshInterval)) {
			// Same grace as Validate: the stored idle deadline can lag
			// actual activity by up to one refresh interval (F10).
			return ErrSessionExpired
		}
		newSession = Session{
			IDHash:            hashToken(newRawID),
			UserID:            current.UserID,
			FamilyID:          current.FamilyID,
			State:             StateActive,
			CreatedAt:         now,
			LastSeenAt:        now,
			IdleExpiresAt:     now.Add(s.cfg.IdleTimeout),
			AbsoluteExpiresAt: current.AbsoluteExpiresAt,
		}
		insert := s.backend.Rebind(`INSERT INTO sessions
			(id_hash, user_id, family_id, state, created_at, last_seen_at, idle_expires_at, absolute_expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(txCtx, insert, newSession.IDHash, newSession.UserID, newSession.FamilyID, string(newSession.State),
			formatTimestamp(newSession.CreatedAt), formatTimestamp(newSession.LastSeenAt),
			formatTimestamp(newSession.IdleExpiresAt), formatTimestamp(newSession.AbsoluteExpiresAt)); err != nil {
			return err
		}
		update := s.backend.Rebind("UPDATE sessions SET state = ?, rotated_to_hash = ? WHERE id_hash = ? AND state = ?")
		result, err := tx.ExecContext(txCtx, update, string(StateRotated), newSession.IDHash, current.IDHash, string(StateActive))
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			// A concurrent rotation already moved this ID out of active;
			// fail instead of creating a second successor.
			return ErrSessionNotActive
		}
		return nil
	})
	if err != nil {
		// Callback errors are domain sentinels or raw driver errors;
		// contract.WithTx adds its own begin/commit/rollback wraps.
		// markStorage classifies all of them precisely (ADR-0026 D2).
		return Session{}, "", markStorage("rotate session", err)
	}
	return newSession, newRawID, nil
}

// Revoke marks one session revoked with reason. It is idempotent for
// sessions that already reached a terminal state (revoked, rotated,
// expired): terminal states are never resurrected or rewritten. It reports
// whether this call actually transitioned a row, so callers can emit audit
// events only on real state changes (round-2 F12). An unknown ID returns
// ErrSessionNotFound.
func (s *SessionStore) Revoke(ctx context.Context, rawID string, reason RevocationReason) (bool, error) {
	now := s.now()
	idHash := hashToken(rawID)
	var state string
	err := s.db.QueryRowContext(ctx, s.backend.Rebind("SELECT state FROM sessions WHERE id_hash = ?"), idHash).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrSessionNotFound
	}
	if err != nil {
		return false, storageError("read session for revoke", err)
	}
	if SessionState(state) != StateActive {
		return false, nil
	}
	update := s.backend.Rebind("UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE id_hash = ? AND state = ?")
	result, err := s.db.ExecContext(ctx, update, string(StateRevoked), string(reason), formatTimestamp(now), idHash, string(StateActive))
	if err != nil {
		return false, storageError("revoke session", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, storageError("revoke session rows affected", err)
	}
	// affected == 0 means a concurrent transition won the race; this call
	// changed nothing.
	return affected == 1, nil
}

// RevokeFamily revokes every active session in the family that rawID
// belongs to, whatever state the presented ID itself is in. It reports
// whether any row was actually revoked. An unknown ID returns
// ErrSessionNotFound.
func (s *SessionStore) RevokeFamily(ctx context.Context, rawID string, reason RevocationReason) (bool, error) {
	var familyID string
	err := s.db.QueryRowContext(ctx, s.backend.Rebind("SELECT family_id FROM sessions WHERE id_hash = ?"), hashToken(rawID)).Scan(&familyID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrSessionNotFound
	}
	if err != nil {
		return false, storageError("read session family", err)
	}
	return s.revokeFamilyByID(ctx, familyID, reason, s.now())
}

// RevokeAllForUser revokes every active session belonging to userID, for
// example when the user is disabled or the password changes.
func (s *SessionStore) RevokeAllForUser(ctx context.Context, userID string, reason RevocationReason) error {
	now := s.now()
	update := s.backend.Rebind("UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE user_id = ? AND state = ?")
	if _, err := s.db.ExecContext(ctx, update, string(StateRevoked), string(reason), formatTimestamp(now), userID, string(StateActive)); err != nil {
		return storageError("revoke user sessions", err)
	}
	return nil
}

// revokeFamilyByID marks every active session in familyID revoked and
// reports whether any row changed.
func (s *SessionStore) revokeFamilyByID(ctx context.Context, familyID string, reason RevocationReason, now time.Time) (bool, error) {
	update := s.backend.Rebind("UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE family_id = ? AND state = ?")
	result, err := s.db.ExecContext(ctx, update, string(StateRevoked), string(reason), formatTimestamp(now), familyID, string(StateActive))
	if err != nil {
		return false, storageError("revoke session family", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, storageError("revoke session family rows affected", err)
	}
	return affected > 0, nil
}

// markExpired moves an active session to the expired terminal state.
func (s *SessionStore) markExpired(ctx context.Context, idHash string, now time.Time) error {
	update := s.backend.Rebind("UPDATE sessions SET state = ? WHERE id_hash = ? AND state = ?")
	if _, err := s.db.ExecContext(ctx, update, string(StateExpired), idHash, string(StateActive)); err != nil {
		return storageError("mark session expired", err)
	}
	return nil
}

// IssueCSRFToken creates a fresh session-bound CSRF token for the session
// identified by rawSessionID, replacing any previous token for that session
// (rotation). It returns the raw token — shown once, only its hash is
// stored — and its expiry. The session must exist and be active.
func (s *SessionStore) IssueCSRFToken(ctx context.Context, rawSessionID string) (string, time.Time, error) {
	now := s.now()
	idHash := hashToken(rawSessionID)
	var state string
	err := s.db.QueryRowContext(ctx, s.backend.Rebind("SELECT state FROM sessions WHERE id_hash = ?"), idHash).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrSessionNotFound
	}
	if err != nil {
		return "", time.Time{}, storageError("read session for csrf issue", err)
	}
	if SessionState(state) != StateActive {
		return "", time.Time{}, ErrSessionNotActive
	}
	token, err := s.newToken()
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.Add(s.cfg.CSRFTokenTTL)
	upsert := s.backend.Rebind(`INSERT INTO session_csrf_tokens (session_id_hash, token_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (session_id_hash) DO UPDATE SET token_hash = excluded.token_hash, created_at = excluded.created_at, expires_at = excluded.expires_at`)
	if _, err := s.db.ExecContext(ctx, upsert, idHash, hashToken(token), formatTimestamp(now), formatTimestamp(expiresAt)); err != nil {
		return "", time.Time{}, storageError("store csrf token", err)
	}
	return token, expiresAt, nil
}

// ValidateCSRFToken checks a raw CSRF token against the session-bound hash
// in constant time. A session with no issued token, a token issued for a
// different session, and a mismatched token all return ErrCSRFInvalid; an
// expired token returns ErrCSRFExpired.
func (s *SessionStore) ValidateCSRFToken(ctx context.Context, rawSessionID, token string) error {
	now := s.now()
	var (
		tokenHash string
		expiresAt string
	)
	err := s.db.QueryRowContext(ctx, s.backend.Rebind(
		"SELECT token_hash, expires_at FROM session_csrf_tokens WHERE session_id_hash = ?"), hashToken(rawSessionID)).Scan(&tokenHash, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCSRFInvalid
	}
	if err != nil {
		return storageError("read csrf token", err)
	}
	expires, err := parseTimestamp(expiresAt)
	if err != nil {
		return storageError("parse csrf expires_at", err)
	}
	if !now.Before(expires) {
		return ErrCSRFExpired
	}
	presented := hashToken(token)
	if subtle.ConstantTimeCompare([]byte(presented), []byte(tokenHash)) != 1 {
		return ErrCSRFInvalid
	}
	return nil
}

// load reads one session row joined with the user's disabled flag.
func (s *SessionStore) load(ctx context.Context, idHash string) (Session, bool, error) {
	row := s.db.QueryRowContext(ctx, s.backend.Rebind(s.sessionSelect()+" WHERE s.id_hash = ?"), idHash)
	return scanSession(row)
}

// loadTx reads one session row inside a transaction. On PostgreSQL the row
// is locked FOR UPDATE so two concurrent rotations cannot both succeed;
// SQLite serializes writers at the database level and does not support the
// clause, so the backend-specific SQL is added only where it exists.
func (s *SessionStore) loadTx(ctx context.Context, tx *sql.Tx, idHash string, forUpdate bool) (Session, bool, error) {
	query := s.sessionSelect() + " WHERE s.id_hash = ?"
	if forUpdate && s.backend == contract.BackendPostgreSQL {
		query += " FOR UPDATE OF s"
	}
	row := tx.QueryRowContext(ctx, s.backend.Rebind(query), idHash)
	return scanSession(row)
}

// sessionSelect is the shared session+user query. The placeholder is
// appended by the caller before Rebind.
func (s *SessionStore) sessionSelect() string {
	return `SELECT s.id_hash, s.user_id, s.family_id, s.state, s.created_at, s.last_seen_at,
		s.idle_expires_at, s.absolute_expires_at, s.rotated_to_hash, s.revocation_reason, s.revoked_at,
		u.disabled
		FROM sessions s JOIN users u ON u.id = s.user_id`
}

// scanSession reads one row produced by sessionSelect.
func scanSession(row *sql.Row) (Session, bool, error) {
	var (
		session           Session
		state             string
		createdAt         string
		lastSeenAt        string
		idleExpiresAt     string
		absoluteExpiresAt string
		rotatedToHash     sql.NullString
		revocationReason  sql.NullString
		revokedAt         sql.NullString
		disabledRaw       any
	)
	err := row.Scan(&session.IDHash, &session.UserID, &session.FamilyID, &state,
		&createdAt, &lastSeenAt, &idleExpiresAt, &absoluteExpiresAt,
		&rotatedToHash, &revocationReason, &revokedAt, &disabledRaw)
	if err != nil {
		return Session{}, false, err
	}
	disabled, err := scanBool(disabledRaw)
	if err != nil {
		return Session{}, false, err
	}
	if session.CreatedAt, err = parseTimestamp(createdAt); err != nil {
		return Session{}, false, fmt.Errorf("identity: parse session created_at: %w", err)
	}
	if session.LastSeenAt, err = parseTimestamp(lastSeenAt); err != nil {
		return Session{}, false, fmt.Errorf("identity: parse session last_seen_at: %w", err)
	}
	if session.IdleExpiresAt, err = parseTimestamp(idleExpiresAt); err != nil {
		return Session{}, false, fmt.Errorf("identity: parse session idle_expires_at: %w", err)
	}
	if session.AbsoluteExpiresAt, err = parseTimestamp(absoluteExpiresAt); err != nil {
		return Session{}, false, fmt.Errorf("identity: parse session absolute_expires_at: %w", err)
	}
	session.State = SessionState(state)
	session.RotatedToHash = rotatedToHash.String
	session.RevocationReason = RevocationReason(revocationReason.String)
	if revokedAt.Valid {
		parsed, err := parseTimestamp(revokedAt.String)
		if err != nil {
			return Session{}, false, fmt.Errorf("identity: parse session revoked_at: %w", err)
		}
		session.RevokedAt = &parsed
	}
	return session, disabled, nil
}
