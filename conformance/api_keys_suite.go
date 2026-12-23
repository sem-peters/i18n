package conformance

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// APIKeysSuite is the executable mapping for `make conformance SUITE=api_keys`
// and `make security SUITE=api_keys` (implementation plan P2-004, REQ AUTH-004,
// AUTH-007, AUTH-008, API-008). It runs the P2-004 APIKeyService — the
// safeguarded public surface for application-owned API keys and their grants —
// against the real production migrations on every selected backend leg:
// secret lifecycle (256-bit entropy, keyed-hash-only storage, one-time
// display), expiration, disable/revoke, rotation overlap, last-used metadata,
// role and direct-grant assignment with immediate enforcement, revocation,
// creator departure, management authorization, durable audit, and the API-008
// contract (concurrent single-flight replay, payload-mismatch 409, expiry 410,
// and secret-replay redaction).
func APIKeysSuite() Suite {
	return Suite{
		Name: "api_keys",
		Cases: []Case{
			{Name: "secret_lifecycle", Requirements: []string{"AUTH-008"}, Run: apiKeysSecretLifecycle},
			{Name: "secret_replay_redaction", Requirements: []string{"API-008", "AUTH-008"}, Run: apiKeysSecretReplayRedaction},
			{Name: "expiration", Requirements: []string{"AUTH-008"}, Run: apiKeysExpiration},
			{Name: "disable_revoke", Requirements: []string{"AUTH-008"}, Run: apiKeysDisableRevoke},
			{Name: "rotation_overlap", Requirements: []string{"AUTH-008"}, Run: apiKeysRotationOverlap},
			{Name: "last_used_metadata", Requirements: []string{"AUTH-008"}, Run: apiKeysLastUsedMetadata},
			{Name: "role_assignment", Requirements: []string{"AUTH-004"}, Run: apiKeysRoleAssignment},
			{Name: "direct_grant", Requirements: []string{"AUTH-004"}, Run: apiKeysDirectGrant},
			{Name: "revocation_immediate", Requirements: []string{"AUTH-004", "AUTH-008"}, Run: apiKeysRevocationImmediate},
			{Name: "key_state_enforced_at_authorization", Requirements: []string{"AUTH-008", "AUTH-004", "AUTH-007"}, Run: apiKeysKeyStateEnforcedAtAuthorization},
			{Name: "creator_departure", Requirements: []string{"AUTH-007"}, Run: apiKeysCreatorDeparture},
			{Name: "management_authorization", Requirements: []string{"AUTH-007", "AUTH-005"}, Run: apiKeysManagementAuthorization},
			{Name: "audited", Requirements: []string{"AUTH-007", "OPS-004"}, Run: apiKeysAudited},
			{Name: "concurrent_replay", Requirements: []string{"API-008"}, Run: apiKeysConcurrentReplay},
			{Name: "payload_mismatch", Requirements: []string{"API-008"}, Run: apiKeysPayloadMismatch},
			{Name: "expiry", Requirements: []string{"API-008"}, Run: apiKeysExpiry},
			{Name: "recorded_failure_replay", Requirements: []string{"API-008"}, Run: apiKeysRecordedFailureReplay},
		},
	}
}

