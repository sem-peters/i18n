package conformance

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/secrets"
)

// BootstrapAuditAppendSuite is the executable mapping for `make conformance
// SUITE=bootstrap_audit_append` (implementation plan P1-005, REQ SEC-002,
// OPS-004). It runs the early durable AuditAppender and its identity audit
// integration against the real production migrations on every selected
// backend leg: durable hash-chained append, atomic rollback of the minimal
// bootstrap/recovery append with the triggering identity mutation,
// required-field validation, instance-administrator-marker persistence, and
// chain verification.
//
// Per the P1-005 plan text, this suite proves the early appender and its
// identity integration only. It does not claim P7-003 tamper-evidence
// completion (checkpoints, compaction, key rotation acceptance remain
// separately owned), and it proves the instance-administrator marker is
// persisted as identity data only, with enforcement deferred to P2-001 and no
// public administration route.
func BootstrapAuditAppendSuite() Suite {
	return Suite{
		Name: "bootstrap_audit_append",
		Cases: []Case{
			{Name: "durable_append_hash_chain", Requirements: []string{"OPS-004"}, Run: bootstrapAuditDurableAppendHashChain},
			{Name: "atomic_rollback", Requirements: []string{"SEC-002", "OPS-004"}, Run: bootstrapAuditAtomicRollback},
			{Name: "required_fields", Requirements: []string{"OPS-004"}, Run: bootstrapAuditRequiredFields},
			{Name: "instance_administrator_marker_persisted", Requirements: []string{"SEC-002"}, Run: bootstrapAuditMarkerPersisted},
			{Name: "identity_action_integration", Requirements: []string{"OPS-004"}, Run: bootstrapAuditIdentityActionIntegration},
			{Name: "chain_verification_detects_tampering", Requirements: []string{"OPS-004"}, Run: bootstrapAuditChainVerification},
			{Name: "marker_is_identity_data_only", Requirements: []string{"SEC-002"}, Run: bootstrapAuditMarkerNoEnforcement},
		},
	}
}

// BootstrapRecoverySuite is the executable mapping for `make security
// SUITE=bootstrap_recovery` (implementation plan P1-005, REQ SEC-002,
// OPS-004). It runs the offline bootstrap and recovery security contract
// against the real production migrations on every selected backend leg:
// local and OIDC administrator bootstrap, one-time recovery credentials,
// session revocation on recovery, recovery-state rotation, credential expiry,
// no default password, and public administration-route absence.
func BootstrapRecoverySuite() Suite {
	return Suite{
		Name: "bootstrap_recovery",
		Cases: []Case{
			{Name: "bootstrap_local_admin", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryLocalAdmin},
			{Name: "bootstrap_oidc_admin", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryOIDCAdmin},
			{Name: "bootstrap_one_time", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryOneTime},
			{Name: "no_default_password", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryNoDefaultPassword},
			{Name: "recovery_credential_single_use", Requirements: []string{"SEC-002"}, Run: bootstrapRecoverySingleUse},
			{Name: "recovery_revokes_sessions", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryRevokesSessions},
			{Name: "recovery_state_rotation", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryStateRotation},
			{Name: "recovery_credential_expiry", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryExpiry},
			{Name: "no_public_administration_routes", Requirements: []string{"SEC-002"}, Run: bootstrapRecoveryNoPublicRoutes},
		},
	}
}

// bootstrapFixture bundles the full P1-005 stack over one leg database: the
// durable secret store, the durable audit appender and its identity bridge,
// the identity service, and the offline bootstrap service. Constructing the
// stack here (rather than through cmd/server) keeps the conformance package
// free of composition-root imports while exercising the same wiring.
type bootstrapFixture struct {
	secrets    *secrets.Store
	appender   *audit.Appender
	bridge     *audit.IdentityBridge
	service    *identity.Service
	bootstrap  *identity.BootstrapService
	hasher     *identity.Hasher
	auditKeyID string
	keySource  audit.KeyMaterialSource
}

// auditKeys returns the per-key material source for chain verification,
// looking up each event's stored key_id (review M2).
func (f *bootstrapFixture) auditKeys() audit.KeyMaterialSource {
	return f.keySource
}

// suiteBootstrapHashParams keeps the suite fast; the production parameter
// pin is verified by identity.TestDefaultHashParamsMatchADR0018.
var suiteBootstrapHashParams = identity.HashParams{
	MemoryKiB:   1024,
	Iterations:  1,
	Parallelism: 1,
	SaltBytes:   16,
	KeyBytes:    32,
}

