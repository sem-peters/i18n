package identity

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// newTestAccountAdminService builds the account admin service over handle
// with a manual clock, the recording audit appender, and the composed
// identity and bootstrap services sharing the same stores.
func newTestAccountAdminService(t *testing.T, handle *contract.Handle, recorder *recordingTxAppender, clock *testutil.ManualClock) (*AccountAdminService, *BootstrapService, *Service) {
	t.Helper()
	hasher := newTestHasher(t)
	service, err := NewService(handle, handle.Backend, hasher, fastSessionConfig(),
		WithServiceClock(clock.Now), WithAuditRecorder(NoopAuditRecorder))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	bootstrap, err := NewBootstrapService(
		handle, handle.Backend,
		service.Users(), service.Sessions(), service.Hasher(),
		nil, recorder, bootstrapCredentialTestKey,
		WithBootstrapClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewBootstrapService: %v", err)
	}
	admin, err := NewAccountAdminService(
		handle, handle.Backend, service.Users(),
		recorder, bootstrapCredentialTestKey,
		WithAccountAdminClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAccountAdminService: %v", err)
	}
	return admin, bootstrap, service
}

// createAdminTestUser registers a user with a real password hash.
func createAdminTestUser(t *testing.T, service *Service, email string) User {
	t.Helper()
	hash, err := newTestHasher(t).Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := service.Users().Create(context.Background(), email, "Suite User", hash)
	if err != nil {
		t.Fatalf("Create user %s: %v", email, err)
	}
	return user
}

func TestListUserSessionsReturnsNonSecretMetadata(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		admin, _, service := newTestAccountAdminService(t, handle, recorder, clock)
		ctx := context.Background()

		user := createAdminTestUser(t, service, "list@example.test")
		if _, rawID, err := service.Sessions().Create(ctx, user.ID); err != nil {
			t.Fatalf("Create session: %v", err)
		} else if len(rawID) == 0 {
			t.Fatal("empty raw session id")
		}

		sessions, err := admin.ListUserSessions(ctx, user.ID)
		if err != nil {
			t.Fatalf("ListUserSessions: %v", err)
		}
		if len(sessions) != 1 {
			t.Fatalf("sessions = %d, want 1", len(sessions))
		}
		info := sessions[0]
		if info.State != StateActive {
			t.Errorf("state = %q, want active", info.State)
		}
		if len(info.IDHashPrefix) != adminSessionIDHashPrefixBytes {
			t.Errorf("id hash prefix = %q, want %d hex chars (never the full hash)",
				info.IDHashPrefix, adminSessionIDHashPrefixBytes)
		}
		if info.CreatedAt.IsZero() || info.AbsoluteExpiresAt.IsZero() {
			t.Errorf("timestamps not populated: %+v", info)
		}
	})
}

func TestRevokeAllUserSessionsRevokesAndAudits(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		admin, _, service := newTestAccountAdminService(t, handle, recorder, clock)
		ctx := context.Background()

		admin1 := createAdminTestUser(t, service, "admin@example.test")
		target := createAdminTestUser(t, service, "target@example.test")
		rawIDs := make([]string, 0, 2)
		for i := 0; i < 2; i++ {
			_, rawID, err := service.Sessions().Create(ctx, target.ID)
			if err != nil {
				t.Fatalf("Create session: %v", err)
			}
			rawIDs = append(rawIDs, rawID)
		}

		revoked, err := admin.RevokeAllUserSessions(ctx, admin1.ID, target.ID, ReasonSecurityRevocation)
		if err != nil {
			t.Fatalf("RevokeAllUserSessions: %v", err)
		}
		if revoked != 2 {
			t.Fatalf("revoked = %d, want 2", revoked)
		}

		// Every session is revoked and no longer validates.
		for _, rawID := range rawIDs {
			if _, err := service.Sessions().Validate(ctx, rawID); err == nil {
				t.Error("revoked session still validates")
			}
		}

		// The audit event fired atomically with the revocation.
		events := recorder.eventsSnapshot()
		if len(events) != 1 || events[0].Action != ActionSessionAdminRevoked {
			t.Fatalf("audit events = %v, want one identity.session.admin_revoked", events)
		}
		if events[0].ActorUserID != admin1.ID {
			t.Errorf("audit actor = %q, want the administrator %q", events[0].ActorUserID, admin1.ID)
		}
		if events[0].Metadata["target_user_id"] != target.ID || events[0].Metadata["revoked_count"] != "2" {
			t.Errorf("audit metadata = %v, want target_user_id and revoked_count=2", events[0].Metadata)
		}

		// Revoking again revokes nothing (idempotent at the service level).
		again, err := admin.RevokeAllUserSessions(ctx, admin1.ID, target.ID, ReasonSecurityRevocation)
		if err != nil {
			t.Fatalf("RevokeAllUserSessions again: %v", err)
		}
		if again != 0 {
			t.Errorf("second revocation revoked %d sessions, want 0", again)
		}
	})
}

