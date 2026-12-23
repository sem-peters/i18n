package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// newTestService builds a service over a real migrated database with a manual
// clock and a recording audit recorder.
func newTestService(t *testing.T, db DB, backend contract.Backend, clock *testutil.ManualClock) (*Service, *recordingAudit) {
	t.Helper()
	recorder := &recordingAudit{}
	service, err := NewService(db, backend, newTestHasher(t), fastSessionConfig(),
		WithServiceClock(clock.Now), WithAuditRecorder(recorder))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return service, recorder
}

func TestServiceLoginSuccess(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		user := createTestUser(t, service, "login@example.test", "correct-horse-42")

		result, err := service.Login(ctx, "login@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if result.User.ID != user.ID {
			t.Errorf("Login user ID = %q, want %q", result.User.ID, user.ID)
		}
		if result.RawSessionID == "" {
			t.Error("Login returned no raw session ID")
		}
		if result.Session.State != StateActive {
			t.Errorf("session state = %q, want active", result.Session.State)
		}
		// The session validates.
		if _, err := service.ValidateSession(ctx, result.RawSessionID); err != nil {
			t.Errorf("ValidateSession: %v", err)
		}
		// The audit contract fired exactly one success event.
		actions := recorder.actions()
		if len(actions) != 1 || actions[0] != ActionLoginSucceeded {
			t.Errorf("audit actions = %v, want [%s]", actions, ActionLoginSucceeded)
		}
		if recorder.events[0].ActorUserID != user.ID {
			t.Errorf("audit actor = %q, want %q", recorder.events[0].ActorUserID, user.ID)
		}
	})
}

func TestServiceLoginFailuresAreIndistinguishable(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		user := createTestUser(t, service, "login@example.test", "correct-horse-42")

		// Wrong password.
		if _, err := service.Login(ctx, "login@example.test", "wrong-password-1"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("wrong password error = %v, want ErrInvalidCredentials", err)
		}
		// Unknown email.
		if _, err := service.Login(ctx, "missing@example.test", "correct-horse-42"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("unknown email error = %v, want ErrInvalidCredentials", err)
		}
		// Disabled user with the correct password.
		if err := service.SetUserDisabled(ctx, user.ID, true); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		if _, err := service.Login(ctx, "login@example.test", "correct-horse-42"); !errors.Is(err, ErrUserDisabled) {
			t.Errorf("disabled user error = %v, want ErrUserDisabled", err)
		}
		// Every failure recorded the failed-login contract action; no success.
		for _, event := range recorder.events {
			if event.Action == ActionLoginSucceeded {
				t.Error("a failed login recorded identity.login.succeeded")
			}
		}
		if got := len(recorder.events); got != 4 { // 3 logins + 1 disable revocation
			t.Errorf("audit events = %d, want 4", got)
		}
	})
}

func TestServiceLoginWithoutLocalCredential(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, _ := newTestService(t, db, backend, clock)
		// OIDC-only user: users row without a local credential.
		now := formatTimestamp(clock.Now())
		insert := backend.Rebind("INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if _, err := db.ExecContext(ctx, insert, "01OIDCONLY00000000000000002", "oidc@example.test", "OIDC User", false, false, now, now); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		if _, err := service.Login(ctx, "oidc@example.test", "correct-horse-42"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("Login(OIDC-only) error = %v, want ErrInvalidCredentials", err)
		}
	})
}

func TestServiceDisableRevokesSessionsImmediately(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, _ := newTestService(t, db, backend, clock)
		user := createTestUser(t, service, "disable@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "disable@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if err := service.SetUserDisabled(ctx, user.ID, true); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		// The existing session is revoked, not merely rejected at login.
		if _, err := service.ValidateSession(ctx, result.RawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("ValidateSession after disable error = %v, want ErrSessionRevoked", err)
		}
		// Re-enabling does not resurrect the revoked session.
		if err := service.SetUserDisabled(ctx, user.ID, false); err != nil {
			t.Fatalf("SetUserDisabled(false): %v", err)
		}
		if _, err := service.ValidateSession(ctx, result.RawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("ValidateSession after re-enable error = %v, want ErrSessionRevoked", err)
		}
		// But a fresh login works again.
		if _, err := service.Login(ctx, "disable@example.test", "correct-horse-42"); err != nil {
			t.Errorf("Login after re-enable: %v", err)
		}
	})
}

func TestServiceRotateSessionAudits(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		createTestUser(t, service, "rotate@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "rotate@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if _, _, err := service.RotateSession(ctx, result.RawSessionID); err != nil {
			t.Fatalf("RotateSession: %v", err)
		}
		actions := recorder.actions()
		if len(actions) != 2 || actions[0] != ActionLoginSucceeded || actions[1] != ActionSessionRotated {
			t.Errorf("audit actions = %v, want [login.succeeded session.rotated]", actions)
		}
	})
}

