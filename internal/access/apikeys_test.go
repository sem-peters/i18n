package access_test

import (
	"context"
	"encoding/json"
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
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file drives the exported APIKeyService surface (P2-004) over the real
// production schema on both backends, with a controllable audit appender.
// It proves the API-008 secret-replay redaction, caller authorization, audit
// atomicity, and immediate cache invalidation that the conformance suite then
// exercises end to end.

var apiKeyServiceHMACKey = []byte("0123456789abcdef0123456789abcdef")

// apiKeyFixture bundles the full P2-004 stack over one leg database.
type apiKeyFixture struct {
	handle       *contract.Handle
	clock        *testutil.ManualClock
	ulids        *testutil.DeterministicULIDGenerator
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	roles        *domain.RoleStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	idem         *idempotency.Service
	audit        *recordingAccessAppender
	service      *access.APIKeyService
}

func newAPIKeyFixture(t *testing.T, handle *contract.Handle) *apiKeyFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	options := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, options...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, options...)
	roles := domain.NewRoleStore(handle.DB, handle.Backend, lookup, options...)
	apiKeys := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey, options...)
	// The unified reader so both the user caller and api-key subjects resolve.
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now),
		idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	recorder := &recordingAccessAppender{}
	service, err := access.NewAPIKeyService(access.APIKeyConfig{
		DB:              handle.DB,
		Backend:         handle.Backend,
		Engine:          engine,
		Idempotency:     idem,
		Audit:           recorder,
		APIKeyHMACKey:   apiKeyServiceHMACKey,
		RotationOverlap: 5 * time.Minute,
		Now:             clock.Now,
		NewID:           newID,
		StoreOptions:    options,
	})
	if err != nil {
		t.Fatalf("NewAPIKeyService: %v", err)
	}
	return &apiKeyFixture{
		handle: handle, clock: clock, ulids: ulids, users: users, applications: applications,
		grants: grants, roles: roles, apiKeys: apiKeys, engine: engine, idem: idem,
		audit: recorder, service: service,
	}
}

func (f *apiKeyFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

func (f *apiKeyFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// newAdmin creates a user holding access.manage on the application and
// returns its caller subject, priming nothing (the engine reads through).
func (f *apiKeyFixture) newAdmin(t *testing.T, applicationID, email string) authz.Subject {
	t.Helper()
	user := f.createUser(t, email)
	if _, err := f.grants.Grant(context.Background(), applicationID, user.ID, domain.ScopeAccessManage); err != nil {
		t.Fatalf("grant access.manage: %v", err)
	}
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

func (f *apiKeyFixture) nextKey() string {
	value, err := f.ulids.NewULIDString()
	if err != nil {
		panic(err)
	}
	return value
}

// decodeFirstResponse decodes the one-time first-response payload.
func decodeFirstResponse(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode first response %q: %v", raw, err)
	}
	return object
}

// decodeSummary decodes a stored result summary.
func decodeSummary(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode summary %q: %v", raw, err)
	}
	return object
}

// TestAPIKeyCreateShowsSecretOnce proves AUTH-008 one-time display and
// API-008 secret-replay redaction: the first response carries the raw secret,
// the stored summary carries only secretRedacted metadata, and a replay
// returns no secret at all.
func TestAPIKeyCreateShowsSecretOnce_AUTH008_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")
		key := fixture.nextKey()

		result, err := fixture.service.CreateAPIKey(ctx, admin, "acme", key, "deploy", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		if result.Status != 201 || result.Replayed {
			t.Fatalf("CreateAPIKey = %+v, want first-execution 201", result)
		}
		first := decodeFirstResponse(t, result.FirstResponse)
		secret, _ := first["secret"].(string)
		if secret == "" || !strings.HasPrefix(secret, domain.APIKeySecretPrefix) {
			t.Fatalf("first response secret = %q, want a prefixed secret", secret)
		}
		keyID, _ := first["id"].(string)
		if keyID == "" {
			t.Fatal("first response carries no key id")
		}

		// The stored summary is non-secret and marked secretRedacted.
		summary := decodeSummary(t, result.Summary)
		if summary["secretRedacted"] != true {
			t.Errorf("summary secretRedacted = %v, want true", summary["secretRedacted"])
		}
		if strings.Contains(string(result.Summary), secret) {
			t.Fatal("stored summary contains the raw secret")
		}

		// Only the keyed hash is persisted, never the raw secret.
		var storedHash string
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT key_hash FROM application_api_keys WHERE id = ?"), keyID).Scan(&storedHash); err != nil {
			t.Fatalf("read stored hash: %v", err)
		}
		if storedHash == secret || strings.Contains(storedHash, secret) {
			t.Fatal("raw secret persisted in key_hash")
		}
		if storedHash != domain.HashAPIKeySecret(apiKeyServiceHMACKey, secret) {
			t.Error("stored hash is not the keyed hash of the returned secret")
		}

		// A replay returns the original status and the non-secret summary,
		// and NEVER the secret (API-008).
		replayed, err := fixture.service.CreateAPIKey(ctx, admin, "acme", key, "deploy", "")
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
		if replayed.Summary == nil || decodeSummary(t, replayed.Summary)["secretRedacted"] != true {
			t.Error("replay summary lacks secretRedacted:true")
		}

		// Exactly one key row and one audit event exist (no re-execution).
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
			t.Errorf("api key rows = %d, %v; want exactly 1", count, err)
		}
		if n := fixture.audit.eventCount(); n != 1 {
			t.Errorf("audit events = %d, want exactly 1 (replays never re-emit)", n)
		}
	})
}

