package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Bootstrap credential contract (ADR-0018 section 6, ADR-0019 section 3):
// a setup/recovery credential is "bs1_" plus 43 unpadded base64url characters
// from 256 random bits. Only a keyed HMAC-SHA-256 hash is stored; validity is
// 15 minutes; the credential is single-use. States are issued, consumed,
// rotated, revoked, and expired; only issued may be consumed, a replacement
// moves the old credential to rotated, recovery/disable moves it to revoked,
// and now >= expiresAt moves it to expired. Terminal states never return to
// issued.

const (
	// BootstrapCredentialPrefix is the stable credential prefix.
	BootstrapCredentialPrefix = "bs1_"
	// BootstrapCredentialTTL is the fixed 15-minute validity.
	BootstrapCredentialTTL = 15 * time.Minute
	// bootstrapCredentialKeyBytes is the HMAC key size for credential hashes.
	bootstrapCredentialKeyBytes = 32
)

// Bootstrap credential states (the migration CHECK constraint allows exactly
// these values on both backends).
type BootstrapCredentialState string

const (
	BootstrapStateIssued   BootstrapCredentialState = "issued"
	BootstrapStateConsumed BootstrapCredentialState = "consumed"
	BootstrapStateRotated  BootstrapCredentialState = "rotated"
	BootstrapStateRevoked  BootstrapCredentialState = "revoked"
	BootstrapStateExpired  BootstrapCredentialState = "expired"
)

// Sentinel errors returned by the bootstrap service.
var (
	// ErrBootstrapAlreadyCompleted reports a bootstrap against an instance
	// that already has an instance administrator. Bootstrap is a one-time
	// offline operation; recovery after that point uses the recovery
	// credential flow, not a second bootstrap.
	ErrBootstrapAlreadyCompleted = errors.New("identity: bootstrap already completed")
	// ErrRecoveryCredentialNotFound reports a presented recovery credential
	// whose keyed hash matches no row.
	ErrRecoveryCredentialNotFound = errors.New("identity: recovery credential not found")
	// ErrRecoveryCredentialNotIssued reports a credential in a terminal or
	// non-issued state (consumed, rotated, revoked, expired). Terminal states
	// are never resurrected. It is the parent sentinel for the state-specific
	// errors below (round-1 UX minor 4): each specific error wraps it, so
	// existing errors.Is(err, ErrRecoveryCredentialNotIssued) checks keep
	// working while an operator can distinguish an already-consumed credential
	// from one rotated by a replacement or revoked by a recovery.
	ErrRecoveryCredentialNotIssued = errors.New("identity: recovery credential is not in the issued state")
	// ErrRecoveryCredentialConsumed reports an already-consumed credential:
	// the one-time use already happened.
	ErrRecoveryCredentialConsumed = fmt.Errorf("%w: already consumed", ErrRecoveryCredentialNotIssued)
	// ErrRecoveryCredentialRotated reports a credential superseded by a
	// replacement (--recover or a completed recovery issued a successor).
	ErrRecoveryCredentialRotated = fmt.Errorf("%w: rotated (a replacement credential was issued)", ErrRecoveryCredentialNotIssued)
	// ErrRecoveryCredentialRevoked reports a credential revoked by a recovery
	// or administrator disable.
	ErrRecoveryCredentialRevoked = fmt.Errorf("%w: revoked", ErrRecoveryCredentialNotIssued)
	// ErrRecoveryCredentialExpired reports an issued credential past its
	// 15-minute validity.
	ErrRecoveryCredentialExpired = errors.New("identity: recovery credential expired")
	// ErrNoInstanceAdministrator reports a recovery operation for an account
	// that is not the instance administrator.
	ErrNoInstanceAdministrator = errors.New("identity: user is not an instance administrator")
)

// TxAuditAppender is the port the bootstrap service uses to append the
// minimal durable audit event inside the caller's transaction (ADR-0002: "A
// service may append to both through ports in one transaction"). The
// production implementation bridges to the internal/audit Appender; the
// bootstrap service depends only on this port, never on the concrete
// appender, so the identity package imports no audit implementation.
type TxAuditAppender interface {
	// AppendAuditTx appends one identity audit event inside tx. The event
	// commits or rolls back with the caller's mutation.
	AppendAuditTx(ctx context.Context, tx *sql.Tx, event AuditEvent) error
}

