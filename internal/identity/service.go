package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Service composes the user directory, session store, password hasher, and
// audit recorder into the identity use cases the HTTP layer and later tasks
// consume. The zero value is not usable; construct one with NewService.
type Service struct {
	users     *UserStore
	sessions  *SessionStore
	hasher    *Hasher
	audit     AuditRecorder
	now       func() time.Time
	oidc      *OIDCClient
	oidcStore *OIDCStore
}

// ServiceOption customizes a Service.
type ServiceOption func(*Service)

// WithServiceClock overrides the time source for the composed stores
// (tests). It must be supplied before the stores are used.
func WithServiceClock(now func() time.Time) ServiceOption {
	return func(s *Service) { s.now = now }
}

// WithAuditRecorder overrides the audit recorder (tests and conformance
// fixtures record; production default drops events until P1-005).
func WithAuditRecorder(recorder AuditRecorder) ServiceOption {
	return func(s *Service) {
		if recorder != nil {
			s.audit = recorder
		}
	}
}

// WithOIDCClient enables the OIDC relying-party flows (P1-004) on the
// service. Nil leaves OIDC disabled: the OIDC routes stay unmounted and the
// OIDC service methods return ErrOIDCNotConfigured. The store is constructed
// inside NewService so it shares the service clock.
func WithOIDCClient(client *OIDCClient) ServiceOption {
	return func(s *Service) { s.oidc = client }
}

// NewService builds the identity service over db for backend. hasher
// verifies local passwords; cfg holds the session lifetimes (zero selects
// DefaultSessionConfig). An invalid session config is rejected here, before
// any listener opens.
func NewService(db DB, backend contract.Backend, hasher *Hasher, cfg SessionConfig, options ...ServiceOption) (*Service, error) {
	if hasher == nil {
		return nil, fmt.Errorf("identity: service requires a password hasher")
	}
	if cfg == (SessionConfig{}) {
		cfg = DefaultSessionConfig()
	}
	cfg = cfg.withDefaults()
	if !cfg.valid() {
		return nil, fmt.Errorf("identity: invalid session config %+v", cfg)
	}
	s := &Service{hasher: hasher, audit: NoopAuditRecorder, now: realClock}
	for _, option := range options {
		option(s)
	}
	s.users = NewUserStore(db, backend, WithUserClock(s.now))
	// The session store emits the rotation-family-reuse revocation event at
	// its detection point (ADR-0026 D4), so it needs the same recorder.
	s.sessions = NewSessionStore(db, backend, cfg, WithSessionClock(s.now), WithSessionAuditRecorder(s.audit))
	// The OIDC store shares the service clock so flow-state expiry is
	// deterministic under the injected manual clock (tests).
	if s.oidc != nil {
		s.oidcStore = NewOIDCStore(db, backend, WithOIDCStoreClock(s.now))
	}
	return s, nil
}

// Users returns the user directory.
func (s *Service) Users() *UserStore { return s.users }

// Sessions returns the session store.
func (s *Service) Sessions() *SessionStore { return s.sessions }

// Hasher returns the password hasher.
func (s *Service) Hasher() *Hasher { return s.hasher }

// OIDCEnabled reports whether the service was built with an OIDC client
// (P1-004). The HTTP layer mounts the oidcStart/oidcCallback routes exactly
// when this is true.
func (s *Service) OIDCEnabled() bool { return s.oidc != nil }

// OIDCStore returns the service's OIDC store, or nil when OIDC is not
// configured. The P1-005 bootstrap service uses it for the OIDC-administrator
// bootstrap so the link shares the service's clock and table access rather
// than constructing a second store.
func (s *Service) OIDCStore() *OIDCStore { return s.oidcStore }

// LoginResult is a successful local login: the user, the fresh session, and
// the raw session ID that the HTTP layer places in the session cookie. The
// raw ID is returned exactly once.
type LoginResult struct {
	User         User
	Session      Session
	RawSessionID string
}