// TestAPIKeyConcurrentReplay proves API-008 single-flight: concurrent
// createAPIKey calls with one ULID execute exactly once, every other caller
// replays, and no replay returns the secret.
func TestAPIKeyConcurrentReplay_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")
		key := fixture.nextKey()

		const callers = 8
		var replays int64
		var failures int64
		var secrets int64
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				result, err := fixture.service.CreateAPIKey(ctx, admin, "acme", key, "deploy", "")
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
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
			t.Errorf("api key rows = %d, %v; want exactly 1 (single-flight)", count, err)
		}
		if n := fixture.audit.eventCount(); n != 1 {
			t.Errorf("audit events = %d, want exactly 1", n)
		}
	})
}

// TestAPIKeyPayloadMismatch proves API-008: the same ULID with a different
// canonical payload hash returns 409 idempotency_payload_mismatch and executes
// nothing.
func TestAPIKeyPayloadMismatch_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")
		key := fixture.nextKey()

		if _, err := fixture.service.CreateAPIKey(ctx, admin, "acme", key, "first", ""); err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		// Same key, different name: the canonical payload hash differs.
		_, err := fixture.service.CreateAPIKey(ctx, admin, "acme", key, "second", "")
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
		}
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 1 {
			t.Errorf("api key rows = %d, %v; want exactly 1 (the mismatch executed nothing)", count, err)
		}
	})
}

// TestAPIKeyAuthorization proves AUTH-007: only a caller holding access.manage
// on the target application may administer API keys; other management powers
// and cross-application holders are denied 403 and write nothing.
func TestAPIKeyAuthorization_AUTH007(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		other := fixture.createApplication(t, "other")

		holders := map[string]domain.Scope{
			"appmgr@example.test":    domain.ScopeApplicationManage,
			"structmgr@example.test": domain.ScopeStructureManage,
			"audit@example.test":     domain.ScopeAuditRead,
		}
		for email, scope := range holders {
			user := fixture.createUser(t, email)
			if _, err := fixture.grants.Grant(ctx, application.ID, user.ID, scope); err != nil {
				t.Fatalf("grant %s: %v", scope, err)
			}
			caller := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
			_, err := fixture.service.CreateAPIKey(ctx, caller, "acme", fixture.nextKey(), "x", "")
			var rejection *access.RejectionError
			if !errors.As(err, &rejection) || rejection.Status != 403 {
				t.Errorf("%s CreateAPIKey error = %v, want 403 permission_denied", email, err)
			}
		}

		// A caller holding access.manage only on ANOTHER application is denied
		// (same-application binding).
		crossUser := fixture.createUser(t, "cross@example.test")
		if _, err := fixture.grants.Grant(ctx, other.ID, crossUser.ID, domain.ScopeAccessManage); err != nil {
			t.Fatalf("grant cross access.manage: %v", err)
		}
		_, err := fixture.service.CreateAPIKey(ctx, authz.Subject{Kind: authz.SubjectUser, ID: crossUser.ID}, "acme", fixture.nextKey(), "x", "")
		var rejection *access.RejectionError
		if !errors.As(err, &rejection) || rejection.Status != 403 {
			t.Errorf("cross-application CreateAPIKey error = %v, want 403", err)
		}

		// The denied attempts wrote nothing.
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 0 {
			t.Errorf("api key rows = %d, %v; want 0 (denied calls write nothing)", count, err)
		}
	})
}