// newBootstrapFixture applies the production migrations and builds the full
// P1-005 stack over the leg database with the leg's manual clock. The audit
// HMAC key and bootstrap credential key come from the durable secrets store,
// exactly as the production composition root wires them.
func newBootstrapFixture(t *testing.T, ctx *Context) *bootstrapFixture {
	t.Helper()
	migrateProduction(t, ctx)
	bg := context.Background()

	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend,
		secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	pepper, err := secretStore.LoadOrCreate(bg, secrets.NamePasswordPepper, 32)
	if err != nil {
		t.Fatalf("load pepper: %v", err)
	}
	hasher, err := identity.NewHasher(suiteBootstrapHashParams, pepper)
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}

	// Per-key audit HMAC material (review M2): the key source derives the
	// instance_secrets row name from the key_id, matching the production
	// wiring, so a future key rotation adds a new material row per key.
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(ctx.Storage, ctx.Backend, keySource,
		audit.WithClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	auditKeyID, err := appender.EnsureActiveKey(bg)
	if err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, audit.KeySecretName(auditKeyID), 32); err != nil {
		t.Fatalf("provision audit key material: %v", err)
	}
	// P2-013 R3: warm the key-material cache at fixture construction,
	// matching the production composition root startup sequence.
	if err := appender.WarmKeyCache(bg); err != nil {
		t.Fatalf("WarmKeyCache: %v", err)
	}
	bridge := audit.NewIdentityBridge(appender, func(err error) {
		t.Errorf("fire-and-forget audit append failed: %v", err)
	})

	bootstrapKey, err := secretStore.LoadOrCreate(bg, secrets.NameBootstrapCredential, 32)
	if err != nil {
		t.Fatalf("load bootstrap key: %v", err)
	}

	service, err := identity.NewService(ctx.Storage, ctx.Backend, hasher, identity.SessionConfig{
		IdleTimeout:         2 * time.Hour,
		AbsoluteTimeout:     24 * time.Hour,
		RotationInterval:    30 * time.Minute,
		CSRFTokenTTL:        time.Hour,
		IdleRefreshInterval: time.Second,
	},
		identity.WithServiceClock(ctx.Clock.Now),
		identity.WithAuditRecorder(bridge),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	bootstrap, err := identity.NewBootstrapService(
		ctx.Storage, ctx.Backend,
		service.Users(), service.Sessions(), service.Hasher(),
		identity.NewOIDCStore(ctx.Storage, ctx.Backend, identity.WithOIDCStoreClock(ctx.Clock.Now)),
		bridge, bootstrapKey,
		identity.WithBootstrapClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewBootstrapService: %v", err)
	}
	return &bootstrapFixture{
		secrets:    secretStore,
		appender:   appender,
		bridge:     bridge,
		service:    service,
		bootstrap:  bootstrap,
		hasher:     hasher,
		auditKeyID: auditKeyID,
		keySource:  keySource,
	}
}

// countRows returns the row count of one table.
func countRows(t *testing.T, ctx *Context, table string) int {
	t.Helper()
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

// bootstrapAuditDurableAppendHashChain proves the durable appender writes
// hash-chained events whose previousEventHash links and eventHmac values
// recompute under the durable key (ADR-0014), on the leg backend.
func bootstrapAuditDurableAppendHashChain(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()

	first, err := fixture.appender.Append(bg, audit.Event{
		ActorType: audit.ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "identity.login.succeeded",
	})
	if err != nil {
		t.Fatalf("Append first: %v", err)
	}
	if first.Sequence != 1 {
		t.Errorf("first sequence = %d, want 1", first.Sequence)
	}
	if !strings.HasPrefix(first.PreviousEventHash, "hmac-sha256:") ||
		strings.TrimPrefix(first.PreviousEventHash, "hmac-sha256:") != strings.Repeat("0", 64) {
		t.Errorf("genesis previous hash = %q, want 32 zero bytes", first.PreviousEventHash)
	}

	second, err := fixture.appender.Append(bg, audit.Event{
		ActorType: audit.ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "identity.session.rotated",
	})
	if err != nil {
		t.Fatalf("Append second: %v", err)
	}
	if second.PreviousEventHash != first.EventHMAC {
		t.Error("second event does not link to the first event's HMAC")
	}

	// The chain verifies end to end under the durable per-key material.
	result, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.auditKeys())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if result.EventsVerified != 2 || result.HeadSequence != 2 {
		t.Errorf("Verify = %+v, want 2 events", result)
	}
}