// apiKeysSecretLifecycle proves AUTH-008 entropy, keyed-hash-only storage, and
// one-time display: the created secret carries 256 bits of randomness in the
// recognized format, only its keyed hash is persisted, and the raw secret
// appears in the one-time first response but nowhere in durable state.
func apiKeysSecretLifecycle(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	result, first := fixture.createKey(t, ctx, admin, "acme", "deploy")
	if result.Status != 201 || result.Replayed {
		t.Fatalf("CreateAPIKey = %+v, want first-execution 201", result)
	}
	secret, _ := first["secret"].(string)
	keyID, _ := first["id"].(string)
	if !strings.HasPrefix(secret, domain.APIKeySecretPrefix) {
		t.Fatalf("secret %q lacks the recognized prefix", secret)
	}
	// 256 bits of randomness: prefix + 43 base64url characters.
	if len(strings.TrimPrefix(secret, domain.APIKeySecretPrefix)) != 43 {
		t.Errorf("secret entropy form = %d base64url chars, want 43 (256 bits)", len(strings.TrimPrefix(secret, domain.APIKeySecretPrefix)))
	}

	// Only the keyed hash is persisted; the raw secret is nowhere in the row.
	var storedHash, storedPrefix string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT key_hash, key_prefix FROM application_api_keys WHERE id = ?"), keyID).
		Scan(&storedHash, &storedPrefix); err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if storedHash == secret || strings.Contains(storedHash, secret) || strings.Contains(storedPrefix, secret) {
		t.Fatal("raw secret leaked into a stored column")
	}
	if storedHash != domain.HashAPIKeySecret(fixture.apiKeyHMAC, secret) {
		t.Error("stored hash is not the keyed HMAC of the returned secret")
	}
	// The stored summary is non-secret and marked secretRedacted.
	summary := decodeAPIKeySummary(t, result.Summary)
	if summary["secretRedacted"] != true {
		t.Errorf("summary secretRedacted = %v, want true", summary["secretRedacted"])
	}
	if strings.Contains(string(result.Summary), secret) {
		t.Fatal("stored summary contains the raw secret")
	}
}

// apiKeysSecretReplayRedaction proves API-008: a replay of a secret-producing
// creation returns only the non-secret status and metadata and never a
// reusable secret — neither in the first response nor in the summary.
func apiKeysSecretReplayRedaction(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	key := ctx.NextULID().String()

	first, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	secret, _ := decodeAPIKeyFirstResponse(t, first.FirstResponse)["secret"].(string)
	if secret == "" {
		t.Fatal("first response carried no secret")
	}

	// Replay with the same ULID: original status, non-secret summary, and NO
	// first response (the secret is never returned again).
	replayed, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", "")
	if err != nil {
		t.Fatalf("replay CreateAPIKey: %v", err)
	}
	if !replayed.Replayed || replayed.Status != 201 {
		t.Errorf("replay = %+v, want replayed 201", replayed)
	}
	if len(replayed.FirstResponse) != 0 {
		t.Errorf("replay FirstResponse = %q, want empty (never a reusable secret)", replayed.FirstResponse)
	}
	if strings.Contains(string(replayed.Summary), secret) {
		t.Fatal("replay summary contains the raw secret")
	}
	if decodeAPIKeySummary(t, replayed.Summary)["secretRedacted"] != true {
		t.Error("replay summary lacks secretRedacted:true")
	}

	// The durable idempotency record itself stores no secret material.
	var storedSummary string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT summary FROM idempotency_records WHERE idempotency_key = ?"), key).
		Scan(&storedSummary); err != nil {
		t.Fatalf("read idempotency record: %v", err)
	}
	if strings.Contains(storedSummary, secret) {
		t.Fatal("durable idempotency record contains the raw secret")
	}
}

// apiKeysExpiration proves AUTH-008 optional expiration: a key past its
// expires_at no longer authenticates.
func apiKeysExpiration(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	expires := ctx.Clock.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	result, err := fixture.service.CreateAPIKey(bg, admin, "acme", ctx.NextULID().String(), "expiring", expires)
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	first := decodeAPIKeyFirstResponse(t, result.FirstResponse)
	secret, _ := first["secret"].(string)
	if _, err := fixture.authenticate(t, secret); err != nil {
		t.Fatalf("Authenticate before expiry: %v", err)
	}
	// Advance past the expiration boundary.
	ctx.Clock.Advance(2 * time.Hour)
	if _, err := fixture.authenticate(t, secret); !errors.Is(err, domain.ErrAPIKeyExpired) {
		t.Errorf("Authenticate after expiry = %v, want ErrAPIKeyExpired", err)
	}
}