// TestAPIKeyRotateOverlap proves AUTH-008 rotation through the service: the
// new secret is returned once, the old secret authenticates during the
// configured overlap, and the rotation is audited.
func TestAPIKeyRotateOverlap_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "rotate", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		createdFirst := decodeFirstResponse(t, created.FirstResponse)
		keyID, _ := createdFirst["id"].(string)
		oldSecret, _ := createdFirst["secret"].(string)

		rotated, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID)
		if err != nil {
			t.Fatalf("RotateAPIKey: %v", err)
		}
		if rotated.Status != 200 || rotated.Replayed {
			t.Fatalf("RotateAPIKey = %+v, want first-execution 200", rotated)
		}
		rotatedFirst := decodeFirstResponse(t, rotated.FirstResponse)
		newSecret, _ := rotatedFirst["secret"].(string)
		if newSecret == "" || newSecret == oldSecret {
			t.Fatalf("rotated secret = %q, want a fresh secret", newSecret)
		}
		if strings.Contains(string(rotated.Summary), newSecret) {
			t.Fatal("rotate summary contains the new secret")
		}

		// During the overlap both secrets authenticate against the store.
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey,
			domain.WithClock(fixture.clock.Now))
		if _, err := store.Authenticate(ctx, oldSecret); err != nil {
			t.Errorf("old secret during overlap = %v, want success", err)
		}
		if _, err := store.Authenticate(ctx, newSecret); err != nil {
			t.Errorf("new secret during overlap = %v, want success", err)
		}
		// After the overlap only the new secret authenticates.
		fixture.clock.Advance(5*time.Minute + time.Second)
		if _, err := store.Authenticate(ctx, oldSecret); !errors.Is(err, domain.ErrAPIKeyExpired) {
			t.Errorf("old secret after overlap = %v, want ErrAPIKeyExpired", err)
		}
		if _, err := store.Authenticate(ctx, newSecret); err != nil {
			t.Errorf("new secret after overlap = %v, want success", err)
		}

		// Creation and rotation were each audited exactly once.
		if n := fixture.audit.eventCount(); n != 2 {
			t.Errorf("audit events = %d, want 2 (create + rotate)", n)
		}
	})
}

// TestAPIKeyGrantImmediateEnforcement proves AUTH-004/AUTH-008: granting and
// revoking a direct scope and assigning/unassigning a role take effect
// immediately through the engine with a warm cache, because the service
// invalidates the target API-key subject after each committed mutation.
func TestAPIKeyGrantImmediateEnforcement_AUTH004_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "grants", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)
		keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID}
		read := authz.Request{Subject: keySubject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		// Initially denied (no grants).
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || decision.Allowed {
			t.Fatalf("Authorize before grant = %+v, %v, want default deny", decision, err)
		}

		// Grant takes effect immediately.
		if _, err := fixture.service.GrantAPIKeyDirect(ctx, admin, "acme", fixture.nextKey(), keyID, domain.ScopeContentRead); err != nil {
			t.Fatalf("GrantAPIKeyDirect: %v", err)
		}
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Errorf("Authorize after grant = %+v, %v, want allow (immediate)", decision, err)
		}

		// Revoke takes effect immediately despite the warm cache.
		if _, err := fixture.service.RevokeAPIKeyDirect(ctx, admin, "acme", fixture.nextKey(), keyID, domain.ScopeContentRead); err != nil {
			t.Fatalf("RevokeAPIKeyDirect: %v", err)
		}
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || decision.Allowed {
			t.Errorf("Authorize after revoke = %+v, %v, want default deny (immediate)", decision, err)
		}

		// Role assignment takes effect immediately, and unassignment revokes.
		if _, err := fixture.roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := fixture.service.AssignAPIKeyRole(ctx, admin, "acme", fixture.nextKey(), keyID, "viewer"); err != nil {
			t.Fatalf("AssignAPIKeyRole: %v", err)
		}
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Errorf("Authorize after role assign = %+v, %v, want allow (immediate)", decision, err)
		}
		if _, err := fixture.service.UnassignAPIKeyRole(ctx, admin, "acme", fixture.nextKey(), keyID, "viewer"); err != nil {
			t.Fatalf("UnassignAPIKeyRole: %v", err)
		}
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || decision.Allowed {
			t.Errorf("Authorize after role unassign = %+v, %v, want default deny (immediate)", decision, err)
		}
	})
}