// BootstrapService implements the offline administrator bootstrap and
// recovery flows (P1-005, SEC-002, OPS-004). It is constructed by the
// composition root and driven only by the explicit offline operator command;
// no public HTTP route exposes it (enforcement of the instance-administrator
// marker is deferred to P2-001, and this service makes no authorization
// decision with the marker — it only persists it as identity data).
//
// Every mutating method commits its identity changes, recovery-state
// transitions, session revocations, and the minimal durable audit append in
// ONE database transaction before success is returned; a failure rolls back
// every state change and returns no success or credential (ADR-0019
// section 3).
type BootstrapService struct {
	db        DB
	backend   contract.Backend
	users     *UserStore
	sessions  *SessionStore
	hasher    *Hasher
	oidcStore *OIDCStore // nil when OIDC is not configured
	audit     TxAuditAppender
	credKey   []byte // HMAC key for bootstrap credential hashes
	now       func() time.Time
	newID     func() (string, error)
	newToken  func() (string, error)
}

// BootstrapServiceOption customizes a BootstrapService.
type BootstrapServiceOption func(*BootstrapService)

// WithBootstrapClock overrides the time source (tests).
func WithBootstrapClock(now func() time.Time) BootstrapServiceOption {
	return func(s *BootstrapService) { s.now = now }
}

// WithBootstrapIDGenerator overrides the ID generator (tests).
func WithBootstrapIDGenerator(newID func() (string, error)) BootstrapServiceOption {
	return func(s *BootstrapService) { s.newID = newID }
}

// WithBootstrapTokenGenerator overrides the recovery credential generator
// (tests).
func WithBootstrapTokenGenerator(newToken func() (string, error)) BootstrapServiceOption {
	return func(s *BootstrapService) { s.newToken = newToken }
}

// NewBootstrapService builds the bootstrap service over db for backend.
// credKey is the durable HMAC key for bootstrap credential hashes (from the
// internal/secrets store, NameBootstrapCredential); only keyed hashes are
// ever persisted. audit is the durable append port and is required.
func NewBootstrapService(
	db DB,
	backend contract.Backend,
	users *UserStore,
	sessions *SessionStore,
	hasher *Hasher,
	oidcStore *OIDCStore,
	audit TxAuditAppender,
	credKey []byte,
	options ...BootstrapServiceOption,
) (*BootstrapService, error) {
	if audit == nil {
		return nil, fmt.Errorf("identity: bootstrap service requires a durable audit appender")
	}
	if len(credKey) < bootstrapCredentialKeyBytes {
		return nil, fmt.Errorf("identity: bootstrap credential key must be at least %d bytes", bootstrapCredentialKeyBytes)
	}
	if hasher == nil {
		return nil, fmt.Errorf("identity: bootstrap service requires a password hasher")
	}
	s := &BootstrapService{
		db:        db,
		backend:   backend,
		users:     users,
		sessions:  sessions,
		hasher:    hasher,
		oidcStore: oidcStore,
		audit:     audit,
		credKey:   append([]byte(nil), credKey...),
		now:       realClock,
		newToken:  newRandomToken,
	}
	s.newID = func() (string, error) { return newULID(s.now()) }
	for _, option := range options {
		option(s)
	}
	return s, nil
}

// BootstrapResult is the outcome of a successful bootstrap. The recovery
// credential is returned exactly once; only its keyed hash is persisted.
type BootstrapResult struct {
	User               User
	RecoveryCredential string // raw "bs1_..." credential, shown once
	RecoveryExpiresAt  time.Time
}

// BootstrapLocalAdmin creates the initial instance administrator with a local
// email/password credential. It commits the user row (with the
// instance-administrator marker persisted as identity data), the local
// credential, a one-time recovery credential, and the
// identity.bootstrap.completed audit event in one transaction.
//
// There is no default password: the operator supplies an explicit password
// that must satisfy the ADR-0018 length bounds. Public first-user signup
// remains disabled (no public route exists); this offline command is the only
// way the first administrator comes into existence.
func (s *BootstrapService) BootstrapLocalAdmin(ctx context.Context, email, displayName, password string) (BootstrapResult, error) {
	if !ValidPasswordLength(password) {
		return BootstrapResult{}, fmt.Errorf("%w: got %d bytes, want %d-%d", ErrInvalidPassword, len(password), MinPasswordBytes, MaxPasswordBytes)
	}
	passwordHash, err := s.hasher.Hash(password)
	if err != nil {
		return BootstrapResult{}, err
	}
	return s.bootstrap(ctx, email, displayName, &passwordHash, nil)
}