// apiKeysDisableRevoke proves AUTH-008 disable/revoke through the service:
// a disabled key stops authenticating and re-enables; a revoked key is
// permanently dead.
func apiKeysDisableRevoke(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "lifecycle")
	keyID, _ := first["id"].(string)
	secret, _ := first["secret"].(string)

	if _, err := fixture.service.DisableAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("DisableAPIKey: %v", err)
	}
	if _, err := fixture.authenticate(t, secret); !errors.Is(err, domain.ErrAPIKeyDisabled) {
		t.Errorf("Authenticate while disabled = %v, want ErrAPIKeyDisabled", err)
	}
	if _, err := fixture.service.EnableAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("EnableAPIKey: %v", err)
	}
	if _, err := fixture.authenticate(t, secret); err != nil {
		t.Errorf("Authenticate after enable = %v, want success", err)
	}
	if _, err := fixture.service.RevokeAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := fixture.authenticate(t, secret); !errors.Is(err, domain.ErrAPIKeyRevoked) {
		t.Errorf("Authenticate after revoke = %v, want ErrAPIKeyRevoked", err)
	}
	// Revocation is permanent: re-enable is refused with a recorded 409
	// conflict outcome (domain-state outcomes are recorded so a retry replays
	// them), and the key still does not authenticate.
	enableResult, err := fixture.service.EnableAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID)
	if err != nil {
		t.Fatalf("EnableAPIKey after revoke returned error channel: %v", err)
	}
	if enableResult.Status != 409 {
		t.Errorf("EnableAPIKey after revoke status = %d, want recorded 409", enableResult.Status)
	}
	if _, err := fixture.authenticate(t, secret); !errors.Is(err, domain.ErrAPIKeyRevoked) {
		t.Errorf("Authenticate after refused re-enable = %v, want ErrAPIKeyRevoked", err)
	}
}

// apiKeysRotationOverlap proves AUTH-008 audited rotation with the configured
// overlap: during the overlap both the previous and new secrets authenticate;
// after it only the new secret does; and the rotation is audited.
func apiKeysRotationOverlap(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "rotate")
	keyID, _ := first["id"].(string)
	oldSecret, _ := first["secret"].(string)

	rotated, err := fixture.service.RotateAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID)
	if err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	if rotated.Status != 200 || rotated.Replayed {
		t.Fatalf("RotateAPIKey = %+v, want first-execution 200", rotated)
	}
	newSecret, _ := decodeAPIKeyFirstResponse(t, rotated.FirstResponse)["secret"].(string)
	if newSecret == "" || newSecret == oldSecret {
		t.Fatalf("rotated secret = %q, want a fresh secret", newSecret)
	}
	if strings.Contains(string(rotated.Summary), newSecret) {
		t.Fatal("rotate summary contains the new secret")
	}

	// During the overlap both secrets authenticate.
	if _, err := fixture.authenticate(t, oldSecret); err != nil {
		t.Errorf("old secret during overlap = %v, want success", err)
	}
	if _, err := fixture.authenticate(t, newSecret); err != nil {
		t.Errorf("new secret during overlap = %v, want success", err)
	}
	// After the configured 5-minute overlap only the new secret authenticates.
	ctx.Clock.Advance(5*time.Minute + time.Second)
	if _, err := fixture.authenticate(t, oldSecret); !errors.Is(err, domain.ErrAPIKeyExpired) {
		t.Errorf("old secret after overlap = %v, want ErrAPIKeyExpired", err)
	}
	if _, err := fixture.authenticate(t, newSecret); err != nil {
		t.Errorf("new secret after overlap = %v, want success", err)
	}

	// Creation and rotation were each audited exactly once.
	actions := auditActions(fixture.auditEvents(t, ctx))
	if countAction(actions, string(access.ActionAPIKeyCreated)) != 1 || countAction(actions, string(access.ActionAPIKeyRotated)) != 1 {
		t.Errorf("audit actions = %v, want one created and one rotated", actions)
	}
}