// Login authenticates an email/password pair and creates a session.
//
// Unknown email, wrong password, disabled user, and missing local credential
// are indistinguishable at the HTTP boundary: the service returns
// ErrInvalidCredentials for the first three credential failures and
// ErrUserDisabled for a disabled user (the HTTP layer maps both to the same
// 401 authentication_failed). Unknown accounts and users without a local
// credential still run a dummy-hash verification so account enumeration
// cannot rely on timing (ADR-0018 section 4).
//
// ErrDerivationSaturated from the hasher's concurrency limiter propagates
// unchanged on every path so the HTTP layer can answer 503 overloaded
// (ADR-0026 D1) instead of misreporting a credential failure; storage
// failures propagate marked with ErrStorageUnavailable (ADR-0026 D2).
//
// Contract audit points: ActionLoginSucceeded on success, ActionLoginFailed
// on every credential failure. Durable emission is P1-005 scope.
func (s *Service) Login(ctx context.Context, email, password string) (LoginResult, error) {
	user, passwordHash, err := s.users.CredentialByEmail(ctx, email)
	if errors.Is(err, ErrUserNotFound) || errors.Is(err, ErrNoLocalCredential) {
		if derr := s.hasher.VerifyDummy(password); derr != nil {
			return LoginResult{}, derr
		}
		s.recordLogin(ctx, false, "", "", "credential_lookup_failed")
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, err
	}
	verified, err := s.hasher.Verify(passwordHash, password)
	if err != nil {
		return LoginResult{}, err
	}
	if !verified {
		s.recordLogin(ctx, false, user.ID, "", "password_mismatch")
		return LoginResult{}, ErrInvalidCredentials
	}
	if user.Disabled {
		s.recordLogin(ctx, false, user.ID, "", "user_disabled")
		return LoginResult{}, ErrUserDisabled
	}
	session, rawID, err := s.sessions.Create(ctx, user.ID)
	if err != nil {
		return LoginResult{}, err
	}
	s.recordLogin(ctx, true, user.ID, session.FamilyID, "")
	return LoginResult{User: user, Session: session, RawSessionID: rawID}, nil
}

// ValidateSession resolves a raw session ID through the session store,
// including expiry, revocation, rotated-ID family-reuse detection, and the
// current disabled flag.
func (s *Service) ValidateSession(ctx context.Context, rawID string) (Session, error) {
	return s.sessions.Validate(ctx, rawID)
}

// RotateSession rotates a session when its current ID is due. It returns the
// new session and raw ID; callers that only validate do not rotate.
func (s *Service) RotateSession(ctx context.Context, rawID string) (Session, string, error) {
	session, newRawID, err := s.sessions.Rotate(ctx, rawID)
	if err != nil {
		return Session{}, "", err
	}
	s.audit.RecordAudit(ctx, AuditEvent{
		Action:        ActionSessionRotated,
		ActorUserID:   session.UserID,
		SessionFamily: session.FamilyID,
		Metadata:      map[string]string{"reason": "scheduled_rotation"},
	})
	return session, newRawID, nil
}

