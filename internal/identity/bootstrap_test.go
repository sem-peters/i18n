package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// recordingTxAppender captures the audit events the bootstrap service appends
// through its TxAuditAppender port and can inject a failure to prove atomic
// rollback (the audit append participates in the bootstrap transaction). It is
// safe for concurrent use (the concurrent-bootstrap test appends from
// multiple goroutines).
type recordingTxAppender struct {
	mu      sync.Mutex
	events  []AuditEvent
	failErr error
}

func (r *recordingTxAppender) AppendAuditTx(_ context.Context, _ *sql.Tx, event AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return r.failErr
	}
	r.events = append(r.events, event)
	return nil
}

func (r *recordingTxAppender) actions() []AuditAction {
	r.mu.Lock()
	defer r.mu.Unlock()
	actions := make([]AuditAction, 0, len(r.events))
	for _, event := range r.events {
		actions = append(actions, event.Action)
	}
	return actions
}

// setFailErr injects (or clears) a failure for the atomic-rollback tests.
func (r *recordingTxAppender) setFailErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failErr = err
}

// eventCount returns the number of captured events.
func (r *recordingTxAppender) eventCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// eventsSnapshot returns a copy of the captured events for safe inspection.
func (r *recordingTxAppender) eventsSnapshot() []AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AuditEvent(nil), r.events...)
}

// bootstrapCredentialTestKey is a fixed 32-byte HMAC key for tests.
var bootstrapCredentialTestKey = []byte("0123456789abcdef0123456789abcdef")

// forEachBootstrapBackend runs the test body against SQLite always and
// PostgreSQL when a DSN is configured, passing the open migrated handle.
func forEachBootstrapBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

// newTestBootstrapService builds the bootstrap service over handle with a
// manual clock and a recording audit appender, plus the composed identity
// service for session and user operations.
func newTestBootstrapService(t *testing.T, handle *contract.Handle, recorder *recordingTxAppender, clock *testutil.ManualClock) (*BootstrapService, *Service) {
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
		nil, // no OIDC store unless a test builds one
		recorder, bootstrapCredentialTestKey,
		WithBootstrapClock(clock.Now),
	)
	if err != nil {
		t.Fatalf("NewBootstrapService: %v", err)
	}
	return bootstrap, service
}

// TestBootstrapLocalAdmin proves the offline local-administrator bootstrap:
// the user row carries the instance-administrator marker, the local
// credential verifies, a one-time recovery credential is issued, and the
// identity.bootstrap.completed audit event fires through the durable port.
func TestBootstrapLocalAdmin(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, service := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		result, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("BootstrapLocalAdmin: %v", err)
		}

		// The instance-administrator marker is persisted as identity data.
		if !result.User.IsInstanceAdministrator {
			t.Error("bootstrap user is not marked instance administrator")
		}
		stored, err := service.Users().ByID(ctx, result.User.ID)
		if err != nil {
			t.Fatalf("ByID: %v", err)
		}
		if !stored.IsInstanceAdministrator {
			t.Error("stored user lost the instance-administrator marker")
		}

		// The local credential verifies against the durable pepper hasher.
		_, hash, err := service.Users().CredentialByEmail(ctx, "admin@example.test")
		if err != nil {
			t.Fatalf("CredentialByEmail: %v", err)
		}
		if !mustVerify(t, service.Hasher(), hash, "correct-horse-42") {
			t.Error("bootstrap password does not verify")
		}

		// A one-time recovery credential in the contracted form is returned.
		if !strings.HasPrefix(result.RecoveryCredential, BootstrapCredentialPrefix) {
			t.Errorf("recovery credential %q lacks the %q prefix", result.RecoveryCredential, BootstrapCredentialPrefix)
		}
		raw := strings.TrimPrefix(result.RecoveryCredential, BootstrapCredentialPrefix)
		if len(raw) != 43 {
			t.Errorf("recovery credential raw part is %d chars, want 43", len(raw))
		}
		if !result.RecoveryExpiresAt.After(clock.Now()) {
			t.Error("recovery credential is already expired")
		}

		// Only the keyed hash is persisted, never the raw credential.
		var storedHash string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT credential_hash FROM bootstrap_credentials WHERE user_id = ?"), result.User.ID).Scan(&storedHash); err != nil {
			t.Fatalf("read credential hash: %v", err)
		}
		if strings.Contains(storedHash, raw) {
			t.Error("stored credential hash contains the raw credential")
		}
		if !strings.HasPrefix(storedHash, "hmac-sha256:") {
			t.Errorf("stored credential hash form = %q, want hmac-sha256: prefix", storedHash)
		}

		// The bootstrap audit event fired through the durable port.
		actions := recorder.actions()
		if len(actions) != 1 || actions[0] != ActionBootstrapCompleted {
			t.Errorf("audit actions = %v, want [%s]", actions, ActionBootstrapCompleted)
		}
		events := recorder.eventsSnapshot()
		if events[0].ActorUserID != result.User.ID {
			t.Errorf("audit actor = %q, want %q", events[0].ActorUserID, result.User.ID)
		}
		if events[0].Metadata["method"] != "local_password" {
			t.Errorf("audit method = %q, want local_password", events[0].Metadata["method"])
		}
	})
}