// apiKeysLastUsedMetadata proves AUTH-008 last-used metadata: a fresh key has
// no last-used instant, and a successful authentication records it.
func apiKeysLastUsedMetadata(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "lastused")
	keyID, _ := first["id"].(string)
	secret, _ := first["secret"].(string)

	stored, err := fixture.apiKeys.Get(bg, application.ID, keyID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.LastUsedAt != nil {
		t.Fatalf("fresh key LastUsedAt = %v, want nil", stored.LastUsedAt)
	}
	if _, err := fixture.authenticate(t, secret); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	stored, err = fixture.apiKeys.Get(bg, application.ID, keyID)
	if err != nil {
		t.Fatalf("Get after auth: %v", err)
	}
	if stored.LastUsedAt == nil {
		t.Error("last-used metadata was not recorded on successful authentication")
	}
}

// apiKeysRoleAssignment proves AUTH-004: an API key can receive a reusable
// role, gains the role's scopes immediately through the engine, and loses them
// on unassignment.
func apiKeysRoleAssignment(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	fixture.createRole(t, application.ID, "viewer", "viewer")

	_, first := fixture.createKey(t, ctx, admin, "acme", "roled")
	keyID, _ := first["id"].(string)
	subject := fixture.apiKeySubject(keyID)
	read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	requireDenied(t, fixture.authorize(t, read), "api key before role assignment")
	if _, err := fixture.service.AssignAPIKeyRole(bg, admin, "acme", ctx.NextULID().String(), keyID, "viewer"); err != nil {
		t.Fatalf("AssignAPIKeyRole: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "api key after role assignment (immediate)")
	// Read does not imply write.
	write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
	requireDenied(t, fixture.authorize(t, write), "api key content.write (read does not imply write)")

	if _, err := fixture.service.UnassignAPIKeyRole(bg, admin, "acme", ctx.NextULID().String(), keyID, "viewer"); err != nil {
		t.Fatalf("UnassignAPIKeyRole: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "api key after role unassignment (immediate)")
}

// apiKeysDirectGrant proves AUTH-004: an API key can receive a direct scoped
// grant independent of any role, effective immediately.
func apiKeysDirectGrant(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "direct")
	keyID, _ := first["id"].(string)
	subject := fixture.apiKeySubject(keyID)
	audit := authz.Request{Subject: subject, Action: authz.ActionAuditRead, ApplicationID: application.ID}

	requireDenied(t, fixture.authorize(t, audit), "api key before direct grant")
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeAuditRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, audit), "api key after direct grant (immediate)")
}

// apiKeysRevocationImmediate proves AUTH-004/AUTH-008 immediate revocation
// enforcement through cache invalidation: revoking a direct grant or
// unassigning a role flips a prior allow to deny on the very next evaluation
// with a warm decision-input cache.
func apiKeysRevocationImmediate(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, true)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "revoke")
	keyID, _ := first["id"].(string)
	subject := fixture.apiKeySubject(keyID)
	read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect: %v", err)
	}
	requireAllowed(t, fixture.authorize(t, read), "api key after grant (primes the cache)")

	if _, err := fixture.service.RevokeAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeAPIKeyDirect: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "api key after revoke (immediate despite warm cache)")
}

// apiKeysCreatorDeparture proves AUTH-007: an API key belongs to the
// application, not its creator, so the key and its grants remain stable and
// usable when the creator leaves.
func apiKeysCreatorDeparture(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "stable")
	keyID, _ := first["id"].(string)
	secret, _ := first["secret"].(string)
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect: %v", err)
	}

	// Remove the creator from the instance user directory entirely.
	if _, err := ctx.DB.ExecContext(bg, ctx.Rebind("DELETE FROM users WHERE id = ?"), admin.ID); err != nil {
		t.Fatalf("delete creator: %v", err)
	}

	// The key still authenticates and still holds its grant.
	if _, err := fixture.authenticate(t, secret); err != nil {
		t.Errorf("Authenticate after creator departure = %v, want success", err)
	}
	scopes, err := fixture.apiKeys.ListEffectiveScopesForAPIKey(bg, application.ID, keyID)
	if err != nil || len(scopes) != 1 || scopes[0] != domain.ScopeContentRead {
		t.Errorf("scopes after creator departure = %+v, %v; want [content.read]", scopes, err)
	}
}

