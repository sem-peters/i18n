package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file implements the P7-008 authorized account recovery and session
// administration service. It is deliberately distinct from the offline
// bootstrap flow (BootstrapService, P1-005): an AUTHORIZED administrator
// (authorization is enforced by the caller through the authorization engine;
// this service makes no authorization decision, exactly like
// BootstrapService) recovers any user account and administers sessions,
// while the offline flow bootstraps the initial instance administrator and
// rotates ITS recovery credential.
//
// Every mutating method commits its identity changes and the minimal durable
// audit append in ONE database transaction before success is returned; a
// failure rolls back every state change (ADR-0019 section 3). Public
// mutations mount this service behind the shared API-008 ULID idempotency
// primitive (replay, payload-mismatch 409, expiry 410); replays return only
// non-secret metadata — the raw recovery credential is returned exactly once
// and never re-derived on replay (secret-replay redaction).

// AdminSessionInfo is one session's non-secret administrative metadata. The
// session is identified by a PREFIX of its id_hash — enough to distinguish
// sessions in list and revoke requests without exposing the full hash,
// which is a credential-derived value (ADR-0018 section 6).
type AdminSessionInfo struct {
	IDHashPrefix      string
	State             SessionState
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	RevocationReason  string
	RevokedAt         *time.Time
}

// adminSessionIDHashPrefixBytes is the number of hex characters of the
// session id_hash exposed through AdminSessionInfo.
const adminSessionIDHashPrefixBytes = 16

// AccountRecoveryCredential is the outcome of issuing a one-time account
// recovery credential. The raw credential is returned exactly once; only its
// keyed hash is persisted.
type AccountRecoveryCredential struct {
	User               User
	RecoveryCredential string // raw "bs1_..." credential, shown once
	RecoveryExpiresAt  time.Time
}

// AccountAdminService implements authorized account recovery and session
// administration (P7-008, SEC-001, SEC-002, OPS-004).
type AccountAdminService struct {
	db       DB
	backend  contract.Backend
	users    *UserStore
	audit    TxAuditAppender
	credKey  []byte // HMAC key for recovery credential hashes (shared with the bootstrap flow)
	now      func() time.Time
	newID    func() (string, error)
	newToken func() (string, error)
}

// AccountAdminServiceOption customizes an AccountAdminService.
type AccountAdminServiceOption func(*AccountAdminService)

// WithAccountAdminClock overrides the time source (tests).
func WithAccountAdminClock(now func() time.Time) AccountAdminServiceOption {
	return func(s *AccountAdminService) { s.now = now }
}

// WithAccountAdminIDGenerator overrides the ID generator (tests).
func WithAccountAdminIDGenerator(newID func() (string, error)) AccountAdminServiceOption {
	return func(s *AccountAdminService) { s.newID = newID }
}

// WithAccountAdminTokenGenerator overrides the recovery credential generator
// (tests).
func WithAccountAdminTokenGenerator(newToken func() (string, error)) AccountAdminServiceOption {
	return func(s *AccountAdminService) { s.newToken = newToken }
}

// NewAccountAdminService builds the account administration service over db
// for backend. credKey is the durable HMAC key for recovery credential
// hashes — the SAME key and hash scheme as the offline bootstrap flow, so a
// credential issued here is consumable through
// BootstrapService.ConsumeRecoveryCredential (which revokes the user's
// sessions, rotates the recovery state, and audits atomically). audit is the
// durable append port and is required.
func NewAccountAdminService(
	db DB,
	backend contract.Backend,
	users *UserStore,
	audit TxAuditAppender,
	credKey []byte,
	options ...AccountAdminServiceOption,
) (*AccountAdminService, error) {
	if audit == nil {
		return nil, fmt.Errorf("identity: account admin service requires a durable audit appender")
	}
	if len(credKey) < bootstrapCredentialKeyBytes {
		return nil, fmt.Errorf("identity: recovery credential key must be at least %d bytes", bootstrapCredentialKeyBytes)
	}
	if users == nil {
		return nil, fmt.Errorf("identity: account admin service requires a user store")
	}
	s := &AccountAdminService{
		db:       db,
		backend:  backend,
		users:    users,
		audit:    audit,
		credKey:  append([]byte(nil), credKey...),
		now:      realClock,
		newToken: newRandomToken,
	}
	s.newID = func() (string, error) { return newULID(s.now()) }
	for _, option := range options {
		option(s)
	}
	return s, nil
}