// TestBootstrapAlreadyCompleted proves bootstrap is one-time: a second
// bootstrap against an instance that already has an administrator fails and
// writes nothing.
func TestBootstrapAlreadyCompleted(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		if _, err := bootstrap.BootstrapLocalAdmin(ctx, "first@example.test", "First", "correct-horse-42"); err != nil {
			t.Fatalf("first bootstrap: %v", err)
		}
		before := recorder.eventCount()
		_, err := bootstrap.BootstrapLocalAdmin(ctx, "second@example.test", "Second", "correct-horse-42")
		if !errors.Is(err, ErrBootstrapAlreadyCompleted) {
			t.Fatalf("second bootstrap error = %v, want ErrBootstrapAlreadyCompleted", err)
		}
		if recorder.eventCount() != before {
			t.Error("second bootstrap appended an audit event")
		}
		var count int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 1 {
			t.Errorf("users holds %d rows, want 1", count)
		}
	})
}

// TestBootstrapAtomicRollback proves the bootstrap and its audit append commit
// in one transaction: when the audit append fails, the user row, the local
// credential, and the recovery credential all roll back (ADR-0019 section 3:
// failure rolls back every state change and returns no success).
func TestBootstrapAtomicRollback(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		injected := errors.New("injected audit append failure")
		recorder := &recordingTxAppender{failErr: injected}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		_, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		// markStorage preserves the driver error as text (ADR-0026 D2), so
		// the assertion is on the failure surfacing and the rollback state,
		// not on errors.Is through the storage wrapper.
		if err == nil || !strings.Contains(err.Error(), "injected audit append failure") {
			t.Fatalf("bootstrap error = %v, want the injected audit failure", err)
		}
		for table, want := range map[string]int{
			"users":                 0,
			"local_credentials":     0,
			"bootstrap_credentials": 0,
		} {
			var count int
			if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if count != want {
				t.Errorf("%s holds %d rows after rollback, want %d (atomic rollback)", table, count, want)
			}
		}
	})
}

// TestBootstrapRejectsWeakPassword proves there is no default password and a
// weak operator password is rejected before any write.
func TestBootstrapRejectsWeakPassword(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		if _, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "short"); !errors.Is(err, ErrInvalidPassword) {
			t.Errorf("weak password error = %v, want ErrInvalidPassword", err)
		}
		var count int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 0 {
			t.Errorf("users holds %d rows after rejected bootstrap, want 0", count)
		}
	})
}