// apiKeysManagementAuthorization proves AUTH-007/AUTH-005: API keys are
// managed only through the dedicated access.manage permission; other
// management powers and cross-application holders are denied and write nothing.
func apiKeysManagementAuthorization(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	other := fixture.createApplication(t, "other")

	holders := map[string]domain.Scope{
		"appmgr@example.test":    domain.ScopeApplicationManage,
		"structmgr@example.test": domain.ScopeStructureManage,
		"audit@example.test":     domain.ScopeAuditRead,
	}
	for email, scope := range holders {
		user := fixture.createUser(t, email)
		fixture.grant(t, application.ID, user.ID, scope)
		_, err := fixture.service.CreateAPIKey(bg, fixture.caller(user), "acme", ctx.NextULID().String(), "x", "")
		requireRejection(t, err, 403, "permission_denied")
	}

	// A caller holding access.manage only on another application is denied.
	crossUser := fixture.createUser(t, "cross@example.test")
	fixture.grant(t, other.ID, crossUser.ID, domain.ScopeAccessManage)
	_, err := fixture.service.CreateAPIKey(bg, fixture.caller(crossUser), "acme", ctx.NextULID().String(), "x", "")
	requireRejection(t, err, 403, "permission_denied")

	// The denied attempts wrote nothing.
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 0 {
		t.Errorf("api key rows = %d, %v; want 0 (denied calls write nothing)", count, err)
	}
}

// apiKeysAudited proves AUTH-007/OPS-004: creation, rotation, scope change,
// and revocation are each appended to the durable hash-chained audit log
// exactly once, atomically with the mutation.
func apiKeysAudited(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	fixture.createRole(t, application.ID, "viewer", "viewer")

	_, first := fixture.createKey(t, ctx, admin, "acme", "audited")
	keyID, _ := first["id"].(string)
	if _, err := fixture.service.RotateAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect: %v", err)
	}
	if _, err := fixture.service.AssignAPIKeyRole(bg, admin, "acme", ctx.NextULID().String(), keyID, "viewer"); err != nil {
		t.Fatalf("AssignAPIKeyRole: %v", err)
	}
	if _, err := fixture.service.RevokeAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("RevokeAPIKeyDirect: %v", err)
	}
	if _, err := fixture.service.RevokeAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	actions := auditActions(fixture.auditEvents(t, ctx))
	for _, action := range []string{
		string(access.ActionAPIKeyCreated),
		string(access.ActionAPIKeyRotated),
		string(access.ActionAPIKeyGrantIssued),
		string(access.ActionAPIKeyRoleAssigned),
		string(access.ActionAPIKeyGrantRevoked),
		string(access.ActionAPIKeyRevoked),
	} {
		if countAction(actions, action) != 1 {
			t.Errorf("audit action %q count = %d, want exactly 1 (actions: %v)", action, countAction(actions, action), actions)
		}
	}
	fixture.verifyAuditChain(t, ctx)
}

// apiKeysConcurrentReplay proves API-008 single-flight: concurrent creations
// with one ULID execute exactly once, every other caller replays, only the
// leader's response carries the secret, and exactly one key row and one audit
// event exist.
func apiKeysConcurrentReplay(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	key := ctx.NextULID().String()

	const callers = 8
	var replays int64
	var failures int64
	var secrets int64
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			result, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", "")
			if err != nil {
				atomic.AddInt64(&failures, 1)
				t.Errorf("CreateAPIKey: %v", err)
				return
			}
			if result.Replayed {
				atomic.AddInt64(&replays, 1)
			}
			if len(result.FirstResponse) != 0 {
				atomic.AddInt64(&secrets, 1)
			}
		}()
	}
	wg.Wait()
	if failures != 0 {
		t.Errorf("failures = %d", failures)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d (exactly one leader execution)", replays, callers-1)
	}
	if secrets != 1 {
		t.Errorf("first responses carrying a secret = %d, want exactly 1 (the leader)", secrets)
	}
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
		t.Errorf("api key rows = %d, %v; want exactly 1 (single-flight)", count, err)
	}
	if events := fixture.auditEvents(t, ctx); len(events) != 1 {
		t.Errorf("audit events = %d, want exactly 1 (replays never re-emit)", len(events))
	}
}