// hashCredential derives the keyed hash of a recovery credential token,
// byte-identical to BootstrapService.hashCredential so issued credentials
// are consumable through the existing recovery flow.
func (s *AccountAdminService) hashCredential(raw string) string {
	mac := hmac.New(sha256.New, s.credKey)
	mac.Write([]byte("i18n/bootstrap-credential-v1\x00"))
	mac.Write([]byte(raw))
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}

// ListUserSessions returns the non-secret administrative metadata of every
// session belonging to userID, oldest first. Raw session IDs and full id
// hashes are never returned.
func (s *AccountAdminService) ListUserSessions(ctx context.Context, userID string) ([]AdminSessionInfo, error) {
	rows, err := s.db.QueryContext(ctx, s.backend.Rebind(
		`SELECT id_hash, state, created_at, last_seen_at, idle_expires_at, absolute_expires_at, revocation_reason, revoked_at
		 FROM sessions WHERE user_id = ? ORDER BY created_at ASC`), userID)
	if err != nil {
		return nil, storageError("list user sessions", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AdminSessionInfo
	for rows.Next() {
		var (
			info                                 AdminSessionInfo
			idHash, state, createdAt, lastSeenAt string
			idleExpiresAt, absoluteExpiresAt     string
			revocationReason, revokedAt          sql.NullString
		)
		if err := rows.Scan(&idHash, &state, &createdAt, &lastSeenAt, &idleExpiresAt, &absoluteExpiresAt, &revocationReason, &revokedAt); err != nil {
			return nil, storageError("scan user session", err)
		}
		info.IDHashPrefix = idHash
		if len(idHash) > adminSessionIDHashPrefixBytes {
			info.IDHashPrefix = idHash[:adminSessionIDHashPrefixBytes]
		}
		info.State = SessionState(state)
		if info.CreatedAt, err = parseTimestamp(createdAt); err != nil {
			return nil, fmt.Errorf("identity: parse session created_at: %w", err)
		}
		if info.LastSeenAt, err = parseTimestamp(lastSeenAt); err != nil {
			return nil, fmt.Errorf("identity: parse session last_seen_at: %w", err)
		}
		if info.IdleExpiresAt, err = parseTimestamp(idleExpiresAt); err != nil {
			return nil, fmt.Errorf("identity: parse session idle_expires_at: %w", err)
		}
		if info.AbsoluteExpiresAt, err = parseTimestamp(absoluteExpiresAt); err != nil {
			return nil, fmt.Errorf("identity: parse session absolute_expires_at: %w", err)
		}
		if revocationReason.Valid {
			info.RevocationReason = revocationReason.String
		}
		if revokedAt.Valid {
			parsed, err := parseTimestamp(revokedAt.String)
			if err != nil {
				return nil, fmt.Errorf("identity: parse session revoked_at: %w", err)
			}
			info.RevokedAt = &parsed
		}
		out = append(out, info)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("iterate user sessions", err)
	}
	return out, nil
}

// RevokeAllUserSessions revokes every active session of targetUserID and
// appends the identity.session.admin_revoked audit event in the same
// transaction (P7-008: authorized recovery revokes relevant sessions and
// tokens, and actions are audited). It returns the number of sessions
// revoked. The caller has already authorized the actor through the
// authorization engine; actorUserID is recorded as the audit actor.
func (s *AccountAdminService) RevokeAllUserSessions(ctx context.Context, actorUserID, targetUserID string, reason RevocationReason) (int64, error) {
	if actorUserID == "" {
		return 0, fmt.Errorf("identity: actor user id is required")
	}
	if _, err := s.users.ByID(ctx, targetUserID); err != nil {
		return 0, err
	}
	now := s.now()
	var revoked int64
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		update := s.backend.Rebind(
			"UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE user_id = ? AND state = ?")
		result, err := tx.ExecContext(txCtx, update,
			string(StateRevoked), string(reason), formatTimestamp(now), targetUserID, string(StateActive))
		if err != nil {
			return storageError("revoke user sessions", err)
		}
		revoked, err = result.RowsAffected()
		if err != nil {
			return storageError("revoke user sessions count", err)
		}
		if err := s.audit.AppendAuditTx(txCtx, tx, AuditEvent{
			Action:      ActionSessionAdminRevoked,
			ActorUserID: actorUserID,
			Metadata: map[string]string{
				"target_user_id": targetUserID,
				"reason":         string(reason),
				"revoked_count":  fmt.Sprintf("%d", revoked),
			},
		}); err != nil {
			return fmt.Errorf("identity: append session admin revocation audit event: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}

// IssueAccountRecoveryCredential issues a one-time recovery credential for
// targetUserID on behalf of an authorized administrator (P7-008). Unlike the
// offline bootstrap flow's IssueRecoveryCredential — which rotates the
// instance administrator's OWN credential — this path recovers ANY user
// account; the caller has already authorized the actor. Every previously
// issued credential for the user moves to rotated (older credentials cannot
// be reused), the new credential's keyed hash is persisted, and the
// identity.recovery.credential_issued audit event appends — all in one
// transaction. The raw credential is returned exactly once.
func (s *AccountAdminService) IssueAccountRecoveryCredential(ctx context.Context, actorUserID, targetUserID string) (AccountRecoveryCredential, error) {
	if actorUserID == "" {
		return AccountRecoveryCredential{}, fmt.Errorf("identity: actor user id is required")
	}
	user, err := s.users.ByID(ctx, targetUserID)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	now := s.now()
	credentialID, err := s.newID()
	if err != nil {
		return AccountRecoveryCredential{}, fmt.Errorf("identity: generate credential id: %w", err)
	}
	rawToken, err := s.newToken()
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	credentialHash := s.hashCredential(rawToken)
	expiresAt := now.Add(BootstrapCredentialTTL)

	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		// Replacement moves every issued credential to rotated, so only the
		// newest credential can be consumed (one-time semantics).
		rotate := s.backend.Rebind(
			"UPDATE bootstrap_credentials SET state = ? WHERE user_id = ? AND state = ?")
		if _, err := tx.ExecContext(txCtx, rotate, string(BootstrapStateRotated), targetUserID, string(BootstrapStateIssued)); err != nil {
			return storageError("rotate issued recovery credentials", err)
		}
		insert := s.backend.Rebind(`INSERT INTO bootstrap_credentials
			(id, user_id, credential_hash, state, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(txCtx, insert, credentialID, targetUserID, credentialHash,
			string(BootstrapStateIssued), formatTimestamp(now), formatTimestamp(expiresAt)); err != nil {
			return storageError("insert recovery credential", err)
		}
		if err := s.audit.AppendAuditTx(txCtx, tx, AuditEvent{
			Action:      ActionRecoveryCredentialIssued,
			ActorUserID: actorUserID,
			Metadata:    map[string]string{"target_user_id": targetUserID},
		}); err != nil {
			return fmt.Errorf("identity: append recovery credential issued audit event: %w", err)
		}
		return nil
	})
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	return AccountRecoveryCredential{
		User:               user,
		RecoveryCredential: BootstrapCredentialPrefix + rawToken,
		RecoveryExpiresAt:  expiresAt,
	}, nil
}