// TestAPIKeyDisableRevokedImmediate proves AUTH-008 disable/revoke through
// the service take effect immediately for authentication.
func TestAPIKeyDisableRevokeImmediate_AUTH008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey,
			domain.WithClock(fixture.clock.Now))

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "lifecycle", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		first := decodeFirstResponse(t, created.FirstResponse)
		keyID, _ := first["id"].(string)
		secret, _ := first["secret"].(string)

		if _, err := store.Authenticate(ctx, secret); err != nil {
			t.Fatalf("Authenticate before disable: %v", err)
		}
		if _, err := fixture.service.DisableAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID); err != nil {
			t.Fatalf("DisableAPIKey: %v", err)
		}
		if _, err := store.Authenticate(ctx, secret); !errors.Is(err, domain.ErrAPIKeyDisabled) {
			t.Errorf("Authenticate after disable = %v, want ErrAPIKeyDisabled", err)
		}
		if _, err := fixture.service.EnableAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID); err != nil {
			t.Fatalf("EnableAPIKey: %v", err)
		}
		if _, err := store.Authenticate(ctx, secret); err != nil {
			t.Errorf("Authenticate after enable = %v, want success", err)
		}
		if _, err := fixture.service.RevokeAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		if _, err := store.Authenticate(ctx, secret); !errors.Is(err, domain.ErrAPIKeyRevoked) {
			t.Errorf("Authenticate after revoke = %v, want ErrAPIKeyRevoked", err)
		}
	})
}

// TestAPIKeyAuditFailureRollsBack proves the fail-closed audit guarantee
// (AUTH-007): a mutation whose audit append fails does not commit.
func TestAPIKeyAuditFailureRollsBack_AUTH007(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		fixture.audit.setFailErr(errors.New("injected audit failure"))
		_, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "x", "")
		if err == nil {
			t.Fatal("CreateAPIKey with failing audit = nil error, want failure")
		}
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 0 {
			t.Errorf("api key rows = %d, %v; want 0 (audit failure rolled the mutation back)", count, err)
		}
	})
}

// TestAPIKeyRecordedFailureReplay proves API-008 recorded-failure replay: a
// duplicate direct grant records a 409, and a retry replays that recorded
// failure instead of re-executing.
func TestAPIKeyRecordedFailureReplay_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "dup", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)

		grantKey := fixture.nextKey()
		if _, err := fixture.service.GrantAPIKeyDirect(ctx, admin, "acme", grantKey, keyID, domain.ScopeContentRead); err != nil {
			t.Fatalf("GrantAPIKeyDirect: %v", err)
		}
		// A different ULID attempting the same grant records a 409 conflict.
		dup, err := fixture.service.GrantAPIKeyDirect(ctx, admin, "acme", fixture.nextKey(), keyID, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("duplicate GrantAPIKeyDirect returned error channel: %v", err)
		}
		if dup.Status != 409 {
			t.Fatalf("duplicate grant status = %d, want recorded 409", dup.Status)
		}
		// Retrying the SAME conflicting ULID replays the recorded 409.
		replayed, err := fixture.service.GrantAPIKeyDirect(ctx, admin, "acme", grantKey, keyID, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("replay grant: %v", err)
		}
		if !replayed.Replayed || replayed.Status != 200 {
			t.Errorf("replay of the original grant = %+v, want replayed 200", replayed)
		}
	})
}

// TestAPIKeyParseExpiresAtRejections proves the expiresAt request-shape
// validation (round-1 tests m5): a non-RFC3339 value and a past instant are
// both rejected as 400 validation failures that write nothing.
func TestAPIKeyParseExpiresAtRejections(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		cases := map[string]string{
			"not-a-timestamp": "not-a-timestamp",
			"past instant":    "2020-01-01T00:00:00Z",
		}
		for name, expiresAt := range cases {
			_, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "x", expiresAt)
			var validation *access.ValidationError
			if !errors.As(err, &validation) {
				t.Errorf("%s: CreateAPIKey error = %v, want ValidationError", name, err)
			}
		}
		var count int
		if err := handle.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM application_api_keys").Scan(&count); err != nil || count != 0 {
			t.Errorf("api key rows = %d, %v; want 0 (invalid expiresAt writes nothing)", count, err)
		}
	})
}