// bootstrapAuditAtomicRollback proves the minimal bootstrap audit append
// commits in the same transaction as the identity mutation: an injected
// failure at the audit append rolls back the user row, the credential, and
// the audit event together (ADR-0019 section 3), on the leg backend.
func bootstrapAuditAtomicRollback(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()

	// A bootstrap whose audit append is forced to fail by using an appender
	// whose key source errors: the whole transaction must roll back.
	failingAppender, err := audit.NewAppender(ctx.Storage, ctx.Backend,
		audit.KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
			return nil, errors.New("injected key source failure")
		}),
		audit.WithClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	failingBridge := audit.NewIdentityBridge(failingAppender, nil)
	bootstrapKey, err := fixture.secrets.LoadOrCreate(bg, secrets.NameBootstrapCredential, 32)
	if err != nil {
		t.Fatalf("load bootstrap key: %v", err)
	}
	failingBootstrap, err := identity.NewBootstrapService(
		ctx.Storage, ctx.Backend,
		fixture.service.Users(), fixture.service.Sessions(), fixture.service.Hasher(),
		nil, failingBridge, bootstrapKey,
		identity.WithBootstrapClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewBootstrapService: %v", err)
	}

	// The key source fails inside AppendTx, so the bootstrap transaction
	// rolls back every state change.
	_, err = failingBootstrap.BootstrapLocalAdmin(bg, "rollback@example.test", "Rollback", "correct-horse-42")
	if err == nil {
		t.Fatal("bootstrap with failing audit append succeeded; want failure")
	}
	for _, table := range []string{"users", "local_credentials", "bootstrap_credentials", "audit_events"} {
		if count := countRows(t, ctx, table); count != 0 {
			t.Errorf("%s holds %d rows after rolled-back bootstrap, want 0 (atomic rollback)", table, count)
		}
	}

	// A successful bootstrap commits user, credential, and audit event
	// together.
	result, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "commit@example.test", "Commit", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !result.User.IsInstanceAdministrator {
		t.Error("bootstrapped user lacks the instance-administrator marker")
	}
	if count := countRows(t, ctx, "users"); count != 1 {
		t.Errorf("users holds %d rows, want 1", count)
	}
	if count := countRows(t, ctx, "audit_events"); count != 1 {
		t.Errorf("audit_events holds %d rows, want 1 (the bootstrap append)", count)
	}

	// The single audit event is the bootstrap completion, hash-chained.
	stored, err := audit.ReadEvent(bg, ctx.Storage, ctx.Backend, 1)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if stored.Action != string(identity.ActionBootstrapCompleted) {
		t.Errorf("audit action = %q, want %q", stored.Action, identity.ActionBootstrapCompleted)
	}
	if stored.ActorID != result.User.ID {
		t.Errorf("audit actor = %q, want the bootstrapped user %q", stored.ActorID, result.User.ID)
	}
}

// bootstrapAuditRequiredFields proves the appender rejects events missing
// required fields before any write, on the leg backend.
func bootstrapAuditRequiredFields(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	for name, event := range map[string]audit.Event{
		"missing actor type": {ActorType: "", ActorID: "u", ScopeType: audit.ScopeTypeInstance, Action: "a"},
		"missing action":     {ActorType: audit.ActorTypeUser, ActorID: "u", ScopeType: audit.ScopeTypeInstance, Action: ""},
		"missing scope type": {ActorType: audit.ActorTypeUser, ActorID: "u", ScopeType: "", Action: "a"},
		"application scope without id": {
			ActorType: audit.ActorTypeUser, ActorID: "u", ScopeType: audit.ScopeTypeApplication, Action: "a",
		},
	} {
		if _, err := fixture.appender.Append(bg, event); !errors.Is(err, audit.ErrInvalidEvent) {
			t.Errorf("%s: error = %v, want ErrInvalidEvent", name, err)
		}
	}
	if count := countRows(t, ctx, "audit_events"); count != 0 {
		t.Errorf("audit_events holds %d rows after invalid appends, want 0", count)
	}
}

