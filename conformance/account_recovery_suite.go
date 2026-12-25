package conformance

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// AccountRecoverySuite is the executable mapping for `make security
// SUITE=account_recovery` (implementation plan P7-008, REQ SEC-001, SEC-002,
// CLT-003, API-008, OPS-004). It proves the authorized account recovery and
// session administration contract against the real production migrations on
// every selected backend leg: an authorized administrator recovers any user
// account (not only the instance administrator, which remains the offline
// bootstrap flow's exclusive scope), recovery revokes the target's sessions,
// one-time credentials cannot be reused, issuance rotates prior credentials,
// every action is audited without secret leakage, and the public mutations
// mount behind the shared API-008 ULID idempotency primitive with concurrent
// single-flight replay, payload-mismatch 409, expiry 410 without
// re-execution, and secret-replay redaction.
func AccountRecoverySuite() Suite {
	return Suite{
		Name:           "account_recovery",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "authorized_recovery_revokes_sessions", Requirements: []string{"SEC-001", "SEC-002"}, Run: accountRecoveryRevokesSessions},
			{Name: "one_time_credential_cannot_be_reused", Requirements: []string{"SEC-002"}, Run: accountRecoveryOneTimeCredential},
			{Name: "issuance_rotates_prior_credentials", Requirements: []string{"SEC-002"}, Run: accountRecoveryRotatesPrior},
			{Name: "recovery_actions_audited_without_secret_leakage", Requirements: []string{"OPS-004", "SEC-003"}, Run: accountRecoveryAudited},
			{Name: "concurrent_replay_single_flight", Requirements: []string{"API-008"}, Run: accountRecoveryConcurrentReplay},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: accountRecoveryPayloadMismatch},
			{Name: "expiry_410_no_reexecution", Requirements: []string{"API-008"}, Run: accountRecoveryExpiry},
			{Name: "secret_replay_redaction", Requirements: []string{"API-008", "SEC-003"}, Run: accountRecoverySecretReplayRedaction},
		},
	}
}

// recordingTxAuditAppender captures the identity audit events the account
// admin and bootstrap services append through their TxAuditAppender port.
type recordingTxAuditAppender struct {
	mu     sync.Mutex
	events []identity.AuditEvent
}

func (r *recordingTxAuditAppender) AppendAuditTx(_ context.Context, _ *sql.Tx, event identity.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *recordingTxAuditAppender) snapshot() []identity.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]identity.AuditEvent(nil), r.events...)
}

// accountRecoveryFixture bundles the P7-008 stack over one leg database: the
// P2 fixture (users, identity service, idempotency, manual clock), the
// account admin service, and the bootstrap service whose consume flow the
// issued credentials must work through.
type accountRecoveryFixture struct {
	p2        *p2Fixture
	admin     *identity.AccountAdminService
	bootstrap *identity.BootstrapService
	audit     *recordingTxAuditAppender
}

// accountRecoveryCredKey is the fixed recovery-credential HMAC key shared by
// the admin and bootstrap services in this suite.
var accountRecoveryCredKey = []byte("0123456789abcdef0123456789abcdef")

func newAccountRecoveryFixture(t *testing.T, ctx *Context) *accountRecoveryFixture {
	t.Helper()
	p2 := newP2Fixture(t, ctx, false)
	recorder := &recordingTxAuditAppender{}
	admin, err := identity.NewAccountAdminService(ctx.DB, ctx.Backend, p2.users,
		recorder, accountRecoveryCredKey,
		identity.WithAccountAdminClock(ctx.Clock.Now),
		identity.WithAccountAdminIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAccountAdminService: %v", err)
	}
	bootstrap, err := identity.NewBootstrapService(
		ctx.DB, ctx.Backend,
		p2.users, p2.service.Sessions(), p2.service.Hasher(),
		nil, recorder, accountRecoveryCredKey,
		identity.WithBootstrapClock(ctx.Clock.Now),
		identity.WithBootstrapIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewBootstrapService: %v", err)
	}
	return &accountRecoveryFixture{p2: p2, admin: admin, bootstrap: bootstrap, audit: recorder}
}

// createRecoveryUser registers a user with a real password hash.
func createRecoveryUser(t *testing.T, f *accountRecoveryFixture, email string) identity.User {
	t.Helper()
	hash, err := f.p2.service.Hasher().Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err := f.p2.users.Create(context.Background(), email, "Suite User", hash)
	if err != nil {
		t.Fatalf("Create user %s: %v", email, err)
	}
	return user
}

func accountRecoveryRevokesSessions(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")
	if target.IsInstanceAdministrator {
		t.Fatal("target must not be an instance administrator (P7-008 recovers any account)")
	}
	_, rawSessionID, err := f.p2.service.Sessions().Create(bg, target.ID)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	issued, err := f.admin.IssueAccountRecoveryCredential(bg, administrator.ID, target.ID)
	if err != nil {
		t.Fatalf("IssueAccountRecoveryCredential: %v", err)
	}
	consumed, err := f.bootstrap.ConsumeRecoveryCredential(bg, issued.RecoveryCredential)
	if err != nil {
		t.Fatalf("ConsumeRecoveryCredential: %v", err)
	}
	if consumed.User.ID != target.ID {
		t.Fatalf("consumed user = %q, want %q", consumed.User.ID, target.ID)
	}
	if consumed.RevokedSessions != 1 {
		t.Fatalf("revoked sessions = %d, want 1 (SEC-002: recovery revokes relevant sessions)", consumed.RevokedSessions)
	}
	if _, err := f.p2.service.Sessions().Validate(bg, rawSessionID); err == nil {
		t.Fatal("target session still validates after recovery")
	}
}