func TestIssueAccountRecoveryCredentialRecoversNonAdminUser(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		admin, bootstrap, service := newTestAccountAdminService(t, handle, recorder, clock)
		ctx := context.Background()

		administrator := createAdminTestUser(t, service, "admin@example.test")
		// The target is NOT an instance administrator: the authorized
		// recovery path (P7-008) recovers any account, unlike the offline
		// bootstrap flow which only rotates the administrator's own
		// credential.
		target := createAdminTestUser(t, service, "user@example.test")
		if target.IsInstanceAdministrator {
			t.Fatal("test target must not be an instance administrator")
		}
		_, rawSessionID, err := service.Sessions().Create(ctx, target.ID)
		if err != nil {
			t.Fatalf("Create session: %v", err)
		}

		issued, err := admin.IssueAccountRecoveryCredential(ctx, administrator.ID, target.ID)
		if err != nil {
			t.Fatalf("IssueAccountRecoveryCredential: %v", err)
		}
		if !strings.HasPrefix(issued.RecoveryCredential, BootstrapCredentialPrefix) {
			t.Fatalf("credential %q lacks the %q prefix", issued.RecoveryCredential, BootstrapCredentialPrefix)
		}

		// The issuance audit event records the administrator as actor and
		// never the raw credential.
		events := recorder.eventsSnapshot()
		if len(events) != 1 || events[0].Action != ActionRecoveryCredentialIssued {
			t.Fatalf("audit events = %v, want one identity.recovery.credential_issued", events)
		}
		if events[0].ActorUserID != administrator.ID || events[0].Metadata["target_user_id"] != target.ID {
			t.Errorf("audit event = %+v, want actor admin and target metadata", events[0])
		}
		for key, value := range events[0].Metadata {
			if strings.Contains(value, issued.RecoveryCredential) {
				t.Errorf("audit metadata %q leaks the raw credential", key)
			}
		}

		// The issued credential is consumable through the existing recovery
		// flow: it revokes the user's sessions and rotates the state.
		consumed, err := bootstrap.ConsumeRecoveryCredential(ctx, issued.RecoveryCredential)
		if err != nil {
			t.Fatalf("ConsumeRecoveryCredential: %v", err)
		}
		if consumed.User.ID != target.ID {
			t.Errorf("consumed user = %q, want %q", consumed.User.ID, target.ID)
		}
		if consumed.RevokedSessions != 1 {
			t.Errorf("revoked sessions = %d, want 1", consumed.RevokedSessions)
		}
		if _, err := service.Sessions().Validate(ctx, rawSessionID); err == nil {
			t.Error("session still validates after recovery consumption")
		}

		// One-time semantics: the consumed credential cannot be reused.
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, issued.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialNotIssued) {
			t.Fatalf("re-consume: expected ErrRecoveryCredentialNotIssued, got %v", err)
		}
	})
}

func TestIssueAccountRecoveryCredentialRotatesIssuedCredentials(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		admin, bootstrap, service := newTestAccountAdminService(t, handle, recorder, clock)
		ctx := context.Background()

		administrator := createAdminTestUser(t, service, "admin@example.test")
		target := createAdminTestUser(t, service, "user@example.test")

		first, err := admin.IssueAccountRecoveryCredential(ctx, administrator.ID, target.ID)
		if err != nil {
			t.Fatalf("Issue first: %v", err)
		}
		second, err := admin.IssueAccountRecoveryCredential(ctx, administrator.ID, target.ID)
		if err != nil {
			t.Fatalf("Issue second: %v", err)
		}

		// The first credential moved to rotated and can no longer be
		// consumed; only the newest credential works (one-time semantics).
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, first.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialRotated) {
			t.Fatalf("consume rotated credential: expected ErrRecoveryCredentialRotated, got %v", err)
		}
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, second.RecoveryCredential); err != nil {
			t.Fatalf("consume newest credential: %v", err)
		}
	})
}

func TestIssueAccountRecoveryCredentialAuditFailureRollsBack(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		admin, _, service := newTestAccountAdminService(t, handle, recorder, clock)
		ctx := context.Background()

		administrator := createAdminTestUser(t, service, "admin@example.test")
		target := createAdminTestUser(t, service, "user@example.test")

		// A failing audit append rolls back the credential insert: no
		// success and no persisted credential (ADR-0019 section 3).
		recorder.failErr = errors.New("audit append failed")
		if _, err := admin.IssueAccountRecoveryCredential(ctx, administrator.ID, target.ID); err == nil {
			t.Fatal("IssueAccountRecoveryCredential with failing audit: expected error, got nil")
		}
		recorder.failErr = nil

		var count int
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM bootstrap_credentials WHERE user_id = ?"), target.ID).Scan(&count); err != nil {
			t.Fatalf("count credentials: %v", err)
		}
		if count != 0 {
			t.Fatalf("persisted credentials = %d, want 0 (rolled back)", count)
		}
	})
}