// apiKeysPayloadMismatch proves API-008: the same ULID with a different
// canonical payload hash returns 409 idempotency_payload_mismatch and executes
// nothing.
func apiKeysPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	key := ctx.NextULID().String()

	if _, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "first", ""); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	_, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "second", "")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
	}
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
		t.Errorf("api key rows = %d, %v; want exactly 1 (the mismatch executed nothing)", count, err)
	}
}

// apiKeysExpiry proves API-008 retention expiry: a completed key replays just
// before its retention boundary and returns 410 idempotency_key_expired at the
// boundary without re-executing.
func apiKeysExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")
	key := ctx.NextULID().String()

	if _, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", ""); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// One instant before the boundary still replays (and returns no secret).
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	replayed, err := fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", "")
	if err != nil || !replayed.Replayed {
		t.Errorf("just before expiry = %+v, %v; want replay", replayed, err)
	}
	if len(replayed.FirstResponse) != 0 {
		t.Error("near-expiry replay returned a first response (secret)")
	}
	// Exactly at the boundary: 410 without re-execution.
	ctx.Clock.Set(expiry)
	_, err = fixture.service.CreateAPIKey(bg, admin, "acme", key, "deploy", "")
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
		t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
	}
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
		t.Errorf("api key rows = %d, %v; want exactly the original 1 (no re-execution)", count, err)
	}
}

// apiKeysRecordedFailureReplay proves API-008 recorded-failure replay: a
// duplicate direct grant records a 409, and a retry of the same ULID replays
// the original outcome instead of re-executing.
func apiKeysRecordedFailureReplay(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, false)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	_, first := fixture.createKey(t, ctx, admin, "acme", "dup")
	keyID, _ := first["id"].(string)

	grantKey := ctx.NextULID().String()
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", grantKey, keyID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect: %v", err)
	}
	// A different ULID attempting the same grant records a 409 conflict.
	dup, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("duplicate GrantAPIKeyDirect returned error channel: %v", err)
	}
	if dup.Status != 409 || dup.Replayed {
		t.Fatalf("duplicate grant = %+v, want first-execution recorded 409", dup)
	}
	// Retrying the ORIGINAL grant ULID replays its original 200.
	replayed, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", grantKey, keyID, domain.ScopeContentRead)
	if err != nil {
		t.Fatalf("replay grant: %v", err)
	}
	if !replayed.Replayed || replayed.Status != 200 {
		t.Errorf("replay of the original grant = %+v, want replayed 200", replayed)
	}
	// Exactly one grant row exists (the duplicate never wrote).
	grants, err := fixture.apiKeys.ListGrantsForAPIKey(bg, application.ID, keyID)
	if err != nil || len(grants) != 1 {
		t.Errorf("grants = %+v, %v; want exactly 1", grants, err)
	}
}