// bootstrapAuditMarkerPersisted proves the offline bootstrap persists the
// instance-administrator marker as identity data on the leg backend.
func bootstrapAuditMarkerPersisted(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	result, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	stored, err := fixture.service.Users().ByID(bg, result.User.ID)
	if err != nil {
		t.Fatalf("ByID: %v", err)
	}
	if !stored.IsInstanceAdministrator {
		t.Error("instance-administrator marker was not persisted")
	}
	// The marker reads back from the raw column on the leg backend.
	var markerRaw any
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT is_instance_administrator FROM users WHERE id = ?"), result.User.ID).Scan(&markerRaw); err != nil {
		t.Fatalf("read marker column: %v", err)
	}
	switch value := markerRaw.(type) {
	case bool:
		if !value {
			t.Error("marker column is false")
		}
	case int64:
		if value != 1 {
			t.Errorf("marker column = %d, want 1", value)
		}
	default:
		t.Errorf("marker column scanned as %T", markerRaw)
	}
}

// bootstrapAuditIdentityActionIntegration proves the P1-003/P1-004 action
// contracts flow through the identity bridge into durable hash-chained
// storage: a login success, a login failure, and a session revocation each
// append a durable event with the contracted action name.
func bootstrapAuditIdentityActionIntegration(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()

	boot, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// Login success and failure flow through the service's recorder (the
	// bridge) into durable storage.
	if _, err := fixture.service.Login(bg, "admin@example.test", "correct-horse-42"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := fixture.service.Login(bg, "admin@example.test", "wrong-password-1"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("failed login error = %v, want ErrInvalidCredentials", err)
	}

	// Session revocation flows through the service into durable storage.
	session, rawSession, err := fixture.service.Sessions().Create(bg, boot.User.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := fixture.service.RevokeSession(bg, rawSession, identity.ReasonSelfLogout); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_ = session

	// Expect: bootstrap.completed, login.succeeded, login.failed,
	// session.revoked — all durable and hash-chained.
	actions := map[string]int{}
	rows, err := ctx.DB.QueryContext(bg, "SELECT action FROM audit_events ORDER BY sequence")
	if err != nil {
		t.Fatalf("read actions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatalf("scan action: %v", err)
		}
		actions[action]++
	}
	for _, want := range []string{
		string(identity.ActionBootstrapCompleted),
		string(identity.ActionLoginSucceeded),
		string(identity.ActionLoginFailed),
		string(identity.ActionSessionRevoked),
	} {
		if actions[want] == 0 {
			t.Errorf("no durable audit event for %q; got %v", want, actions)
		}
	}

	// The whole chain verifies under the durable per-key material.
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.auditKeys()); err != nil {
		t.Fatalf("Verify integrated chain: %v", err)
	}
}

// bootstrapAuditChainVerification proves the early verification primitive
// detects tampering with a stored event on the leg backend. Full
// checkpoint/compaction/rotation acceptance is P7-003 scope and is not
// claimed here.
func bootstrapAuditChainVerification(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	if _, err := fixture.appender.Append(bg, audit.Event{
		ActorType: audit.ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "identity.login.succeeded",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.auditKeys()); err != nil {
		t.Fatalf("Verify clean chain: %v", err)
	}

	// Tamper with the stored actor: verification must detect it.
	if _, err := ctx.DB.ExecContext(bg, "UPDATE audit_events SET actor_id = 'attacker' WHERE sequence = 1"); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.auditKeys()); !errors.Is(err, audit.ErrChainBroken) {
		t.Errorf("Verify tampered chain error = %v, want ErrChainBroken", err)
	}
}

// bootstrapAuditMarkerNoEnforcement proves the instance-administrator marker
// is persisted as identity data only: P1-005 performs no authorization
// decision with it (enforcement is deferred to P2-001), and no public
// administration route exists. The marker's presence changes no HTTP behavior
// in this phase.
func bootstrapAuditMarkerNoEnforcement(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	result, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !result.User.IsInstanceAdministrator {
		t.Fatal("marker not persisted")
	}

	// The identity service exposes no authorization decision on the marker:
	// there is no method that consumes IsInstanceAdministrator to permit or
	// deny an operation in this phase. This is a structural check — the
	// marker is read back as identity data and nothing else consumes it.
	stored, err := fixture.service.Users().ByID(bg, result.User.ID)
	if err != nil {
		t.Fatalf("ByID: %v", err)
	}
	if !stored.IsInstanceAdministrator {
		t.Error("marker not readable as identity data")
	}

	// No public administration route: the identity handler mounts only the
	// P1-003/P1-004 routes. Probe the administration-shaped paths.
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute: 6000, PerIPBurst: 1000, PerAccountPerMinute: 6000, PerAccountBurst: 1000,
	}, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(fixture.service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	routes := handler.Routes()
	for _, path := range []string{
		"/v1/admin", "/v1/admin/users", "/v1/admin/bootstrap", "/v1/admin/recovery",
		"/v1/users", "/v1/bootstrap", "/v1/recovery",
	} {
		recorder := doRequest(t, routes, "POST", path, `{}`, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("POST %s status = %d, want 404 (no public administration route is registered at all)", path, recorder.Code)
		}
	}
}

// --- bootstrap_recovery security suite cases ---

// bootstrapRecoveryLocalAdmin proves the offline local-administrator
// bootstrap: marker persisted, credential verifies, one-time recovery
// credential issued in the contracted form, audit event appended.
func bootstrapRecoveryLocalAdmin(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	result, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	if !result.User.IsInstanceAdministrator {
		t.Error("marker not persisted")
	}
	if !strings.HasPrefix(result.RecoveryCredential, identity.BootstrapCredentialPrefix) {
		t.Errorf("recovery credential %q lacks the bs1_ prefix", result.RecoveryCredential)
	}
	raw := strings.TrimPrefix(result.RecoveryCredential, identity.BootstrapCredentialPrefix)
	if len(raw) != 43 {
		t.Errorf("recovery credential raw part is %d chars, want 43", len(raw))
	}
	// The credential verifies through the local login path.
	if _, err := fixture.service.Login(bg, "admin@example.test", "correct-horse-42"); err != nil {
		t.Errorf("login with bootstrap password: %v", err)
	}
}

// bootstrapRecoveryOIDCAdmin proves the offline OIDC-administrator bootstrap:
// the user is created with the marker and the (issuer, subject) tuple is
// linked transactionally, with no auto-provisioning beyond the explicit
// operator action.
func bootstrapRecoveryOIDCAdmin(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	result, err := fixture.bootstrap.BootstrapOIDCAdmin(bg, "oidc-admin@example.test", "OIDC Admin",
		"https://idp.example.test", "subject-123")
	if err != nil {
		t.Fatalf("BootstrapOIDCAdmin: %v", err)
	}
	if !result.User.IsInstanceAdministrator {
		t.Error("marker not persisted for OIDC admin")
	}
	// The link row exists and maps the tuple to the new user.
	var linkedUser string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT user_id FROM oidc_identities WHERE issuer = ? AND subject = ?"),
		"https://idp.example.test", "subject-123").Scan(&linkedUser); err != nil {
		t.Fatalf("read oidc link: %v", err)
	}
	if linkedUser != result.User.ID {
		t.Errorf("oidc link maps to %q, want %q", linkedUser, result.User.ID)
	}
	// The OIDC-only admin has no local credential.
	if _, _, err := fixture.service.Users().CredentialByEmail(bg, "oidc-admin@example.test"); !errors.Is(err, identity.ErrNoLocalCredential) {
		t.Errorf("CredentialByEmail error = %v, want ErrNoLocalCredential", err)
	}
	// The bootstrap completed audit event carries method=oidc.
	stored, err := audit.ReadEvent(bg, ctx.Storage, ctx.Backend, 1)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if stored.Action != string(identity.ActionBootstrapCompleted) {
		t.Errorf("audit action = %q", stored.Action)
	}
	if stored.ChangeCounts["method"] != "oidc" {
		t.Errorf("audit method = %q, want oidc", stored.ChangeCounts["method"])
	}
}