func TestServiceRevokeSessionAudits(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		createTestUser(t, service, "revoke@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "revoke@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if err := service.RevokeSession(ctx, result.RawSessionID, ReasonSelfLogout); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		if err := service.RevokeSession(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ReasonSelfLogout); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("RevokeSession(unknown) error = %v, want ErrSessionNotFound", err)
		}
		actions := recorder.actions()
		if len(actions) != 2 || actions[1] != ActionSessionRevoked {
			t.Errorf("audit actions = %v, want [login.succeeded session.revoked]", actions)
		}
		if recorder.events[1].Metadata["reason"] != string(ReasonSelfLogout) {
			t.Errorf("revocation reason metadata = %q", recorder.events[1].Metadata["reason"])
		}
	})
}

func TestServiceIssueAndValidateCSRF(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, _ := newTestService(t, db, backend, clock)
		createTestUser(t, service, "csrf@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "csrf@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		issue, err := service.IssueCSRFToken(ctx, result.RawSessionID)
		if err != nil {
			t.Fatalf("IssueCSRFToken: %v", err)
		}
		if issue.Token == "" || issue.ExpiresAt.IsZero() {
			t.Error("IssueCSRFToken returned an empty token or expiry")
		}
		if issue.Rotated {
			t.Error("IssueCSRFToken rotated a fresh session")
		}
		if issue.RawSessionID != result.RawSessionID {
			t.Errorf("IssueCSRFToken raw session ID = %q, want the presented ID", issue.RawSessionID)
		}
		if err := service.ValidateCSRFToken(ctx, result.RawSessionID, issue.Token); err != nil {
			t.Errorf("ValidateCSRFToken: %v", err)
		}
		// A session that fails validation cannot issue tokens.
		if _, err := service.IssueCSRFToken(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("IssueCSRFToken(unknown session) error = %v, want ErrSessionNotFound", err)
		}
	})
}

func TestNewServiceRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		if _, err := NewService(db, backend, newTestHasher(t), SessionConfig{
			IdleTimeout:      2 * time.Hour,
			AbsoluteTimeout:  time.Hour, // idle > absolute
			RotationInterval: time.Minute,
			CSRFTokenTTL:     time.Minute,
		}); err == nil {
			t.Error("NewService accepted idle > absolute")
		}
		if _, err := NewService(db, backend, nil, DefaultSessionConfig()); err == nil {
			t.Error("NewService accepted a nil hasher")
		}
	})
}

// TestServiceLoginRunsExactlyOneDerivationPerPath proves STRUCTURALLY (F6)
// that every login path runs exactly one Argon2id derivation — unknown
// email (dummy), wrong password, disabled user, and success — so no path
// skips the price and becomes a timing oracle, and no path runs two.
func TestServiceLoginRunsExactlyOneDerivationPerPath(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		kdf := &countingKDF{}
		service, err := NewService(db, backend, newCountingHasher(t, kdf), fastSessionConfig(),
			WithServiceClock(clock.Now), WithAuditRecorder(&recordingAudit{}))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		user := createTestUser(t, service, "login@example.test", "correct-horse-42")
		kdf.Reset() // user creation hashed once; count logins from zero

		expectOneDerivation := func(name string, err error, want error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Errorf("%s: Login error = %v, want %v", name, err, want)
			}
			if got := kdf.Count(); got != 1 {
				t.Errorf("%s: Login ran %d derivations, want exactly 1", name, got)
			}
			kdf.Reset()
		}

		_, err = service.Login(ctx, "missing@example.test", "correct-horse-42")
		expectOneDerivation("unknown email", err, ErrInvalidCredentials)

		_, err = service.Login(ctx, "login@example.test", "wrong-password-1")
		expectOneDerivation("wrong password", err, ErrInvalidCredentials)

		if err := service.SetUserDisabled(ctx, user.ID, true); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		kdf.Reset() // disable revokes sessions; no derivation, but stay exact
		_, err = service.Login(ctx, "login@example.test", "correct-horse-42")
		expectOneDerivation("disabled user", err, ErrUserDisabled)

		if err := service.SetUserDisabled(ctx, user.ID, false); err != nil {
			t.Fatalf("SetUserDisabled(false): %v", err)
		}
		kdf.Reset()
		_, err = service.Login(ctx, "login@example.test", "correct-horse-42")
		expectOneDerivation("success", err, nil)
	})
}