// TestRecoveryCredentialSingleUse proves a recovery credential is single-use:
// the first consumption succeeds and rotates state, and every later
// presentation of the same credential fails without any state change.
func TestRecoveryCredentialSingleUse(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}

		first, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential)
		if err != nil {
			t.Fatalf("first consume: %v", err)
		}
		if first.User.ID != boot.User.ID {
			t.Errorf("consumed user = %q, want %q", first.User.ID, boot.User.ID)
		}
		// A replacement credential is issued (recovery-state rotation).
		if !strings.HasPrefix(first.ReplacementCredential, BootstrapCredentialPrefix) {
			t.Errorf("replacement credential %q lacks the prefix", first.ReplacementCredential)
		}
		if first.ReplacementCredential == boot.RecoveryCredential {
			t.Error("replacement credential equals the consumed credential")
		}

		// Re-presenting the consumed credential fails closed.
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialNotIssued) {
			t.Errorf("re-consume error = %v, want ErrRecoveryCredentialNotIssued", err)
		}

		// The consumed credential's row is in the consumed terminal state.
		var state string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT state FROM bootstrap_credentials WHERE user_id = ? AND state = ?"),
			boot.User.ID, string(BootstrapStateConsumed)).Scan(&state); err != nil {
			t.Fatalf("read consumed credential: %v", err)
		}
		if state != string(BootstrapStateConsumed) {
			t.Errorf("credential state = %q, want consumed", state)
		}
	})
}

// TestConsumeRecoveryRevokesSessions proves recovery revokes every active
// session of the administrator (SEC-002: session revocation on recovery).
func TestConsumeRecoveryRevokesSessions(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, service := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}

		// Establish two active sessions for the administrator.
		_, rawSession1, err := service.Sessions().Create(ctx, boot.User.ID)
		if err != nil {
			t.Fatalf("create session 1: %v", err)
		}
		_, rawSession2, err := service.Sessions().Create(ctx, boot.User.ID)
		if err != nil {
			t.Fatalf("create session 2: %v", err)
		}

		result, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential)
		if err != nil {
			t.Fatalf("consume: %v", err)
		}
		if result.RevokedSessions != 2 {
			t.Errorf("revoked sessions = %d, want 2", result.RevokedSessions)
		}

		// Both sessions are revoked and fail validation.
		for _, raw := range []string{rawSession1, rawSession2} {
			if _, err := service.Sessions().Validate(ctx, raw); !errors.Is(err, ErrSessionRevoked) {
				t.Errorf("Validate after recovery error = %v, want ErrSessionRevoked", err)
			}
		}

		// The revocation reason is the recovery reason.
		var reason string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT revocation_reason FROM sessions WHERE user_id = ? LIMIT 1"), boot.User.ID).Scan(&reason); err != nil {
			t.Fatalf("read revocation reason: %v", err)
		}
		if reason != string(ReasonRecovery) {
			t.Errorf("revocation reason = %q, want %q", reason, ReasonRecovery)
		}

		// The recovery audit event fired.
		actions := recorder.actions()
		if len(actions) != 2 || actions[1] != ActionBootstrapRecoveryRotated {
			t.Errorf("audit actions = %v, want bootstrap.completed then recovery_rotated", actions)
		}
	})
}

// TestRecoveryCredentialExpiry proves an issued credential past its 15-minute
// validity is moved to the expired terminal state and rejected.
func TestRecoveryCredentialExpiry(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}

		// Advance past the 15-minute validity.
		clock.Set(clock.Now().Add(BootstrapCredentialTTL + time.Second))
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialExpired) {
			t.Errorf("consume expired error = %v, want ErrRecoveryCredentialExpired", err)
		}

		// The expiry transition is durable.
		var state string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT state FROM bootstrap_credentials WHERE user_id = ? AND state = ?"),
			boot.User.ID, string(BootstrapStateExpired)).Scan(&state); err != nil {
			t.Fatalf("read expired credential: %v", err)
		}
	})
}

// TestConsumeUnknownCredential proves an unknown recovery credential fails
// without any state change.
func TestConsumeUnknownCredential(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		if _, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42"); err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		before := recorder.eventCount()
		bogus := BootstrapCredentialPrefix + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, bogus); !errors.Is(err, ErrRecoveryCredentialNotFound) {
			t.Errorf("consume unknown error = %v, want ErrRecoveryCredentialNotFound", err)
		}
		if recorder.eventCount() != before {
			t.Error("unknown credential appended an audit event")
		}
		// Malformed credentials (wrong prefix, too short) are also rejected.
		for _, malformed := range []string{"", "bs1_", "xx1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
			if _, err := bootstrap.ConsumeRecoveryCredential(ctx, malformed); !errors.Is(err, ErrRecoveryCredentialNotFound) {
				t.Errorf("consume %q error = %v, want ErrRecoveryCredentialNotFound", malformed, err)
			}
		}
	})
}

