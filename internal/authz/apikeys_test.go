package authz_test

import (
	"context"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// apiKeyReaderFixture bundles the real stores with the engine wired through
// the P2-004 unified subject grant reader (users + API keys).
type apiKeyReaderFixture struct {
	handle       *contract.Handle
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	roles        *domain.RoleStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	clock        *testutil.ManualClock
}

var apiKeyReaderHMACKey = []byte("0123456789abcdef0123456789abcdef")

func newAPIKeyReaderFixture(t *testing.T, handle *contract.Handle, cached bool) *apiKeyReaderFixture {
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
	apiKeys := domain.NewAPIKeyStore(handle.DB, handle.Backend, apiKeyReaderHMACKey, options...)
	engineOptions := []authz.EngineOption{authz.WithClock(clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)
	return &apiKeyReaderFixture{
		handle: handle, users: users, applications: applications, grants: grants,
		roles: roles, apiKeys: apiKeys, engine: engine, clock: clock,
	}
}

func (f *apiKeyReaderFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

func (f *apiKeyReaderFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// TestSubjectGrantReaderAPIKeyUnion proves the P2-004 reader resolves API-key
// effective scopes (direct grants unioned with role-expanded scopes) and that
// the engine evaluates them through the identical vocabulary path as user
// subjects (AUTH-002 allow union, AUTH-004), while user subjects keep working
// through the same reader.
func TestSubjectGrantReaderAPIKeyUnion_AUTH004(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyReaderFixture(t, handle, false)
		application := fixture.createApplication(t, "acme")

		// An API key with no grants and no assignments is default-deny.
		key, _, err := fixture.apiKeys.Create(ctx, application.ID, "ci", "", nil)
		if err != nil {
			t.Fatalf("Create api key: %v", err)
		}
		keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
		reader := authz.NewSubjectGrantReader(fixture.grants, fixture.apiKeys)
		scopes, err := reader.ListGrantScopes(ctx, application.ID, keySubject)
		if err != nil || len(scopes) != 0 {
			t.Fatalf("empty api-key ListGrantScopes = %+v, %v", scopes, err)
		}

		// A direct grant and a role assignment union and deduplicate.
		if _, err := fixture.roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := fixture.apiKeys.AssignRole(ctx, application.ID, key.ID, "viewer"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("Grant content.read: %v", err)
		}
		if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeAuditRead); err != nil {
			t.Fatalf("Grant audit.read: %v", err)
		}
		scopes, err = reader.ListGrantScopes(ctx, application.ID, keySubject)
		if err != nil || len(scopes) != 2 || scopes[0] != "audit.read" || scopes[1] != "content.read" {
			t.Errorf("api-key ListGrantScopes = %+v, %v; want deduplicated sorted [audit.read content.read]", scopes, err)
		}

		// The engine allows content read through the role and audit read
		// through the direct grant; read does not imply write.
		read := authz.Request{Subject: keySubject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Errorf("Authorize(api-key content.read) = %+v, %v, want allow", decision, err)
		}
		audit := authz.Request{Subject: keySubject, Action: authz.ActionAuditRead, ApplicationID: application.ID}
		if decision, err := fixture.engine.Authorize(ctx, audit); err != nil || !decision.Allowed {
			t.Errorf("Authorize(api-key audit.read) = %+v, %v, want allow", decision, err)
		}
		write := authz.Request{Subject: keySubject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
		if decision, err := fixture.engine.Authorize(ctx, write); err != nil || decision.Allowed {
			t.Errorf("Authorize(api-key content.write) = %+v, %v, want default deny", decision, err)
		}

		// User subjects resolve through the same reader unchanged.
		user := fixture.createUser(t, "user@example.test")
		if _, err := fixture.grants.Grant(ctx, application.ID, user.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("Grant user: %v", err)
		}
		userSubject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
		userScopes, err := reader.ListGrantScopes(ctx, application.ID, userSubject)
		if err != nil || len(userScopes) != 1 || userScopes[0] != "content.read" {
			t.Errorf("user ListGrantScopes = %+v, %v; want [content.read]", userScopes, err)
		}

		// An unknown subject kind is fail-closed empty, never an error.
		unknown, err := reader.ListGrantScopes(ctx, application.ID, authz.Subject{Kind: "service", ID: "x"})
		if err != nil || len(unknown) != 0 {
			t.Errorf("unknown-kind ListGrantScopes = %+v, %v; want empty", unknown, err)
		}
	})
}

// TestSubjectGrantReaderAPIKeyImmediateRevocation proves AUTH-008 immediate
// scope/revocation enforcement through cache invalidation: revoking an API
// key's direct grant or unassigning its role flips a prior allow to deny on
// the very next evaluation, including with a warm decision-input cache.
func TestSubjectGrantReaderAPIKeyImmediateRevocation_AUTH008(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyReaderFixture(t, handle, true)
		application := fixture.createApplication(t, "acme")
		key, _, err := fixture.apiKeys.Create(ctx, application.ID, "revoke", "", nil)
		if err != nil {
			t.Fatalf("Create api key: %v", err)
		}
		keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
		read := authz.Request{Subject: keySubject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		fixture.engine.InvalidateSubject(keySubject)
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Fatalf("Authorize after Grant = %+v, %v, want allow", decision, err)
		}

		// Revoke plus the mutation path's invalidation: the next evaluation
		// denies immediately despite the warm cache.
		if err := fixture.apiKeys.RevokeGrant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("RevokeGrant: %v", err)
		}
		fixture.engine.InvalidateSubject(keySubject)
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || decision.Allowed {
			t.Errorf("Authorize after RevokeGrant = %+v, %v, want default deny", decision, err)
		}

		// Role-based grant revokes the same way through application-wide
		// invalidation when the role definition changes.
		if _, err := fixture.roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := fixture.apiKeys.AssignRole(ctx, application.ID, key.ID, "viewer"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		fixture.engine.InvalidateSubject(keySubject)
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Fatalf("Authorize after AssignRole = %+v, %v, want allow", decision, err)
		}
		if err := fixture.roles.RemoveGrant(ctx, application.ID, "viewer", domain.ScopeContentRead); err != nil {
			t.Fatalf("RemoveGrant: %v", err)
		}
		fixture.engine.InvalidateApplication(application.ID)
		if decision, err := fixture.engine.Authorize(ctx, read); err != nil || decision.Allowed {
			t.Errorf("Authorize after role RemoveGrant = %+v, %v, want default deny", decision, err)
		}
	})
}