// TestServiceRevokeSessionFamilyAudits covers Service.RevokeSessionFamily
// (F7): presenting any family member's ID — including a rotated one —
// revokes every active session in the family and records the contract audit
// event with scope=family.
func TestServiceRevokeSessionFamilyAudits(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		user := createTestUser(t, service, "family@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "family@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		// Rotate so the family holds a rotated predecessor and an active
		// successor; revoking through the OLD ID must still reach the
		// successor.
		successor, successorRawID, err := service.RotateSession(ctx, result.RawSessionID)
		if err != nil {
			t.Fatalf("RotateSession: %v", err)
		}
		if successor.FamilyID != result.Session.FamilyID {
			t.Fatalf("successor family = %q, want %q", successor.FamilyID, result.Session.FamilyID)
		}
		if err := service.RevokeSessionFamily(ctx, result.RawSessionID, ReasonSecurityRevocation); err != nil {
			t.Fatalf("RevokeSessionFamily: %v", err)
		}
		if _, err := service.ValidateSession(ctx, successorRawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("successor ValidateSession error = %v, want ErrSessionRevoked", err)
		}
		if err := service.RevokeSessionFamily(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ReasonSecurityRevocation); !errors.Is(err, ErrSessionNotFound) {
			t.Errorf("RevokeSessionFamily(unknown) error = %v, want ErrSessionNotFound", err)
		}
		// Audit: login.succeeded, session.rotated, session.revoked(family).
		actions := recorder.actions()
		if len(actions) != 3 || actions[2] != ActionSessionRevoked {
			t.Fatalf("audit actions = %v, want [login.succeeded session.rotated session.revoked]", actions)
		}
		event := recorder.events[2]
		if event.ActorUserID != user.ID {
			t.Errorf("audit actor = %q, want %q", event.ActorUserID, user.ID)
		}
		if event.SessionFamily != result.Session.FamilyID {
			t.Errorf("audit family = %q, want %q", event.SessionFamily, result.Session.FamilyID)
		}
		if event.Metadata["scope"] != "family" {
			t.Errorf("audit scope = %q, want family", event.Metadata["scope"])
		}
		if event.Metadata["reason"] != string(ReasonSecurityRevocation) {
			t.Errorf("audit reason = %q, want %q", event.Metadata["reason"], ReasonSecurityRevocation)
		}
	})
}

// TestServiceRotationReuseEmitsFamilyRevocationAudit proves ADR-0026 D4: the
// rotation-family-reuse path emits identity.session.revoked with
// reason=rotation_family_reuse and scope=family at the detection point — and
// only when rows actually changed, so repeated presentations of the same
// rotated ID do not re-emit.
func TestServiceRotationReuseEmitsFamilyRevocationAudit(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		user := createTestUser(t, service, "reuse@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "reuse@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		_, successorRawID, err := service.RotateSession(ctx, result.RawSessionID)
		if err != nil {
			t.Fatalf("RotateSession: %v", err)
		}

		// Presenting the rotated ID: family reuse is detected, the family is
		// revoked, and exactly one revocation event fires.
		if _, err := service.ValidateSession(ctx, result.RawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("ValidateSession(rotated ID) error = %v, want ErrSessionRevoked", err)
		}
		if _, err := service.ValidateSession(ctx, successorRawID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("successor ValidateSession error = %v, want ErrSessionRevoked", err)
		}
		// Re-presenting the same rotated ID revokes nothing new (the family
		// is already revoked) and must not emit a second event.
		if _, err := service.ValidateSession(ctx, result.RawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("second ValidateSession(rotated ID) error = %v, want ErrSessionRevoked", err)
		}

		actions := recorder.actions()
		if len(actions) != 3 {
			t.Fatalf("audit actions = %v, want exactly 3 events (login, rotate, family revocation)", actions)
		}
		if actions[0] != ActionLoginSucceeded || actions[1] != ActionSessionRotated || actions[2] != ActionSessionRevoked {
			t.Errorf("audit actions = %v, want [login.succeeded session.rotated session.revoked]", actions)
		}
		event := recorder.events[2]
		if event.ActorUserID != user.ID {
			t.Errorf("audit actor = %q, want %q", event.ActorUserID, user.ID)
		}
		if event.SessionFamily != result.Session.FamilyID {
			t.Errorf("audit family = %q, want %q", event.SessionFamily, result.Session.FamilyID)
		}
		if event.Metadata["reason"] != string(ReasonRotationFamilyReuse) {
			t.Errorf("audit reason = %q, want %q", event.Metadata["reason"], ReasonRotationFamilyReuse)
		}
		if event.Metadata["scope"] != "family" {
			t.Errorf("audit scope = %q, want family", event.Metadata["scope"])
		}
	})
}

// TestServiceRevokeNoOpRecordsNoAudit proves round-2 F12: revoking a session
// that is already terminal changes nothing and records no audit event.
func TestServiceRevokeNoOpRecordsNoAudit(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		service, recorder := newTestService(t, db, backend, clock)
		createTestUser(t, service, "noop@example.test", "correct-horse-42")
		result, err := service.Login(ctx, "noop@example.test", "correct-horse-42")
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if err := service.RevokeSession(ctx, result.RawSessionID, ReasonSelfLogout); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		// Second revoke of the same (now revoked) session: no-op, no event.
		if err := service.RevokeSession(ctx, result.RawSessionID, ReasonSelfLogout); err != nil {
			t.Fatalf("second RevokeSession: %v", err)
		}
		// Family revoke over an already-fully-revoked family: no-op, no event.
		if err := service.RevokeSessionFamily(ctx, result.RawSessionID, ReasonSecurityRevocation); err != nil {
			t.Fatalf("RevokeSessionFamily: %v", err)
		}
		actions := recorder.actions()
		if len(actions) != 2 || actions[0] != ActionLoginSucceeded || actions[1] != ActionSessionRevoked {
			t.Errorf("audit actions = %v, want exactly [login.succeeded session.revoked] (no no-op events)", actions)
		}
	})
}