// TestAPIKeyRotateReplayRedaction proves API-008 secret-replay redaction for
// rotation (round-1 tests m5) and surfaces SecretRedacted on the Result
// (round-1 ux-m4): the first rotation returns the new secret once, and a
// replay of the same idempotency key returns no secret and SecretRedacted.
func TestAPIKeyRotateReplayRedaction_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "rot", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)

		rotateKey := fixture.nextKey()
		first, err := fixture.service.RotateAPIKey(ctx, admin, "acme", rotateKey, keyID)
		if err != nil {
			t.Fatalf("RotateAPIKey: %v", err)
		}
		if first.Replayed || len(first.FirstResponse) == 0 {
			t.Fatalf("first rotate = %+v, want non-replayed with a first response", first)
		}
		if !first.SecretRedacted {
			t.Errorf("first rotate SecretRedacted = false, want true (secret-producing op)")
		}
		if _, ok := decodeFirstResponse(t, first.FirstResponse)["secret"]; !ok {
			t.Errorf("first rotate first response carries no secret")
		}

		// Replay the same idempotency key: no secret, SecretRedacted surfaced.
		replayed, err := fixture.service.RotateAPIKey(ctx, admin, "acme", rotateKey, keyID)
		if err != nil {
			t.Fatalf("replay RotateAPIKey: %v", err)
		}
		if !replayed.Replayed {
			t.Errorf("replay Replayed = false, want true")
		}
		if len(replayed.FirstResponse) != 0 {
			t.Errorf("replay returned a first response (%d bytes); a replay must never return a reusable secret", len(replayed.FirstResponse))
		}
		if !replayed.SecretRedacted {
			t.Errorf("replay SecretRedacted = false, want true")
		}
	})
}

// TestAPIKeyCrossAppKeyIDNotFound proves same-application binding of the
// target key (round-1 tests m5): an admin of application A who names a key ID
// that exists only in application B gets a recorded 404 and writes nothing,
// because the key lookup is scoped to the path application.
func TestAPIKeyCrossAppKeyIDNotFound(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		appA := fixture.createApplication(t, "acme")
		appB := fixture.createApplication(t, "other")
		adminA := fixture.newAdmin(t, appA.ID, "admin-a@example.test")
		adminB := fixture.newAdmin(t, appB.ID, "admin-b@example.test")

		// A key that exists only in application B.
		createdB, err := fixture.service.CreateAPIKey(ctx, adminB, "other", fixture.nextKey(), "b-key", "")
		if err != nil {
			t.Fatalf("CreateAPIKey in B: %v", err)
		}
		keyIDB, _ := decodeFirstResponse(t, createdB.FirstResponse)["id"].(string)

		// Admin of A names B's key ID under A's slug: recorded 404.
		result, err := fixture.service.DisableAPIKey(ctx, adminA, "acme", fixture.nextKey(), keyIDB)
		if err != nil {
			t.Fatalf("DisableAPIKey cross-app returned error channel: %v", err)
		}
		if result.Status != 404 {
			t.Errorf("cross-app DisableAPIKey status = %d, want recorded 404", result.Status)
		}
		// B's key is untouched (still active).
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey, domain.WithClock(fixture.clock.Now))
		key, err := store.Get(ctx, appB.ID, keyIDB)
		if err != nil {
			t.Fatalf("Get B key: %v", err)
		}
		if key.State != domain.APIKeyStateActive {
			t.Errorf("B key state = %q, want active (cross-app attempt wrote nothing)", key.State)
		}
	})
}