// apiKeysKeyStateEnforcedAtAuthorization proves the P2-004 round-1 F1 fix at
// the authorization layer: the engine re-derives an API-key subject's scopes
// through the domain read, which filters on the key's lifecycle state, so a
// revoked, disabled, or expired key is denied even with a warm decision cache
// and even though its grant rows survive the state change. It also proves the
// round-1 tests-m6 decision: an API-key subject holding access.manage can
// administer keys, but loses that power the moment the key is revoked.
func apiKeysKeyStateEnforcedAtAuthorization(t *testing.T, ctx *Context) {
	fixture := newP2_004Fixture(t, ctx, true) // cached engine: prove warm-cache denial
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	admin := fixture.newAdmin(t, application.ID, "admin@example.test")

	// newGrantedKey creates a key, grants it content.read, and returns the key
	// ID plus a content.read request against the application.
	newGrantedKey := func(name string) (string, authz.Request) {
		_, first := fixture.createKey(t, ctx, admin, "acme", name)
		keyID, _ := first["id"].(string)
		if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), keyID, domain.ScopeContentRead); err != nil {
			t.Fatalf("GrantAPIKeyDirect %s: %v", name, err)
		}
		read := authz.Request{Subject: fixture.apiKeySubject(keyID), Action: authz.ActionContentRead, ApplicationID: application.ID}
		return keyID, read
	}

	// Revoke the KEY (its grant rows survive the state change): warm allow ->
	// revoke -> deny.
	keyID, read := newGrantedKey("revoke-state")
	requireAllowed(t, fixture.authorize(t, read), "api key after grant (primes warm cache)")
	if _, err := fixture.service.RevokeAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "api key after KEY revoke (warm cache, grant rows survive)")

	// Disable: warm allow -> disable -> deny.
	keyID, read = newGrantedKey("disable-state")
	requireAllowed(t, fixture.authorize(t, read), "api key before disable (primes warm cache)")
	if _, err := fixture.service.DisableAPIKey(bg, admin, "acme", ctx.NextULID().String(), keyID); err != nil {
		t.Fatalf("DisableAPIKey: %v", err)
	}
	requireDenied(t, fixture.authorize(t, read), "api key after disable (warm cache)")

	// Expire: warm allow -> advance the leg clock past the expiry and the
	// cache TTL -> deny on natural re-derivation. Expiry has no mutating call
	// to invalidate the cache, so the cache TTL backstop is the production
	// re-derivation trigger.
	expiresAt := ctx.Clock.Now().Add(time.Minute)
	expiringKey, _, err := fixture.apiKeys.Create(bg, application.ID, "expire-state", admin.ID, &expiresAt)
	if err != nil {
		t.Fatalf("create expiring key: %v", err)
	}
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), expiringKey.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("GrantAPIKeyDirect expiring: %v", err)
	}
	expireRead := authz.Request{Subject: fixture.apiKeySubject(expiringKey.ID), Action: authz.ActionContentRead, ApplicationID: application.ID}
	requireAllowed(t, fixture.authorize(t, expireRead), "expiring api key before expiry (primes warm cache)")
	ctx.Clock.Advance(time.Minute + authz.DefaultCacheTTL + time.Minute) // past expiry and past the cache TTL
	requireDenied(t, fixture.authorize(t, expireRead), "api key after expiry (cache-TTL re-derivation)")

	// An API-key subject holding access.manage can administer keys (round-1
	// tests-m6 decision), but revocation strips that power immediately.
	_, adminFirst := fixture.createKey(t, ctx, admin, "acme", "self-admin")
	adminKeyID, _ := adminFirst["id"].(string)
	if _, err := fixture.service.GrantAPIKeyDirect(bg, admin, "acme", ctx.NextULID().String(), adminKeyID, domain.ScopeAccessManage); err != nil {
		t.Fatalf("GrantAPIKeyDirect access.manage: %v", err)
	}
	adminSubject := fixture.apiKeySubject(adminKeyID)
	if _, err := fixture.service.CreateAPIKey(bg, adminSubject, "acme", ctx.NextULID().String(), "minted-by-key", ""); err != nil {
		t.Fatalf("active access.manage api key CreateAPIKey: %v", err)
	}
	if _, err := fixture.service.RevokeAPIKey(bg, admin, "acme", ctx.NextULID().String(), adminKeyID); err != nil {
		t.Fatalf("RevokeAPIKey self-admin: %v", err)
	}
	_, err = fixture.service.CreateAPIKey(bg, adminSubject, "acme", ctx.NextULID().String(), "minted-after-revoke", "")
	var rejection *access.RejectionError
	if !errors.As(err, &rejection) || rejection.Status != 403 {
		t.Errorf("revoked access.manage api key CreateAPIKey error = %v, want 403 permission_denied", err)
	}
}

// auditActions extracts the action strings from audit event rows.
func auditActions(events []auditEventRow) []string {
	actions := make([]string, 0, len(events))
	for _, event := range events {
		actions = append(actions, event.Action)
	}
	return actions
}

// countAction counts occurrences of one action string.
func countAction(actions []string, action string) int {
	count := 0
	for _, candidate := range actions {
		if candidate == action {
			count++
		}
	}
	return count
}