// RevokeSession revokes one session with reason and records the contract
// audit event — but only when the revocation actually changed state; a
// no-op revoke of an already-terminal session records nothing (round-2 F12).
func (s *Service) RevokeSession(ctx context.Context, rawID string, reason RevocationReason) error {
	session, _, err := s.sessions.load(ctx, hashToken(rawID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionNotFound
	}
	if err != nil {
		return storageError("load session for revoke", err)
	}
	changed, err := s.sessions.Revoke(ctx, rawID, reason)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	s.audit.RecordAudit(ctx, AuditEvent{
		Action:        ActionSessionRevoked,
		ActorUserID:   session.UserID,
		SessionFamily: session.FamilyID,
		Metadata:      map[string]string{"reason": string(reason), "scope": "single"},
	})
	return nil
}

// RevokeSessionFamily revokes every active session in the presented ID's
// family and records the contract audit event — only when at least one
// session was actually revoked (round-2 F12).
func (s *Service) RevokeSessionFamily(ctx context.Context, rawID string, reason RevocationReason) error {
	session, _, err := s.sessions.load(ctx, hashToken(rawID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionNotFound
	}
	if err != nil {
		return storageError("load session for family revoke", err)
	}
	changed, err := s.sessions.RevokeFamily(ctx, rawID, reason)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	s.audit.RecordAudit(ctx, AuditEvent{
		Action:        ActionSessionRevoked,
		ActorUserID:   session.UserID,
		SessionFamily: session.FamilyID,
		Metadata:      map[string]string{"reason": string(reason), "scope": "family"},
	})
	return nil
}

// SetUserDisabled disables or enables a user. Disabling revokes every active
// session of the user immediately (ADR-0018 section 3.1) and records the
// contract audit event.
func (s *Service) SetUserDisabled(ctx context.Context, userID string, disabled bool) error {
	if err := s.users.SetDisabled(ctx, userID, disabled); err != nil {
		return err
	}
	if disabled {
		if err := s.sessions.RevokeAllForUser(ctx, userID, ReasonAdminDisable); err != nil {
			return err
		}
		s.audit.RecordAudit(ctx, AuditEvent{
			Action:      ActionSessionRevoked,
			ActorUserID: userID,
			Metadata:    map[string]string{"reason": string(ReasonAdminDisable), "scope": "user"},
		})
	}
	return nil
}

// CSRFIssue is the result of issuing a session-bound CSRF token through
// Service.IssueCSRFToken.
type CSRFIssue struct {
	// Token is the raw CSRF token, shown exactly once; only its hash is
	// stored.
	Token string
	// ExpiresAt is the token expiry (CSRFTokenTTL after issuance).
	ExpiresAt time.Time
	// RawSessionID is the session ID the token binds to: the presented ID,
	// or the successor ID when the session rotated during issuance.
	RawSessionID string
	// Rotated reports whether the session rotated during issuance; when
	// true the HTTP layer must send the successor session cookie.
	Rotated bool
	// Session is the (possibly rotated) session record.
	Session Session
}

// IssueCSRFToken validates the session, rotates it when its current ID is
// due, and issues a fresh session-bound CSRF token in one pass — the session
// is validated exactly once per call (no double validation on the request
// path). Rotation happens here, at token issuance, never mid-mutation:
// rotated-ID reuse revokes the family, and a retried mutation must never
// look like reuse (see ADR-0025).
//
// Sentinel errors (ErrSessionNotFound, ErrSessionExpired, ErrSessionRevoked,
// ErrUserDisabled, ErrSessionNotActive) mean the session is not usable;
// any other error is infrastructural and callers must not collapse it into
// an authentication failure.
func (s *Service) IssueCSRFToken(ctx context.Context, rawSessionID string) (CSRFIssue, error) {
	session, err := s.sessions.Validate(ctx, rawSessionID)
	if err != nil {
		return CSRFIssue{}, err
	}
	rawID := rawSessionID
	rotated := false
	if session.NeedsRotation(s.now(), s.sessions.Config().RotationInterval) {
		newSession, newRawID, err := s.RotateSession(ctx, rawSessionID)
		if err != nil {
			return CSRFIssue{}, err
		}
		session = newSession
		rawID = newRawID
		rotated = true
	}
	token, expiresAt, err := s.sessions.IssueCSRFToken(ctx, rawID)
	if err != nil {
		return CSRFIssue{}, err
	}
	return CSRFIssue{
		Token:        token,
		ExpiresAt:    expiresAt,
		RawSessionID: rawID,
		Rotated:      rotated,
		Session:      session,
	}, nil
}

// ValidateCSRFToken checks a raw CSRF token against the session-bound hash.
func (s *Service) ValidateCSRFToken(ctx context.Context, rawSessionID, token string) error {
	return s.sessions.ValidateCSRFToken(ctx, rawSessionID, token)
}

// recordLogin emits the login audit contract event with non-secret metadata
// only. ctx is the login call's context; the recorder bounds its work by it.
func (s *Service) recordLogin(ctx context.Context, succeeded bool, userID, familyID, reason string) {
	action := ActionLoginFailed
	if succeeded {
		action = ActionLoginSucceeded
	}
	metadata := map[string]string{"method": "local_password"}
	if reason != "" {
		metadata["reason"] = reason
	}
	s.audit.RecordAudit(ctx, AuditEvent{
		Action:        action,
		ActorUserID:   userID,
		SessionFamily: familyID,
		Metadata:      metadata,
	})
}