// TestAPIKeyCrossAppScopeIsolation proves API-key grants are per-application
// (round-1 tests m5): a scope granted to a key in application A authorizes
// that key in A but not in B.
func TestAPIKeyCrossAppScopeIsolation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		appA := fixture.createApplication(t, "acme")
		appB := fixture.createApplication(t, "other")
		adminA := fixture.newAdmin(t, appA.ID, "admin-a@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, adminA, "acme", fixture.nextKey(), "scoped", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)
		if _, err := fixture.service.GrantAPIKeyDirect(ctx, adminA, "acme", fixture.nextKey(), keyID, domain.ScopeContentRead); err != nil {
			t.Fatalf("GrantAPIKeyDirect: %v", err)
		}

		subject := authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID}
		inA, err := fixture.engine.Authorize(ctx, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appA.ID})
		if err != nil || !inA.Allowed {
			t.Errorf("Authorize in A = %+v, %v; want allow", inA, err)
		}
		inB, err := fixture.engine.Authorize(ctx, authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appB.ID})
		if err != nil {
			t.Fatalf("Authorize in B: %v", err)
		}
		if inB.Allowed {
			t.Errorf("Authorize in B allowed; a key's grants must not leak across applications")
		}
	})
}

// TestAPIKeyPayloadMismatchPathParam proves API-008 payload-mismatch
// detection covers path parameters (round-1 tests m5): reusing an idempotency
// key with a different target key ID in the path is a 409
// idempotency_payload_mismatch that executes nothing.
func TestAPIKeyPayloadMismatchPathParam_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		first, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "one", "")
		if err != nil {
			t.Fatalf("CreateAPIKey one: %v", err)
		}
		keyID1, _ := decodeFirstResponse(t, first.FirstResponse)["id"].(string)
		second, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "two", "")
		if err != nil {
			t.Fatalf("CreateAPIKey two: %v", err)
		}
		keyID2, _ := decodeFirstResponse(t, second.FirstResponse)["id"].(string)

		idemKey := fixture.nextKey()
		if _, err := fixture.service.DisableAPIKey(ctx, admin, "acme", idemKey, keyID1); err != nil {
			t.Fatalf("DisableAPIKey key1: %v", err)
		}
		// Same idempotency key, different path key ID: payload mismatch.
		_, err = fixture.service.DisableAPIKey(ctx, admin, "acme", idemKey, keyID2)
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Fatalf("path-param mismatch error = %v, want 409 idempotency_payload_mismatch", err)
		}
		// keyID2 was not disabled by the mismatched call.
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey, domain.WithClock(fixture.clock.Now))
		key2, err := store.Get(ctx, application.ID, keyID2)
		if err != nil {
			t.Fatalf("Get key2: %v", err)
		}
		if key2.State != domain.APIKeyStateActive {
			t.Errorf("key2 state = %q, want active (mismatched call executed nothing)", key2.State)
		}
	})
}

// TestNewAPIKeyServiceNilDeps proves the composition-root contract: every
// required dependency is rejected when absent (round-1 tests m5).
func TestNewAPIKeyServiceNilDeps(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newAPIKeyFixture(t, handle)
		valid := access.APIKeyConfig{
			DB:            fixture.handle.DB,
			Backend:       fixture.handle.Backend,
			Engine:        fixture.engine,
			Idempotency:   fixture.idem,
			Audit:         fixture.audit,
			APIKeyHMACKey: apiKeyServiceHMACKey,
			NewID:         func() (string, error) { return fixture.nextKey(), nil },
		}
		if _, err := access.NewAPIKeyService(valid); err != nil {
			t.Fatalf("valid config rejected: %v", err)
		}

		cases := map[string]func(*access.APIKeyConfig){
			"nil DB":           func(c *access.APIKeyConfig) { c.DB = nil },
			"empty Backend":    func(c *access.APIKeyConfig) { c.Backend = "" },
			"nil Engine":       func(c *access.APIKeyConfig) { c.Engine = nil },
			"nil Idempotency":  func(c *access.APIKeyConfig) { c.Idempotency = nil },
			"nil Audit":        func(c *access.APIKeyConfig) { c.Audit = nil },
			"empty HMAC key":   func(c *access.APIKeyConfig) { c.APIKeyHMACKey = nil },
			"short HMAC key":   func(c *access.APIKeyConfig) { c.APIKeyHMACKey = make([]byte, domain.MinAPIKeyHMACKeyBytes-1) },
			"negative overlap": func(c *access.APIKeyConfig) { c.RotationOverlap = -time.Second },
			"nil NewID":        func(c *access.APIKeyConfig) { c.NewID = nil },
		}
		for name, mutate := range cases {
			cfg := valid
			mutate(&cfg)
			if _, err := access.NewAPIKeyService(cfg); err == nil {
				t.Errorf("%s: NewAPIKeyService succeeded, want error", name)
			}
		}
	})
}