// TestAPIKeySubjectNoInstancePowers proves AUTH-010: the instance-
// administrator marker shortcut applies only to user subjects, so an API key
// never receives instance-scoped powers even when a user with the same ID
// would be an administrator.
func TestAPIKeySubjectNoInstancePowers_AUTH010(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newAPIKeyReaderFixture(t, handle, false)
		application := fixture.createApplication(t, "acme")
		key, _, err := fixture.apiKeys.Create(ctx, application.ID, "no-instance", "", nil)
		if err != nil {
			t.Fatalf("Create api key: %v", err)
		}
		// Even holding every application grant, an API key is denied an
		// instance-scoped action (application.create).
		for _, scope := range domain.FullApplicationGrantScopes() {
			if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, scope); err != nil {
				t.Fatalf("Grant %s: %v", scope, err)
			}
		}
		keySubject := authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
		decision, err := fixture.engine.Authorize(ctx, authz.Request{Subject: keySubject, Action: authz.ActionCreateApplication, Instance: true})
		if err != nil {
			t.Fatalf("Authorize instance-scoped: %v", err)
		}
		if decision.Allowed {
			t.Error("api-key subject allowed an instance-scoped action; want default deny")
		}
	})
}

// TestAPIKeySubjectLifecycleEnforced_AUTH008 proves the F1 fix: the engine
// re-derives an API-key subject's scopes through the domain read, which
// filters on key state and expiry. A revoked, disabled, or expired key
// resolves to zero scopes, so a warm authorization cache entry is denied
// once the subject is re-derived (via invalidation on mutation, or via cache
// TTL for expiry). This is what makes revocation/disable/expiration
// immediate at the authorization layer rather than a decision no-op.
func TestAPIKeySubjectLifecycleEnforced_AUTH008(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		// cached=true so the allow decision is served from the warm cache
		// before the state change, proving the deny comes from re-derivation.
		fixture := newAPIKeyReaderFixture(t, handle, true)
		application := fixture.createApplication(t, "acme")
		read := authz.Request{
			Subject:       authz.Subject{Kind: authz.SubjectAPIKey, ID: ""},
			Action:        authz.ActionContentRead,
			ApplicationID: application.ID,
		}

		newGrantedKey := func(name string, expiresAt *time.Time) (domain.APIKey, authz.Subject, authz.Request) {
			key, _, err := fixture.apiKeys.Create(ctx, application.ID, name, "", expiresAt)
			if err != nil {
				t.Fatalf("Create api key %s: %v", name, err)
			}
			if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
				t.Fatalf("Grant %s: %v", name, err)
			}
			subject := authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
			req := read
			req.Subject = subject
			return key, subject, req
		}
		requireAllow := func(req authz.Request, stage string) {
			t.Helper()
			decision, err := fixture.engine.Authorize(ctx, req)
			if err != nil || !decision.Allowed {
				t.Fatalf("%s: Authorize = %+v, %v, want allow", stage, decision, err)
			}
		}
		requireDeny := func(req authz.Request, stage string) {
			t.Helper()
			decision, err := fixture.engine.Authorize(ctx, req)
			if err != nil {
				t.Fatalf("%s: Authorize error: %v", stage, err)
			}
			if decision.Allowed {
				t.Fatalf("%s: Authorize allowed a non-active/expired key; want deny", stage)
			}
		}

		// --- Revoke: warm allow -> revoke -> invalidate -> deny ---
		key, subject, req := newGrantedKey("revoke-me", nil)
		requireAllow(req, "revoke warm")
		if err := fixture.apiKeys.Revoke(ctx, application.ID, key.ID); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		requireDeny(req, "after revoke")

		// --- Disable: warm allow -> disable -> invalidate -> deny ---
		key, subject, req = newGrantedKey("disable-me", nil)
		requireAllow(req, "disable warm")
		if err := fixture.apiKeys.Disable(ctx, application.ID, key.ID); err != nil {
			t.Fatalf("Disable: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		requireDeny(req, "after disable")

		// --- Expire: warm allow -> advance past expiry -> invalidate -> deny ---
		expiresAt := fixture.clock.Now().Add(time.Hour)
		key, subject, req = newGrantedKey("expire-me", &expiresAt)
		requireAllow(req, "expire warm")
		fixture.clock.Advance(2 * time.Hour) // now past expiresAt
		fixture.engine.InvalidateSubject(subject)
		requireDeny(req, "after expiry")
	})
}