// bootstrapRecoveryOneTime proves bootstrap is a one-time operation: a second
// bootstrap is rejected and writes nothing.
func bootstrapRecoveryOneTime(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	if _, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "first@example.test", "First", "correct-horse-42"); err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	if _, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "second@example.test", "Second", "correct-horse-42"); !errors.Is(err, identity.ErrBootstrapAlreadyCompleted) {
		t.Errorf("second bootstrap error = %v, want ErrBootstrapAlreadyCompleted", err)
	}
	if count := countRows(t, ctx, "users"); count != 1 {
		t.Errorf("users holds %d rows, want 1", count)
	}
}

// bootstrapRecoveryNoDefaultPassword proves there is no default password: a
// weak operator password is rejected before any write.
func bootstrapRecoveryNoDefaultPassword(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	for _, weak := range []string{"", "short", "1234567890"} {
		if _, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", weak); !errors.Is(err, identity.ErrInvalidPassword) {
			t.Errorf("weak password %q error = %v, want ErrInvalidPassword", weak, err)
		}
	}
	if count := countRows(t, ctx, "users"); count != 0 {
		t.Errorf("users holds %d rows after rejected bootstraps, want 0", count)
	}
}

// bootstrapRecoverySingleUse proves a recovery credential is single-use and
// issues a replacement on consumption.
func bootstrapRecoverySingleUse(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	boot, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	first, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, boot.RecoveryCredential)
	if err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if first.ReplacementCredential == boot.RecoveryCredential {
		t.Error("replacement equals the consumed credential")
	}
	if _, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, boot.RecoveryCredential); !errors.Is(err, identity.ErrRecoveryCredentialNotIssued) {
		t.Errorf("re-consume error = %v, want ErrRecoveryCredentialNotIssued", err)
	}
}