// TestIssueRecoveryCredentialRotates proves issuing a replacement moves the
// previous issued credential to rotated and returns a fresh raw credential.
func TestIssueRecoveryCredentialRotates(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}

		replacement, err := bootstrap.IssueRecoveryCredential(ctx, boot.User.ID)
		if err != nil {
			t.Fatalf("IssueRecoveryCredential: %v", err)
		}
		if replacement.RecoveryCredential == boot.RecoveryCredential {
			t.Error("replacement equals the original credential")
		}

		// The original credential moved to rotated; the replacement is issued.
		var rotated, issued int
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM bootstrap_credentials WHERE user_id = ? AND state = ?"),
			boot.User.ID, string(BootstrapStateRotated)).Scan(&rotated); err != nil {
			t.Fatalf("count rotated: %v", err)
		}
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM bootstrap_credentials WHERE user_id = ? AND state = ?"),
			boot.User.ID, string(BootstrapStateIssued)).Scan(&issued); err != nil {
			t.Fatalf("count issued: %v", err)
		}
		if rotated != 1 || issued != 1 {
			t.Errorf("rotated=%d issued=%d, want 1/1", rotated, issued)
		}

		// The rotated credential can no longer be consumed; the replacement can.
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialNotIssued) {
			t.Errorf("consume rotated error = %v, want ErrRecoveryCredentialNotIssued", err)
		}
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, replacement.RecoveryCredential); err != nil {
			t.Errorf("consume replacement: %v", err)
		}
	})
}

// TestIssueRecoveryRequiresAdministrator proves recovery credential issuance
// is refused for a non-administrator user.
func TestIssueRecoveryRequiresAdministrator(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, service := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		// Create a plain (non-administrator) user directly through the
		// directory.
		plain := createTestUser(t, service, "plain@example.test", "correct-horse-42")
		if _, err := bootstrap.IssueRecoveryCredential(ctx, plain.ID); !errors.Is(err, ErrNoInstanceAdministrator) {
			t.Errorf("IssueRecoveryCredential error = %v, want ErrNoInstanceAdministrator", err)
		}
	})
}

// TestConsumeRecoveryAtomicRollback proves the recovery consumption, session
// revocation, state rotation, and audit append commit in one transaction: an
// audit-append failure rolls back every state change.
func TestConsumeRecoveryAtomicRollback(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, service := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		_, rawSession, err := service.Sessions().Create(ctx, boot.User.ID)
		if err != nil {
			t.Fatalf("create session: %v", err)
		}

		// Inject the audit failure only for the consume (the bootstrap append
		// already succeeded).
		injected := errors.New("injected audit failure")
		recorder.setFailErr(injected)
		_, err = bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential)
		if err == nil || !strings.Contains(err.Error(), "injected audit failure") {
			t.Fatalf("consume error = %v, want injected failure", err)
		}
		recorder.setFailErr(nil)

		// The credential is still issued (the consumption rolled back).
		var state string
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT state FROM bootstrap_credentials WHERE user_id = ? AND credential_hash = ?"),
			boot.User.ID, bootstrap.hashCredential(strings.TrimPrefix(boot.RecoveryCredential, BootstrapCredentialPrefix))).Scan(&state); err != nil {
			t.Fatalf("read credential: %v", err)
		}
		if state != string(BootstrapStateIssued) {
			t.Errorf("credential state = %q after rollback, want issued", state)
		}
		// The session is still active (the revocation rolled back).
		if _, err := service.Sessions().Validate(ctx, rawSession); err != nil {
			t.Errorf("session validate after rollback error = %v, want nil (still active)", err)
		}
	})
}