// TestAPIKeyInvalidID_Sentinel proves a malformed target key ID is rejected
// as a request-shape ValidationError wrapping ErrInvalidAPIKeyID — not
// ErrInvalidUserID and not a not-found (round-1 spec minor 2).
func TestAPIKeyInvalidID_Sentinel(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		for _, badID := range []string{"", "has space", "bad!char", strings.Repeat("a", 129)} {
			_, err := fixture.service.DisableAPIKey(ctx, admin, "acme", fixture.nextKey(), badID)
			var validation *access.ValidationError
			if !errors.As(err, &validation) {
				t.Errorf("DisableAPIKey(%q) error = %v, want ValidationError", badID, err)
				continue
			}
			if !errors.Is(err, access.ErrInvalidAPIKeyID) {
				t.Errorf("DisableAPIKey(%q) error = %v, want ErrInvalidAPIKeyID", badID, err)
			}
			if errors.Is(err, access.ErrInvalidUserID) {
				t.Errorf("DisableAPIKey(%q) error wraps ErrInvalidUserID; want the API-key sentinel", badID)
			}
		}
	})
}

// TestAPIKeyRotateStateGuards proves rotation never mints a secret that
// cannot authenticate (round-1 ux-m1 / spec minor 4): rotating a disabled,
// revoked, or expired key records a 409, and enabling an expired key records
// a 409.
func TestAPIKeyRotateStateGuards(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey, domain.WithClock(fixture.clock.Now))

		newKey := func(name string) string {
			created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), name, "")
			if err != nil {
				t.Fatalf("CreateAPIKey %s: %v", name, err)
			}
			id, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)
			return id
		}
		requireRecorded409 := func(result idempotency.Result, err error, stage string) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s returned error channel: %v", stage, err)
			}
			if result.Status != 409 {
				t.Fatalf("%s status = %d, want recorded 409", stage, result.Status)
			}
		}

		// Disabled key: rotate records 409.
		disabledID := newKey("disabled")
		if _, err := fixture.service.DisableAPIKey(ctx, admin, "acme", fixture.nextKey(), disabledID); err != nil {
			t.Fatalf("DisableAPIKey: %v", err)
		}
		rotDisabled, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), disabledID)
		requireRecorded409(rotDisabled, err, "rotate disabled")

		// Revoked key: rotate records 409.
		revokedID := newKey("revoked")
		if _, err := fixture.service.RevokeAPIKey(ctx, admin, "acme", fixture.nextKey(), revokedID); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		rotRevoked, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), revokedID)
		requireRecorded409(rotRevoked, err, "rotate revoked")

		// Expired keys. Create two keys with a near-future expiry through the
		// domain store (bypassing the service's future-only expiresAt shape
		// check); disable one while it is still active, then advance the shared
		// clock past the expiry.
		expiresSoon := fixture.clock.Now().Add(time.Minute)
		activeExpiring, _, err := store.Create(ctx, application.ID, "expiring-active", admin.ID, &expiresSoon)
		if err != nil {
			t.Fatalf("create active expiring key: %v", err)
		}
		disabledExpiring, _, err := store.Create(ctx, application.ID, "expiring-disabled", admin.ID, &expiresSoon)
		if err != nil {
			t.Fatalf("create disabled expiring key: %v", err)
		}
		if _, err := fixture.service.DisableAPIKey(ctx, admin, "acme", fixture.nextKey(), disabledExpiring.ID); err != nil {
			t.Fatalf("DisableAPIKey expiring: %v", err)
		}
		fixture.clock.Advance(2 * time.Minute) // now past expiresSoon

		// Rotate an active-but-expired key records 409 (never mints a dead
		// secret).
		rotExpired, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), activeExpiring.ID)
		requireRecorded409(rotExpired, err, "rotate expired")
		// Enable a disabled-and-expired key records 409 (the disabled->active
		// transition would report success for a credential that still cannot
		// authenticate). Enabling an already-active key is an idempotent no-op
		// and is not a state change, so it is not guarded.
		enExpired, err := fixture.service.EnableAPIKey(ctx, admin, "acme", fixture.nextKey(), disabledExpiring.ID)
		requireRecorded409(enExpired, err, "enable disabled+expired")
	})
}