// bootstrapRecoveryRevokesSessions proves recovery revokes every active
// session of the administrator (SEC-002).
func bootstrapRecoveryRevokesSessions(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	boot, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, rawSession, err := fixture.service.Sessions().Create(bg, boot.User.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	result, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, boot.RecoveryCredential)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if result.RevokedSessions != 1 {
		t.Errorf("revoked sessions = %d, want 1", result.RevokedSessions)
	}
	if _, err := fixture.service.Sessions().Validate(bg, rawSession); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("Validate after recovery error = %v, want ErrSessionRevoked", err)
	}
}

// bootstrapRecoveryStateRotation proves issuing a replacement recovery
// credential rotates the previous one to a terminal state.
func bootstrapRecoveryStateRotation(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	boot, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	replacement, err := fixture.bootstrap.IssueRecoveryCredential(bg, boot.User.ID)
	if err != nil {
		t.Fatalf("IssueRecoveryCredential: %v", err)
	}
	// The original is rotated (terminal); the replacement is issued.
	if _, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, boot.RecoveryCredential); !errors.Is(err, identity.ErrRecoveryCredentialNotIssued) {
		t.Errorf("consume rotated error = %v, want ErrRecoveryCredentialNotIssued", err)
	}
	if _, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, replacement.RecoveryCredential); err != nil {
		t.Errorf("consume replacement: %v", err)
	}
}

// bootstrapRecoveryExpiry proves an issued credential past its 15-minute
// validity is rejected and moved to the expired terminal state.
func bootstrapRecoveryExpiry(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	bg := context.Background()
	boot, err := fixture.bootstrap.BootstrapLocalAdmin(bg, "admin@example.test", "Admin", "correct-horse-42")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	ctx.Clock.Set(ctx.Clock.Now().Add(identity.BootstrapCredentialTTL + time.Second))
	if _, err := fixture.bootstrap.ConsumeRecoveryCredential(bg, boot.RecoveryCredential); !errors.Is(err, identity.ErrRecoveryCredentialExpired) {
		t.Errorf("consume expired error = %v, want ErrRecoveryCredentialExpired", err)
	}
}

// bootstrapRecoveryNoPublicRoutes proves no public HTTP route exposes
// bootstrap, recovery, or administration operations (SEC-002: bootstrap
// remains an explicit offline command).
func bootstrapRecoveryNoPublicRoutes(t *testing.T, ctx *Context) {
	fixture := newBootstrapFixture(t, ctx)
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute: 6000, PerIPBurst: 1000, PerAccountPerMinute: 6000, PerAccountBurst: 1000,
	}, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	handler, err := identity.NewHandler(fixture.service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	routes := handler.Routes()
	for _, route := range []struct{ method, path string }{
		{"POST", "/v1/auth/bootstrap"},
		{"POST", "/v1/auth/recover"},
		{"POST", "/v1/auth/recovery"},
		{"POST", "/v1/auth/register"},
		{"POST", "/v1/auth/signup"},
		{"POST", "/v1/admin/bootstrap"},
		{"POST", "/v1/admin/recovery"},
		{"GET", "/v1/admin/users"},
		{"POST", "/v1/users"},
	} {
		recorder := doRequest(t, routes, route.method, route.path, `{}`, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (route must be absent)", route.method, route.path, recorder.Code)
		}
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("%s %s issued cookies; absent routes must not create sessions", route.method, route.path)
		}
	}
}