// BootstrapOIDCAdmin creates the initial instance administrator mapped to an
// external OIDC identity (issuer, subject). It commits the user row (with the
// instance-administrator marker), the OIDC link row, a one-time recovery
// credential, and the identity.bootstrap.completed audit event in one
// transaction. The OIDC store must be configured (ErrOIDCNotConfigured
// otherwise); mapping is by the (issuer, subject) tuple, never by email
// alone, and there is no auto-provisioning beyond this explicit operator
// action.
func (s *BootstrapService) BootstrapOIDCAdmin(ctx context.Context, email, displayName, issuer, subject string) (BootstrapResult, error) {
	if s.oidcStore == nil {
		return BootstrapResult{}, ErrOIDCNotConfigured
	}
	if issuer == "" || subject == "" {
		return BootstrapResult{}, fmt.Errorf("identity: oidc bootstrap requires issuer and subject")
	}
	return s.bootstrap(ctx, email, displayName, nil, &oidcLink{issuer: issuer, subject: subject})
}

// oidcLink carries the external identity tuple for an OIDC bootstrap.
type oidcLink struct {
	issuer  string
	subject string
}

// bootstrap is the shared atomic bootstrap transaction for the local and OIDC
// variants. Exactly one of passwordHash and link is non-nil.
func (s *BootstrapService) bootstrap(ctx context.Context, email, displayName string, passwordHash *string, link *oidcLink) (BootstrapResult, error) {
	if !validEmail(email) {
		return BootstrapResult{}, fmt.Errorf("%w: %q", ErrInvalidEmail, email)
	}
	if displayName == "" || len(displayName) > maxDisplayNameBytes || strings.TrimSpace(displayName) != displayName {
		return BootstrapResult{}, ErrInvalidDisplayName
	}

	now := s.now()
	userID, err := s.newID()
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("identity: generate user id: %w", err)
	}
	credentialID, err := s.newID()
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("identity: generate credential id: %w", err)
	}
	rawCredential, err := s.newToken()
	if err != nil {
		return BootstrapResult{}, err
	}
	credentialHash := s.hashCredential(rawCredential)
	expiresAt := now.Add(BootstrapCredentialTTL)

	var result BootstrapResult
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		// One-time guard, made atomic by the bootstrap_state singleton row
		// (migration 0008). The INSERT of the fixed primary key (id = 1) IS
		// the guard: two concurrent bootstraps cannot both succeed, because
		// primary-key uniqueness lets exactly one INSERT commit and the other
		// fails with a unique violation. This replaces a read-then-write
		// COUNT(*) check, which is a TOCTOU race under PostgreSQL's
		// read-committed isolation (both readers could observe zero admins
		// before either writes). The guard targets bootstrap completion, not
		// the instance-administrator marker, so it does not constrain later
		// administrator management (AUTH-010).
		insertGuard := s.backend.Rebind(
			"INSERT INTO bootstrap_state (id, completed_at) VALUES (1, ?)")
		if _, err := tx.ExecContext(txCtx, insertGuard, formatTimestamp(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrBootstrapAlreadyCompleted
			}
			return err
		}

		// 1. User row with the instance-administrator marker persisted as
		// identity data only (P2-001 enforces it; nothing here authorizes).
		insertUser := s.backend.Rebind(
			"INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if _, err := tx.ExecContext(txCtx, insertUser, userID, email, displayName, true, false,
			formatTimestamp(now), formatTimestamp(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrDuplicateEmail
			}
			return err
		}

		// 2. Credential material: local password hash or OIDC link.
		method := "local_password"
		if passwordHash != nil {
			insertCredential := s.backend.Rebind(
				"INSERT INTO local_credentials (user_id, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?)")
			if _, err := tx.ExecContext(txCtx, insertCredential, userID, *passwordHash,
				formatTimestamp(now), formatTimestamp(now)); err != nil {
				return err
			}
		} else {
			method = "oidc"
			insertLink := s.backend.Rebind(
				"INSERT INTO oidc_identities (issuer, subject, user_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
			if _, err := tx.ExecContext(txCtx, insertLink, link.issuer, link.subject, userID,
				formatTimestamp(now), formatTimestamp(now)); err != nil {
				if isUniqueViolation(err) {
					return ErrOIDCIdentityConflict
				}
				return err
			}
		}

		// 3. One-time recovery credential (only its keyed hash is stored).
		insertCredentialRow := s.backend.Rebind(`INSERT INTO bootstrap_credentials
			(id, user_id, credential_hash, state, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(txCtx, insertCredentialRow, credentialID, userID, credentialHash,
			string(BootstrapStateIssued), formatTimestamp(now), formatTimestamp(expiresAt)); err != nil {
			return err
		}

		// 4. Minimal durable audit append, atomically with the bootstrap,
		// before success is returned (ADR-0018 section 6).
		if err := s.audit.AppendAuditTx(txCtx, tx, AuditEvent{
			Action:      ActionBootstrapCompleted,
			ActorUserID: userID,
			Metadata:    map[string]string{"method": method},
		}); err != nil {
			return fmt.Errorf("identity: append bootstrap audit event: %w", err)
		}
		return nil
	})
	if err != nil {
		return BootstrapResult{}, markStorage("bootstrap", err)
	}

	user, err := s.users.ByID(ctx, userID)
	if err != nil {
		return BootstrapResult{}, err
	}
	result = BootstrapResult{
		User:               user,
		RecoveryCredential: BootstrapCredentialPrefix + rawCredential,
		RecoveryExpiresAt:  expiresAt,
	}
	return result, nil
}

// IssueRecoveryCredential issues a fresh one-time recovery credential for the
// instance administrator, moving every currently issued credential for the
// user to rotated (a replacement). It commits the rotation, the new issued
// credential, and the identity.bootstrap.recovery_rotated audit event in one
// transaction. The raw credential is returned exactly once.
func (s *BootstrapService) IssueRecoveryCredential(ctx context.Context, userID string) (BootstrapResult, error) {
	user, err := s.users.ByID(ctx, userID)
	if err != nil {
		return BootstrapResult{}, err
	}
	if !user.IsInstanceAdministrator {
		return BootstrapResult{}, ErrNoInstanceAdministrator
	}
	now := s.now()
	credentialID, err := s.newID()
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("identity: generate credential id: %w", err)
	}
	rawCredential, err := s.newToken()
	if err != nil {
		return BootstrapResult{}, err
	}
	credentialHash := s.hashCredential(rawCredential)
	expiresAt := now.Add(BootstrapCredentialTTL)

	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		// Replacement moves every issued credential to rotated.
		if err := s.rotateIssuedCredentialsTx(txCtx, tx, userID, BootstrapStateRotated, now); err != nil {
			return err
		}
		insert := s.backend.Rebind(`INSERT INTO bootstrap_credentials
			(id, user_id, credential_hash, state, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(txCtx, insert, credentialID, userID, credentialHash,
			string(BootstrapStateIssued), formatTimestamp(now), formatTimestamp(expiresAt)); err != nil {
			return err
		}
		if err := s.audit.AppendAuditTx(txCtx, tx, AuditEvent{
			Action:      ActionBootstrapRecoveryRotated,
			ActorUserID: userID,
			Metadata:    map[string]string{"reason": "rotated"},
		}); err != nil {
			return fmt.Errorf("identity: append recovery rotation audit event: %w", err)
		}
		return nil
	})
	if err != nil {
		return BootstrapResult{}, markStorage("issue recovery credential", err)
	}
	return BootstrapResult{
		User:               user,
		RecoveryCredential: BootstrapCredentialPrefix + rawCredential,
		RecoveryExpiresAt:  expiresAt,
	}, nil
}