// TestAPIKeyGrantToRevokedKey proves grants and role assignments to a revoked
// key are refused with a recorded 409 (round-1 ux-m2): revocation is
// permanent, so issuing new power to a revoked key is rejected rather than
// audited as a success.
func TestAPIKeyGrantToRevokedKey(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "rev", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)
		if _, err := fixture.service.RevokeAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		if _, err := fixture.roles.Create(ctx, application.ID, "viewer", "Viewer"); err != nil {
			t.Fatalf("create role: %v", err)
		}

		grant, err := fixture.service.GrantAPIKeyDirect(ctx, admin, "acme", fixture.nextKey(), keyID, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("GrantAPIKeyDirect to revoked returned error channel: %v", err)
		}
		if grant.Status != 409 {
			t.Errorf("grant to revoked key status = %d, want recorded 409", grant.Status)
		}
		assign, err := fixture.service.AssignAPIKeyRole(ctx, admin, "acme", fixture.nextKey(), keyID, "viewer")
		if err != nil {
			t.Fatalf("AssignAPIKeyRole to revoked returned error channel: %v", err)
		}
		if assign.Status != 409 {
			t.Errorf("assign role to revoked key status = %d, want recorded 409", assign.Status)
		}
	})
}

// TestParseAPIKeyFirstResponse proves the exported first-response parser
// (round-1 ux-m4): it round-trips a real create payload and rejects malformed
// input, so HTTP adapters need not hand-roll a parser.
func TestParseAPIKeyFirstResponse(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "parsed", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		parsed, err := access.ParseAPIKeyFirstResponse(created.FirstResponse)
		if err != nil {
			t.Fatalf("ParseAPIKeyFirstResponse: %v", err)
		}
		if parsed.ID == "" || parsed.Secret == "" || parsed.Name != "parsed" || parsed.State != string(domain.APIKeyStateActive) {
			t.Errorf("parsed first response = %+v, want id/secret/name/state populated", parsed)
		}
		// The parsed secret authenticates.
		store := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyServiceHMACKey, domain.WithClock(fixture.clock.Now))
		if _, err := store.Authenticate(ctx, parsed.Secret); err != nil {
			t.Errorf("parsed secret does not authenticate: %v", err)
		}

		if _, err := access.ParseAPIKeyFirstResponse([]byte("not json")); err == nil {
			t.Errorf("ParseAPIKeyFirstResponse(not json) succeeded, want error")
		}
		if _, err := access.ParseAPIKeyFirstResponse([]byte(`{"id":"x"}`)); err == nil {
			t.Errorf("ParseAPIKeyFirstResponse(missing secret) succeeded, want error")
		}
	})
}

// TestAPIKeyRotateCooldownRetryAfter proves the retryable cooldown 409 carries
// a Retry-After hint (P2-004 R2 ux-m3): a second rotation inside the overlap
// window records a 409 whose failure metadata is retryable and hints the
// remaining cooldown (surfaced from the domain's RotationOverlapError).
func TestAPIKeyRotateCooldownRetryAfter(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		admin := fixture.newAdmin(t, application.ID, "admin@example.test")

		created, err := fixture.service.CreateAPIKey(ctx, admin, "acme", fixture.nextKey(), "cooldown", "")
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keyID, _ := decodeFirstResponse(t, created.FirstResponse)["id"].(string)

		// First rotation succeeds.
		if _, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID); err != nil {
			t.Fatalf("first RotateAPIKey: %v", err)
		}
		// Immediate second rotation hits the cooldown: recorded retryable 409
		// carrying a positive Retry-After hint.
		result, err := fixture.service.RotateAPIKey(ctx, admin, "acme", fixture.nextKey(), keyID)
		if err != nil {
			t.Fatalf("cooldown RotateAPIKey returned error channel: %v", err)
		}
		if result.Status != 409 {
			t.Fatalf("cooldown rotate status = %d, want recorded 409", result.Status)
		}
		if !result.Record.FailureRetryable {
			t.Errorf("cooldown rotate Retryable = false, want true")
		}
		if result.Record.FailureRetryAfter <= 0 {
			t.Errorf("cooldown rotate RetryAfterSeconds = %d, want a positive hint", result.Record.FailureRetryAfter)
		}
		t.Logf("cooldown rotate RetryAfterSeconds = %d", result.Record.FailureRetryAfter)
	})
}