func accountRecoveryOneTimeCredential(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	issued, err := f.admin.IssueAccountRecoveryCredential(bg, administrator.ID, target.ID)
	if err != nil {
		t.Fatalf("IssueAccountRecoveryCredential: %v", err)
	}
	if _, err := f.bootstrap.ConsumeRecoveryCredential(bg, issued.RecoveryCredential); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	// One-time semantics: the consumed credential cannot be reused.
	if _, err := f.bootstrap.ConsumeRecoveryCredential(bg, issued.RecoveryCredential); !errors.Is(err, identity.ErrRecoveryCredentialNotIssued) {
		t.Fatalf("re-consume: expected ErrRecoveryCredentialNotIssued, got %v", err)
	}
}

func accountRecoveryRotatesPrior(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	first, err := f.admin.IssueAccountRecoveryCredential(bg, administrator.ID, target.ID)
	if err != nil {
		t.Fatalf("Issue first: %v", err)
	}
	second, err := f.admin.IssueAccountRecoveryCredential(bg, administrator.ID, target.ID)
	if err != nil {
		t.Fatalf("Issue second: %v", err)
	}
	if _, err := f.bootstrap.ConsumeRecoveryCredential(bg, first.RecoveryCredential); !errors.Is(err, identity.ErrRecoveryCredentialRotated) {
		t.Fatalf("consume rotated credential: expected ErrRecoveryCredentialRotated, got %v", err)
	}
	if _, err := f.bootstrap.ConsumeRecoveryCredential(bg, second.RecoveryCredential); err != nil {
		t.Fatalf("consume newest credential: %v", err)
	}
}

func accountRecoveryAudited(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")
	_, rawSessionID, err := f.p2.service.Sessions().Create(bg, target.ID)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	_ = rawSessionID

	issued, err := f.admin.IssueAccountRecoveryCredential(bg, administrator.ID, target.ID)
	if err != nil {
		t.Fatalf("IssueAccountRecoveryCredential: %v", err)
	}
	if _, err := f.admin.RevokeAllUserSessions(bg, administrator.ID, target.ID, identity.ReasonSecurityRevocation); err != nil {
		t.Fatalf("RevokeAllUserSessions: %v", err)
	}

	events := f.audit.snapshot()
	if len(events) != 2 {
		t.Fatalf("audit events = %d, want 2 (issuance + admin revocation)", len(events))
	}
	if events[0].Action != identity.ActionRecoveryCredentialIssued || events[1].Action != identity.ActionSessionAdminRevoked {
		t.Fatalf("audit actions = %q, %q", events[0].Action, events[1].Action)
	}
	for _, event := range events {
		if event.ActorUserID != administrator.ID {
			t.Errorf("audit actor = %q, want the administrator %q", event.ActorUserID, administrator.ID)
		}
		// OPS-004/SEC-003: the raw credential never appears in audit
		// metadata — only non-secret identifiers.
		for key, value := range event.Metadata {
			if strings.Contains(value, issued.RecoveryCredential) {
				t.Errorf("audit metadata %q leaks the raw recovery credential", key)
			}
		}
	}
	if events[1].Metadata["target_user_id"] != target.ID || events[1].Metadata["revoked_count"] != "1" {
		t.Errorf("revocation metadata = %v, want target_user_id and revoked_count=1", events[1].Metadata)
	}
}

// recoveryIssuanceHandler wraps the account recovery issuance in the shape a
// public mutation handler has behind the API-008 primitive: a non-secret
// summary, a one-time secret first response, and secret-redaction marking.
func recoveryIssuanceHandler(f *accountRecoveryFixture, administrator, target identity.User, executions *atomic.Int64) func(ctx context.Context) (idempotency.Outcome, error) {
	return func(ctx context.Context) (idempotency.Outcome, error) {
		issued, err := f.admin.IssueAccountRecoveryCredential(ctx, administrator.ID, target.ID)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		executions.Add(1)
		// The summary is canonical CJSONv1 over the closed idempotent-replay-v1
		// field set, object names in UTF-16 code-unit order (resourceId <
		// resourceType < secretRedacted), carrying the secretRedacted marker.
		return idempotency.Outcome{
			Status:  200,
			Summary: []byte(`{"resourceId":"` + target.ID + `","resourceType":"accountRecoveryCredential","secretRedacted":true}`),
			FirstResponse: []byte(`{"recoveryCredential":"` + issued.RecoveryCredential + `"` +
				`,"expiresAt":"` + issued.RecoveryExpiresAt.Format(time.RFC3339) + `"}`),
			SecretRedacted: true,
		}, nil
	}
}