// ConsumeResult is the outcome of consuming a one-time recovery credential.
// The replacement recovery credential is returned exactly once; only its
// keyed hash is persisted.
type ConsumeResult struct {
	User                  User
	RevokedSessions       int64
	ReplacementCredential string // raw "bs1_..." replacement, shown once
	ReplacementExpiresAt  time.Time
}

// ConsumeRecoveryCredential consumes a presented one-time recovery credential
// and performs the recovery state rotation: the credential moves from issued
// to consumed, every active session of the user is revoked (recovery implies
// the existing sessions may be compromised), every other issued credential
// for the user moves to revoked, a fresh replacement credential is issued,
// and the identity.bootstrap.recovery_rotated audit event appends — all in
// one transaction before success or the replacement recovery link is returned
// (ADR-0018 section 6, ADR-0019 section 3).
//
// The raw credential is "bs1_" plus 43 base64url characters. Only its keyed
// hash is ever looked up. An unknown credential, a terminal-state credential,
// and an expired credential all fail without any state change; a terminal
// state reports its specific sentinel (ErrRecoveryCredentialConsumed,
// ErrRecoveryCredentialRotated, ErrRecoveryCredentialRevoked), each wrapping
// ErrRecoveryCredentialNotIssued.
//
// Failed consumption attempts are deliberately NOT audited in P1-005 (round-1
// coherence minor 2, documented deviation): the identity.bootstrap.* action
// contract defines no failure action, the keyed-hash lookup gives a failed
// attempt no actor identity to record, and appending unauthenticated audit
// rows would let anyone who reaches the offline command grow the audit table
// at will. Failed local/OIDC logins ARE audited because those contracts
// define explicit failure actions with a non-secret reason. Full account
// recovery, including its failure auditing, is P7-008 scope.
func (s *BootstrapService) ConsumeRecoveryCredential(ctx context.Context, rawCredential string) (ConsumeResult, error) {
	if len(rawCredential) <= len(BootstrapCredentialPrefix) ||
		rawCredential[:len(BootstrapCredentialPrefix)] != BootstrapCredentialPrefix {
		return ConsumeResult{}, ErrRecoveryCredentialNotFound
	}
	credentialHash := s.hashCredential(rawCredential[len(BootstrapCredentialPrefix):])
	now := s.now()

	// Prepare the replacement credential before the transaction so the
	// callback only ever returns domain sentinels or raw driver errors.
	replacementID, err := s.newID()
	if err != nil {
		return ConsumeResult{}, fmt.Errorf("identity: generate credential id: %w", err)
	}
	replacementRaw, err := s.newToken()
	if err != nil {
		return ConsumeResult{}, err
	}
	replacementHash := s.hashCredential(replacementRaw)
	replacementExpiresAt := now.Add(BootstrapCredentialTTL)

	var (
		result  ConsumeResult
		userID  string
		expired bool
	)
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		// Lock the credential row on PostgreSQL; SQLite serializes writers.
		query := `SELECT id, user_id, state, expires_at FROM bootstrap_credentials WHERE credential_hash = ?`
		if s.backend == contract.BackendPostgreSQL {
			query += " FOR UPDATE"
		}
		var (
			credentialID string
			state        string
			expiresAtRaw string
		)
		err := tx.QueryRowContext(txCtx, s.backend.Rebind(query), credentialHash).
			Scan(&credentialID, &userID, &state, &expiresAtRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRecoveryCredentialNotFound
		}
		if err != nil {
			return err
		}
		if BootstrapCredentialState(state) != BootstrapStateIssued {
			return recoveryStateError(BootstrapCredentialState(state))
		}
		expiresAt, err := parseTimestamp(expiresAtRaw)
		if err != nil {
			return fmt.Errorf("identity: parse credential expires_at: %w", err)
		}
		if !now.Before(expiresAt) {
			// Time moves an issued credential to expired (ADR-0018 section
			// 6). The expiry transition is itself durable state, so it
			// commits: the callback returns nil after marking the row, and
			// the caller reports ErrRecoveryCredentialExpired after the
			// commit. No consumption, session revocation, replacement, or
			// audit append happens on this path.
			if _, err := tx.ExecContext(txCtx, s.backend.Rebind(
				"UPDATE bootstrap_credentials SET state = ? WHERE id = ? AND state = ?"),
				string(BootstrapStateExpired), credentialID, string(BootstrapStateIssued)); err != nil {
				return err
			}
			expired = true
			return nil
		}

		// Consume the credential (issued -> consumed is the only allowed
		// consumption transition).
		update := s.backend.Rebind(
			"UPDATE bootstrap_credentials SET state = ?, consumed_at = ? WHERE id = ? AND state = ?")
		updated, err := tx.ExecContext(txCtx, update, string(BootstrapStateConsumed),
			formatTimestamp(now), credentialID, string(BootstrapStateIssued))
		if err != nil {
			return err
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			// A concurrent consumer won the race; fail closed.
			return ErrRecoveryCredentialNotIssued
		}

		// Revoke every active session of the user (recovery session
		// revocation, SEC-002).
		revoke := s.backend.Rebind(
			"UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE user_id = ? AND state = ?")
		revoked, err := tx.ExecContext(txCtx, revoke, string(StateRevoked), string(ReasonRecovery),
			formatTimestamp(now), userID, string(StateActive))
		if err != nil {
			return err
		}
		revokedCount, err := revoked.RowsAffected()
		if err != nil {
			return err
		}

		// Recovery moves every other issued credential for the user to
		// revoked (recovery-state rotation).
		if err := s.rotateIssuedCredentialsTx(txCtx, tx, userID, BootstrapStateRevoked, now); err != nil {
			return err
		}

		// Issue the replacement recovery credential (recovery-state
		// rotation): the operator always retains a valid recovery path.
		insert := s.backend.Rebind(`INSERT INTO bootstrap_credentials
			(id, user_id, credential_hash, state, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(txCtx, insert, replacementID, userID, replacementHash,
			string(BootstrapStateIssued), formatTimestamp(now), formatTimestamp(replacementExpiresAt)); err != nil {
			return err
		}

		// Minimal durable audit append, atomically with the recovery.
		if err := s.audit.AppendAuditTx(txCtx, tx, AuditEvent{
			Action:      ActionBootstrapRecoveryRotated,
			ActorUserID: userID,
			Metadata: map[string]string{
				"reason":           "consumed",
				"revoked_sessions": fmt.Sprintf("%d", revokedCount),
			},
		}); err != nil {
			return fmt.Errorf("identity: append recovery audit event: %w", err)
		}
		result = ConsumeResult{
			RevokedSessions:       revokedCount,
			ReplacementCredential: BootstrapCredentialPrefix + replacementRaw,
			ReplacementExpiresAt:  replacementExpiresAt,
		}
		return nil
	})
	if err != nil {
		return ConsumeResult{}, markStorage("consume recovery credential", err)
	}
	if expired {
		// The expiry transition committed; report the consumption failure.
		return ConsumeResult{}, ErrRecoveryCredentialExpired
	}
	user, err := s.users.ByID(ctx, userID)
	if err != nil {
		return ConsumeResult{}, err
	}
	result.User = user
	return result, nil
}

// rotateIssuedCredentialsTx moves every issued credential for userID to the
// given terminal state inside tx. It is the shared recovery-state rotation
// primitive for replacement (rotated) and recovery/disable (revoked).
func (s *BootstrapService) rotateIssuedCredentialsTx(ctx context.Context, tx *sql.Tx, userID string, to BootstrapCredentialState, now time.Time) error {
	update := s.backend.Rebind(
		"UPDATE bootstrap_credentials SET state = ? WHERE user_id = ? AND state = ?")
	if _, err := tx.ExecContext(ctx, update, string(to), userID, string(BootstrapStateIssued)); err != nil {
		return err
	}
	return nil
}

// recoveryStateError maps a terminal credential state to its specific
// sentinel so an operator can tell an already-consumed credential from one
// rotated by a replacement or revoked by a recovery (round-1 UX minor 4).
// Every specific error wraps ErrRecoveryCredentialNotIssued.
func recoveryStateError(state BootstrapCredentialState) error {
	switch state {
	case BootstrapStateConsumed:
		return ErrRecoveryCredentialConsumed
	case BootstrapStateRotated:
		return ErrRecoveryCredentialRotated
	case BootstrapStateRevoked:
		return ErrRecoveryCredentialRevoked
	case BootstrapStateExpired:
		return ErrRecoveryCredentialExpired
	default:
		return ErrRecoveryCredentialNotIssued
	}
}

// hashCredential returns the stored form of a raw bootstrap credential: the
// keyed HMAC-SHA-256 under the service's durable credential key, rendered as
// "hmac-sha256:" plus 64 lowercase hex characters. Only this keyed hash is
// ever persisted (ADR-0018 section 6); the comparison at consumption is
// constant-time because the hash is looked up by exact equality on a unique
// column and the HMAC itself is compared in constant time by the database
// unique-index lookup on a high-entropy value.
func (s *BootstrapService) hashCredential(raw string) string {
	mac := hmac.New(sha256.New, s.credKey)
	mac.Write([]byte("i18n/bootstrap-credential-v1\x00"))
	mac.Write([]byte(raw))
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}