// TestBootstrapConcurrentGuard proves the one-time bootstrap guard is atomic
// under concurrency (review C1): N goroutines race to bootstrap the same fresh
// instance behind a start barrier, and exactly one succeeds while the rest fail
// with ErrBootstrapAlreadyCompleted. The bootstrap_state singleton row (migration
// 0008) makes the guard a single atomic INSERT, so the read-then-write TOCTOU
// race that a COUNT(*) check has under PostgreSQL read-committed isolation
// cannot produce two instance administrators. Runs on both backends.
func TestBootstrapConcurrentGuard(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		ctx := context.Background()

		const racers = 8
		// The password hash is computed before the guard transaction (to keep
		// the transaction short), so every racer derives concurrently. Give the
		// hasher enough derivation slots that no racer is rejected by the
		// capacity limiter before reaching the guard — the limiter is a
		// separate, correct protection this test is not exercising.
		limiter, err := NewDerivationLimiter(racers)
		if err != nil {
			t.Fatalf("NewDerivationLimiter: %v", err)
		}
		hasher, err := NewHasher(fastHashParams(), testPepper(), WithDerivationLimiter(limiter))
		if err != nil {
			t.Fatalf("NewHasher: %v", err)
		}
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

		start := make(chan struct{})
		errs := make([]error, racers)
		var wg sync.WaitGroup
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start // barrier: release all racers simultaneously
				_, err := bootstrap.BootstrapLocalAdmin(ctx,
					fmt.Sprintf("admin-%d@example.test", index), "Admin", "correct-horse-42")
				errs[index] = err
			}(i)
		}
		close(start)
		wg.Wait()

		var succeeded, alreadyCompleted, other int
		for _, err := range errs {
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, ErrBootstrapAlreadyCompleted):
				alreadyCompleted++
			default:
				other++
				t.Logf("unexpected bootstrap error: %v", err)
			}
		}
		if succeeded != 1 {
			t.Errorf("successful bootstraps = %d, want exactly 1 (got alreadyCompleted=%d other=%d)",
				succeeded, alreadyCompleted, other)
		}
		if other != 0 {
			t.Errorf("unexpected errors = %d, want 0", other)
		}

		// Exactly one instance administrator and one bootstrap_state row exist.
		var adminCount int
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM users WHERE is_instance_administrator = ?"), true).Scan(&adminCount); err != nil {
			t.Fatalf("count admins: %v", err)
		}
		if adminCount != 1 {
			t.Errorf("instance administrators = %d, want exactly 1", adminCount)
		}
		var stateCount int
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM bootstrap_state").Scan(&stateCount); err != nil {
			t.Fatalf("count bootstrap_state: %v", err)
		}
		if stateCount != 1 {
			t.Errorf("bootstrap_state rows = %d, want exactly 1", stateCount)
		}
		// Exactly one bootstrap audit event was appended (the winner's).
		if got := recorder.eventCount(); got != 1 {
			t.Errorf("bootstrap audit events = %d, want exactly 1", got)
		}
	})
}