func accountRecoveryConcurrentReplay(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	scope := idemScope("user:"+administrator.ID, "issueAccountRecoveryCredential", "instance")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	var executions atomic.Int64
	handler := recoveryIssuanceHandler(f, administrator, target, &executions)

	// Concurrent same-key callers single-flight: exactly one execution.
	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	results := make([]idempotency.Result, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = f.p2.idem.Do(bg, request, handler)
		}(i)
	}
	wg.Wait()
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
	}
	if executions.Load() != 1 {
		t.Fatalf("executions = %d, want exactly 1 (API-008 single-flight)", executions.Load())
	}
	replays := 0
	for _, result := range results {
		if result.Replayed {
			replays++
		}
	}
	if replays != callers-1 {
		t.Fatalf("replays = %d, want %d", replays, callers-1)
	}

	// Exactly one credential was persisted.
	var count int
	if err := ctx.DB.QueryRowContext(bg, ctx.Backend.Rebind(
		"SELECT COUNT(*) FROM bootstrap_credentials WHERE user_id = ?"), target.ID).Scan(&count); err != nil {
		t.Fatalf("count credentials: %v", err)
	}
	if count != 1 {
		t.Fatalf("persisted credentials = %d, want 1", count)
	}
}

func accountRecoveryPayloadMismatch(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	scope := idemScope("user:"+administrator.ID, "issueAccountRecoveryCredential", "instance")
	key := ctx.NextULID().String()
	var executions atomic.Int64
	handler := recoveryIssuanceHandler(f, administrator, target, &executions)
	if _, err := f.p2.idem.Do(bg, idemRequest(t, scope, key, "payload-a"), handler); err != nil {
		t.Fatalf("first Do: %v", err)
	}

	// The same scoped key with a different canonical payload hash returns
	// 409 idempotency_payload_mismatch without re-executing (API-008).
	executed := false
	_, err := f.p2.idem.Do(bg, idemRequest(t, scope, key, "payload-b"), func(ctx context.Context) (idempotency.Outcome, error) {
		executed = true
		return handler(ctx)
	})
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("error = %v, want 409 idempotency_payload_mismatch", err)
	}
	if executed {
		t.Fatal("handler executed on payload mismatch")
	}
}

func accountRecoveryExpiry(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	scope := idemScope("user:"+administrator.ID, "issueAccountRecoveryCredential", "instance")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	var executions atomic.Int64
	handler := recoveryIssuanceHandler(f, administrator, target, &executions)
	if _, err := f.p2.idem.Do(bg, request, handler); err != nil {
		t.Fatalf("first Do: %v", err)
	}

	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := f.p2.idem.Policy().ExpiryAt(keyULID)
	// One instant before the boundary still replays without re-executing.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	if _, err := f.p2.idem.Do(bg, request, handler); err != nil {
		t.Fatalf("just before expiry must replay: %v", err)
	}
	// Exactly at the boundary: 410 and NO re-execution (API-008).
	ctx.Clock.Set(expiry)
	before := executions.Load()
	_, err = f.p2.idem.Do(bg, request, handler)
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 {
		t.Fatalf("error = %v, want 410 at the expiry boundary", err)
	}
	if executions.Load() != before {
		t.Fatal("handler re-executed at expiry (API-008: expired keys are never silently re-executed)")
	}
}

func accountRecoverySecretReplayRedaction(t *testing.T, ctx *Context) {
	f := newAccountRecoveryFixture(t, ctx)
	bg := context.Background()
	administrator := createRecoveryUser(t, f, "admin@example.test")
	target := createRecoveryUser(t, f, "user@example.test")

	scope := idemScope("user:"+administrator.ID, "issueAccountRecoveryCredential", "instance")
	key := ctx.NextULID().String()
	request := idemRequest(t, scope, key, "payload")
	var executions atomic.Int64
	handler := recoveryIssuanceHandler(f, administrator, target, &executions)

	first, err := f.p2.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("first Do: %v", err)
	}
	if first.Replayed {
		t.Fatal("first execution marked as replay")
	}
	if !strings.Contains(string(first.FirstResponse), identity.BootstrapCredentialPrefix) {
		t.Fatalf("first response = %s, want the one-time raw credential", first.FirstResponse)
	}

	// The replay returns only the non-secret summary: no first response, no
	// raw credential anywhere, and the secret-redacted marker (API-008
	// secret-replay redaction).
	replay, err := f.p2.idem.Do(bg, request, handler)
	if err != nil {
		t.Fatalf("replay Do: %v", err)
	}
	if !replay.Replayed {
		t.Fatal("second Do not marked as replay")
	}
	if replay.FirstResponse != nil {
		t.Fatalf("replay leaked a first response: %s", replay.FirstResponse)
	}
	if strings.Contains(string(replay.Summary), identity.BootstrapCredentialPrefix) {
		t.Fatalf("replay summary leaks the raw credential: %s", replay.Summary)
	}
	if !replay.SecretRedacted {
		t.Fatal("replay not marked secret-redacted")
	}
	if executions.Load() != 1 {
		t.Fatalf("executions = %d, want 1 (replay never re-issues the secret)", executions.Load())
	}
}