// TestEngineHasAnyApplicationAccessAPIKeyLifecycle_AUTH008 proves the
// anti-enumeration any-access read is revocation-aware for API-key subjects
// (P2-005 round-2 quality minor 3): HasAnyApplicationAccess re-derives
// through the same state-filtering domain read the engine's decision path
// uses, so a revoked, disabled, or expired key reports NO access even when
// its grant rows survive — the collection gate's policy 404 therefore cannot
// be held open by a dead credential.
func TestEngineHasAnyApplicationAccessAPIKeyLifecycle_AUTH008(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		// cached=true so the allow answer is served from the warm cache
		// before the state change, proving the deny comes from re-derivation
		// after invalidation (the same control the decision path pins).
		fixture := newAPIKeyReaderFixture(t, handle, true)
		application := fixture.createApplication(t, "acme")

		newGrantedKey := func(name string) (domain.APIKey, authz.Subject) {
			key, _, err := fixture.apiKeys.Create(ctx, application.ID, name, "", nil)
			if err != nil {
				t.Fatalf("Create api key %s: %v", name, err)
			}
			if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
				t.Fatalf("Grant %s: %v", name, err)
			}
			subject := authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
			fixture.engine.InvalidateSubject(subject)
			access, err := fixture.engine.HasAnyApplicationAccess(ctx, application.ID, subject)
			if err != nil || !access {
				t.Fatalf("%s: HasAnyApplicationAccess with a live grant = %t, %v, want true", name, access, err)
			}
			return key, subject
		}
		requireNoAccess := func(subject authz.Subject, stage string) {
			t.Helper()
			access, err := fixture.engine.HasAnyApplicationAccess(ctx, application.ID, subject)
			if err != nil {
				t.Fatalf("%s: HasAnyApplicationAccess error: %v", stage, err)
			}
			if access {
				t.Fatalf("%s: HasAnyApplicationAccess = true for a non-active key whose grant row survives; want false", stage)
			}
		}

		// --- Revoke: warm access -> revoke -> invalidate -> no access ---
		key, subject := newGrantedKey("revoke-me")
		if err := fixture.apiKeys.Revoke(ctx, application.ID, key.ID); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		requireNoAccess(subject, "after revoke")

		// --- Disable: warm access -> disable -> invalidate -> no access ---
		key, subject = newGrantedKey("disable-me")
		if err := fixture.apiKeys.Disable(ctx, application.ID, key.ID); err != nil {
			t.Fatalf("Disable: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		requireNoAccess(subject, "after disable")

		// --- Expire: warm access -> advance past expiry -> invalidate -> no access ---
		expiresAt := fixture.clock.Now().Add(time.Hour)
		key, _, err := fixture.apiKeys.Create(ctx, application.ID, "expire-me", "", &expiresAt)
		if err != nil {
			t.Fatalf("Create api key expire-me: %v", err)
		}
		if _, err := fixture.apiKeys.Grant(ctx, application.ID, key.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("Grant expire-me: %v", err)
		}
		subject = authz.Subject{Kind: authz.SubjectAPIKey, ID: key.ID}
		fixture.engine.InvalidateSubject(subject)
		if access, err := fixture.engine.HasAnyApplicationAccess(ctx, application.ID, subject); err != nil || !access {
			t.Fatalf("expire-me: HasAnyApplicationAccess before expiry = %t, %v, want true", access, err)
		}
		fixture.clock.Advance(2 * time.Hour) // now past expiresAt
		fixture.engine.InvalidateSubject(subject)
		requireNoAccess(subject, "after expiry")
	})
}