// TestBootstrapOIDCAdmin proves the offline OIDC-administrator bootstrap
// (round-1 Tests minor 3): the user row carries the instance-administrator
// marker, the (issuer, subject) link row is created transactionally, no local
// credential exists, a one-time recovery credential is issued, and the
// identity.bootstrap.completed audit event records method=oidc.
func TestBootstrapOIDCAdmin(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		hasher := newTestHasher(t)
		service, err := NewService(handle, handle.Backend, hasher, fastSessionConfig(),
			WithServiceClock(clock.Now), WithAuditRecorder(NoopAuditRecorder))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		oidcStore := NewOIDCStore(handle, handle.Backend, WithOIDCStoreClock(clock.Now))
		bootstrap, err := NewBootstrapService(
			handle, handle.Backend,
			service.Users(), service.Sessions(), service.Hasher(),
			oidcStore, recorder, bootstrapCredentialTestKey,
			WithBootstrapClock(clock.Now),
		)
		if err != nil {
			t.Fatalf("NewBootstrapService: %v", err)
		}
		ctx := context.Background()

		// Incomplete tuples are rejected before any state change.
		if _, err := bootstrap.BootstrapOIDCAdmin(ctx, "admin@example.test", "Admin", "", "subject-123"); err == nil {
			t.Error("empty issuer must be rejected")
		}
		if _, err := bootstrap.BootstrapOIDCAdmin(ctx, "admin@example.test", "Admin", "https://issuer.example.test", ""); err == nil {
			t.Error("empty subject must be rejected")
		}

		result, err := bootstrap.BootstrapOIDCAdmin(ctx, "admin@example.test", "Admin", "https://issuer.example.test", "subject-123")
		if err != nil {
			t.Fatalf("BootstrapOIDCAdmin: %v", err)
		}
		if !result.User.IsInstanceAdministrator {
			t.Error("bootstrapped OIDC admin must carry the instance-administrator marker")
		}
		if !strings.HasPrefix(result.RecoveryCredential, BootstrapCredentialPrefix) {
			t.Errorf("recovery credential = %q, want %q prefix", result.RecoveryCredential, BootstrapCredentialPrefix)
		}

		// The (issuer, subject) tuple maps to the new user.
		linked, err := oidcStore.UserByIdentity(ctx, "https://issuer.example.test", "subject-123")
		if err != nil {
			t.Fatalf("UserByIdentity: %v", err)
		}
		if linked.ID != result.User.ID {
			t.Errorf("linked user = %q, want %q", linked.ID, result.User.ID)
		}

		// No local credential row exists for an OIDC administrator.
		var credentialCount int
		if err := handle.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM local_credentials WHERE user_id = ?"), result.User.ID).Scan(&credentialCount); err != nil {
			t.Fatalf("count local credentials: %v", err)
		}
		if credentialCount != 0 {
			t.Errorf("local credentials = %d, want 0 for an OIDC administrator", credentialCount)
		}

		// The audit event records the OIDC method.
		events := recorder.eventsSnapshot()
		if len(events) != 1 || events[0].Action != ActionBootstrapCompleted {
			t.Fatalf("audit events = %v, want one bootstrap.completed", events)
		}
		if events[0].Metadata["method"] != "oidc" {
			t.Errorf("audit method = %q, want oidc", events[0].Metadata["method"])
		}

		// A service without an OIDC store refuses the OIDC variant.
		noOIDC, err := NewBootstrapService(
			handle, handle.Backend,
			service.Users(), service.Sessions(), service.Hasher(),
			nil, recorder, bootstrapCredentialTestKey,
			WithBootstrapClock(clock.Now),
		)
		if err != nil {
			t.Fatalf("NewBootstrapService without OIDC: %v", err)
		}
		if _, err := noOIDC.BootstrapOIDCAdmin(ctx, "other@example.test", "Other", "https://issuer.example.test", "subject-9"); !errors.Is(err, ErrOIDCNotConfigured) {
			t.Errorf("OIDC bootstrap without store error = %v, want ErrOIDCNotConfigured", err)
		}
	})
}

// TestRecoveryCredentialExpiryExactBoundary pins the validity interval
// (round-1 Tests minor 7): the credential is valid on [issuedAt, expiresAt)
// — one nanosecond before expiry still consumes successfully, and the exact
// expiry instant is already expired.
func TestRecoveryCredentialExpiryExactBoundary(t *testing.T) {
	forEachBootstrapBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		recorder := &recordingTxAppender{}
		bootstrap, _ := newTestBootstrapService(t, handle, recorder, clock)
		ctx := context.Background()

		issuedAt := clock.Now()
		boot, err := bootstrap.BootstrapLocalAdmin(ctx, "admin@example.test", "Admin", "correct-horse-42")
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		expiresAt := issuedAt.Add(BootstrapCredentialTTL)

		// One nanosecond before expiry: still valid, consumption succeeds.
		clock.Set(expiresAt.Add(-time.Nanosecond))
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, boot.RecoveryCredential); err != nil {
			t.Fatalf("consume one ns before expiry: %v, want success", err)
		}

		// A fresh credential issued at the current clock expires exactly one
		// TTL later; the exact expiry instant must already be expired.
		rotated, err := bootstrap.IssueRecoveryCredential(ctx, boot.User.ID)
		if err != nil {
			t.Fatalf("IssueRecoveryCredential: %v", err)
		}
		secondExpiry := clock.Now().Add(BootstrapCredentialTTL)
		clock.Set(secondExpiry)
		if _, err := bootstrap.ConsumeRecoveryCredential(ctx, rotated.RecoveryCredential); !errors.Is(err, ErrRecoveryCredentialExpired) {
			t.Errorf("consume at exact expiry error = %v, want ErrRecoveryCredentialExpired", err)
		}
	})
}
