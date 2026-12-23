package access_test

import (
	"context"
	"errors"
	"os"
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
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations (ARC-003).
func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: dsn})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// identityUserDirectory adapts the real user directory to the domain's
// identity-agnostic existing-user lookup port.
type identityUserDirectory struct{ store *identity.UserStore }

func (a identityUserDirectory) ExistingUserByID(ctx context.Context, id string) (domain.ExistingUser, error) {
	user, err := a.store.ByID(ctx, id)
	// Map ONLY the not-found sentinel (P2-002 R2, spec minor 1): the former
	// code mapped every error to domain.ErrUserNotFound, which would mask a
	// storage failure as a missing user. Aligns with the conformance
	// suiteUserDirectory adapter.
	if errors.Is(err, identity.ErrUserNotFound) {
		return domain.ExistingUser{}, domain.ErrUserNotFound
	}
	if err != nil {
		return domain.ExistingUser{}, err
	}
	return domain.ExistingUser{ID: user.ID}, nil
}

// serviceFixture bundles the full P2-002 stack over one leg database: the
// real P1-003 user directory, the P1-006/P2-002 domain stores, the P2-001
// engine wired through the role-expanded reader WITH its decision-input
// cache enabled (so invalidation is proven), the shared API-008 primitive,
// and the access service under test.
type serviceFixture struct {
	handle       *contract.Handle
	clock        *testutil.ManualClock
	ulids        *testutil.DeterministicULIDGenerator
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	roles        *domain.RoleStore
	engine       *authz.Engine
	idem         *idempotency.Service
	access       *access.Service
}

func newServiceFixture(t *testing.T, handle *contract.Handle) *serviceFixture {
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
	engine := authz.NewEngine(
		authz.NewRoleExpandedGrantReader(grants),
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
	svc := access.NewService(idem, engine, handle.Backend, lookup, access.WithClock(clock.Now))
	return &serviceFixture{
		handle: handle, clock: clock, ulids: ulids, users: users, applications: applications,
		grants: grants, roles: roles, engine: engine, idem: idem, access: svc,
	}
}

func (f *serviceFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

func (f *serviceFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// nextKey returns a fresh deterministic ULID idempotency key whose timestamp
// is the fixture clock's current instant.
func (f *serviceFixture) nextKey(t *testing.T) string {
	t.Helper()
	key, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

func (f *serviceFixture) authorize(t *testing.T, request authz.Request) authz.Decision {
	t.Helper()
	decision, err := f.engine.Authorize(context.Background(), request)
	if err != nil {
		t.Fatalf("Authorize(%s): %v", request.Action, err)
	}
	return decision
}

func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

// adminSubject is the caller subject used across the service tests. Caller
// authorization (access.manage) is the HTTP layer's concern (P2-014); the
// service tests exercise the mutation and idempotency contract.
func adminSubject(f *serviceFixture) authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: "admin-user"}
}

// TestCreateRoleReplayAndMismatch proves the createRole mutation uses the
// shared API-008 primitive: a same-key same-payload retry replays the
// original 201 without a second write, and the same key with a different
// payload returns 409 idempotency_payload_mismatch without executing
// (API-008).
func TestCreateRoleReplayAndMismatch_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		key := fixture.nextKey(t)

		first, err := fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", "")
		if err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		if first.Replayed || first.Status != 201 {
			t.Fatalf("first = %+v, want first-execution 201", first)
		}
		second, err := fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", "")
		if err != nil {
			t.Fatalf("replay CreateRole: %v", err)
		}
		if !second.Replayed || second.Status != 201 {
			t.Errorf("replay = %+v, want replayed 201", second)
		}
		roles, err := fixture.roles.List(ctx, mustApplicationID(t, fixture, "acme"))
		if err != nil || len(roles) != 1 {
			t.Errorf("roles after replay = %+v, %v; want exactly 1 (no second write)", roles, err)
		}

		// Same key, different payload: 409 and no execution.
		_, err = fixture.access.CreateRole(ctx, caller, "acme", key, "editor", "Editor", "")
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
			t.Errorf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
		}
		roles, _ = fixture.roles.List(ctx, mustApplicationID(t, fixture, "acme"))
		if len(roles) != 1 {
			t.Errorf("roles after mismatch = %d, want 1 (mismatch never executes)", len(roles))
		}
	})
}

// TestExpiry410 proves an expired ULID returns 410 idempotency_key_expired
// without re-executing the mutation (API-008), at the exact inclusive
// boundary.
func TestExpiry410_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		key := fixture.nextKey(t)
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", ""); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		keyULID, err := idempotency.ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := fixture.idem.Policy().ExpiryAt(keyULID)
		// One instant before the boundary still replays.
		fixture.clock.Set(expiry.Add(-time.Millisecond))
		result, err := fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", "")
		if err != nil || !result.Replayed {
			t.Errorf("just before expiry = %+v, %v; want replay", result, err)
		}
		// Exactly at the boundary: 410 without re-execution.
		fixture.clock.Set(expiry)
		_, err = fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", "")
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
			t.Errorf("expiry error = %v, want 410 idempotency_key_expired", err)
		}
		roles, _ := fixture.roles.List(ctx, mustApplicationID(t, fixture, "acme"))
		if len(roles) != 1 {
			t.Errorf("roles after expiry = %d, want 1 (expired key never re-executes)", len(roles))
		}
	})
}

// TestConcurrentSingleFlight proves concurrent identical mutations
// single-flight on the leg backend: exactly one execution, every other
// caller replays, and exactly one role row exists (API-008).
func TestConcurrentSingleFlight_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		key := fixture.nextKey(t)

		const callers = 8
		var replays int64
		var failures int64
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				result, err := fixture.access.CreateRole(ctx, caller, "acme", key, "viewer", "Viewer", "")
				if err != nil {
					atomic.AddInt64(&failures, 1)
					t.Errorf("CreateRole: %v", err)
					return
				}
				if result.Replayed {
					atomic.AddInt64(&replays, 1)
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
		roles, err := fixture.roles.List(ctx, mustApplicationID(t, fixture, "acme"))
		if err != nil || len(roles) != 1 {
			t.Errorf("roles = %+v, %v; want exactly 1", roles, err)
		}
	})
}

// TestAssignRoleImmediateRevocation proves the assignment flow end to end
// through the engine with its cache enabled: assigning a role allows the
// role's scopes immediately, and unassigning through the service denies on
// the very next evaluation because the service invalidates the target
// subject's cached inputs (AUTH-004, AUTH-002).
func TestAssignRoleImmediateRevocation_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "assignee@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
		read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "viewer", "Viewer", "viewer"); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		// Before assignment: default deny.
		if decision := fixture.authorize(t, read); decision.Allowed {
			t.Fatal("Authorize before Assign = allow, want default deny")
		}
		if _, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), user.ID, "viewer"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		if decision := fixture.authorize(t, read); !decision.Allowed {
			t.Error("Authorize after Assign = deny, want allow (immediate)")
		}
		// Duplicate assignment under a fresh key records a 409 outcome.
		dup, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), user.ID, "viewer")
		if err != nil {
			t.Fatalf("duplicate AssignRole: %v", err)
		}
		if dup.Status != 409 || dup.Replayed {
			t.Errorf("duplicate AssignRole = %+v, want first-execution 409", dup)
		}
		// Unassign: immediate denial through the warmed cache.
		if _, err := fixture.access.UnassignRole(ctx, caller, "acme", fixture.nextKey(t), user.ID, "viewer"); err != nil {
			t.Fatalf("UnassignRole: %v", err)
		}
		if decision := fixture.authorize(t, read); decision.Allowed {
			t.Error("Authorize after Unassign = allow, want default deny (immediate revocation)")
		}
	})
}

// TestDirectGrantFlow proves direct user grants work independently of roles
// and revoke immediately through the service's cache invalidation
// (AUTH-004).
func TestDirectGrantFlow_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "direct@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
		write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		if _, err := fixture.access.GrantDirect(ctx, caller, "acme", fixture.nextKey(t), user.ID, domain.Scope("ns:prod:backend:content.write")); err != nil {
			t.Fatalf("GrantDirect: %v", err)
		}
		if decision := fixture.authorize(t, write); !decision.Allowed {
			t.Error("Authorize after GrantDirect = deny, want allow")
		}
		// The namespace-scoped grant never satisfies a whole-environment
		// requirement (fail closed, AUTH-003 inheritance).
		envWrite := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod"}
		if decision := fixture.authorize(t, envWrite); decision.Allowed {
			t.Error("Authorize(whole environment) = allow, want default deny")
		}
		if _, err := fixture.access.RevokeDirect(ctx, caller, "acme", fixture.nextKey(t), user.ID, domain.Scope("ns:prod:backend:content.write")); err != nil {
			t.Fatalf("RevokeDirect: %v", err)
		}
		if decision := fixture.authorize(t, write); decision.Allowed {
			t.Error("Authorize after RevokeDirect = allow, want default deny (immediate)")
		}
	})
}

// TestTemplateCreation proves the Owner template stamps the complete
// application grant set and the Maintainer template deliberately excludes
// the separate access.manage grant (AUTH-004 templates, AUTH-005 separate
// management powers).
func TestTemplateCreation_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		owner := fixture.createUser(t, "owner@example.test")
		maintainer := fixture.createUser(t, "maintainer@example.test")

		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "owner", "Owner", "owner"); err != nil {
			t.Fatalf("CreateRole(owner): %v", err)
		}
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "maintainer", "Maintainer", "maintainer"); err != nil {
			t.Fatalf("CreateRole(maintainer): %v", err)
		}
		if _, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), owner.ID, "owner"); err != nil {
			t.Fatalf("AssignRole(owner): %v", err)
		}
		if _, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), maintainer.ID, "maintainer"); err != nil {
			t.Fatalf("AssignRole(maintainer): %v", err)
		}

		ownerSubject := authz.Subject{Kind: authz.SubjectUser, ID: owner.ID}
		for _, action := range []authz.Action{
			authz.ActionContentRead, authz.ActionContentWrite, authz.ActionStructureManage,
			authz.ActionApplicationManage, authz.ActionAccessManage, authz.ActionAuditRead,
		} {
			request := authz.Request{Subject: ownerSubject, Action: action, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
			if decision := fixture.authorize(t, request); !decision.Allowed {
				t.Errorf("owner Authorize(%s) = deny, want allow (full template)", action)
			}
		}
		maintainerSubject := authz.Subject{Kind: authz.SubjectUser, ID: maintainer.ID}
		if decision := fixture.authorize(t, authz.Request{Subject: maintainerSubject, Action: authz.ActionStructureManage, ApplicationID: application.ID}); !decision.Allowed {
			t.Error("maintainer Authorize(structure.manage) = deny, want allow")
		}
		if decision := fixture.authorize(t, authz.Request{Subject: maintainerSubject, Action: authz.ActionAccessManage, ApplicationID: application.ID}); decision.Allowed {
			t.Error("maintainer Authorize(access.manage) = allow, want deny (separate trusted grant, AUTH-005)")
		}
		// Neither template confers instance powers (AUTH-010 boundary).
		if decision := fixture.authorize(t, authz.Request{Subject: ownerSubject, Action: authz.ActionCreateApplication, Instance: true}); decision.Allowed {
			t.Error("owner Authorize(instance create) = allow, want deny")
		}
	})
}

// TestScopeValidation proves grant issuance rejects scopes outside the
// ADR-0028 vocabulary level rules BEFORE the idempotency flow: a
// mis-leveled form is a 400-class ValidationError and leaves no
// idempotency record, so the same key remains usable for a valid payload.
func TestScopeValidation_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "scope@example.test")
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "editor", "Editor", ""); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}

		key := fixture.nextKey(t)
		// access.manage exists only at application scope (ADR-0028 §2).
		_, err := fixture.access.AddRoleGrant(ctx, caller, "acme", key, "editor", domain.Scope("env:prod:access.manage"))
		var validationErr *access.ValidationError
		if !errors.As(err, &validationErr) {
			t.Fatalf("mis-leveled scope error = %v, want *access.ValidationError", err)
		}
		// No record was created: the same key with a valid payload executes.
		result, err := fixture.access.AddRoleGrant(ctx, caller, "acme", key, "editor", domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("AddRoleGrant with valid scope after rejection: %v", err)
		}
		if result.Replayed || result.Status != 200 {
			t.Errorf("valid AddRoleGrant = %+v, want first-execution 200", result)
		}
		// Unknown capabilities and malformed shapes are rejected too.
		for _, scope := range []domain.Scope{"content.delete", "env:prod:content.read:extra", "not a scope"} {
			if _, err := fixture.access.GrantDirect(ctx, caller, "acme", fixture.nextKey(t), user.ID, scope); !errors.As(err, &validationErr) {
				t.Errorf("GrantDirect(%q) error = %v, want *access.ValidationError", scope, err)
			}
		}
	})
}

// TestRecordedFailureReplay proves a domain-state failure (missing role) is
// recorded as a known-failure outcome and replayed: a same-key retry
// replays the original 404 even after the role is created — an intentional
// retry requires a fresh ULID (API-008, ADR-0019).
func TestRecordedFailureReplay_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "failure@example.test")
		key := fixture.nextKey(t)

		first, err := fixture.access.AssignRole(ctx, caller, "acme", key, user.ID, "missing")
		if err != nil {
			t.Fatalf("AssignRole(missing role): %v", err)
		}
		if first.Status != 404 || first.Replayed {
			t.Fatalf("first = %+v, want first-execution 404", first)
		}
		// Create the role, then retry the SAME key: the recorded 404
		// replays; the mutation is not re-executed.
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "missing", "Now Exists", ""); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		second, err := fixture.access.AssignRole(ctx, caller, "acme", key, user.ID, "missing")
		if err != nil {
			t.Fatalf("retry AssignRole: %v", err)
		}
		if !second.Replayed || second.Status != 404 {
			t.Errorf("retry = %+v, want replayed 404", second)
		}
		assignments, err := fixture.roles.ListAssignmentsForUser(ctx, mustApplicationID(t, fixture, "acme"), user.ID)
		if err != nil || len(assignments) != 0 {
			t.Errorf("assignments = %+v, %v; want none (recorded failure never re-executes)", assignments, err)
		}
		// A fresh ULID executes against the now-existing role.
		third, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), user.ID, "missing")
		if err != nil {
			t.Fatalf("fresh-key AssignRole: %v", err)
		}
		if third.Status != 200 || third.Replayed {
			t.Errorf("fresh-key AssignRole = %+v, want first-execution 200", third)
		}
	})
}

// TestCrossApplicationIsolation proves roles are application-scoped: a role
// defined in one application cannot be assigned in another, and an
// assignment in one application grants nothing in another (AUTH-004,
// DOM-001 isolation).
func TestCrossApplicationIsolation_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		appA := fixture.createApplication(t, "app-a")
		appB := fixture.createApplication(t, "app-b")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "isolated@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}

		if _, err := fixture.access.CreateRole(ctx, caller, "app-a", fixture.nextKey(t), "viewer", "Viewer", "viewer"); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		// Assigning app-a's role inside app-b records a 404 outcome.
		result, err := fixture.access.AssignRole(ctx, caller, "app-b", fixture.nextKey(t), user.ID, "viewer")
		if err != nil {
			t.Fatalf("AssignRole cross-application: %v", err)
		}
		if result.Status != 404 {
			t.Errorf("cross-application AssignRole = %+v, want 404", result)
		}
		// Assign in app-a: access in app-a only, none in app-b.
		if _, err := fixture.access.AssignRole(ctx, caller, "app-a", fixture.nextKey(t), user.ID, "viewer"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		readA := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appA.ID, Environment: "prod", Namespace: "backend"}
		readB := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: appB.ID, Environment: "prod", Namespace: "backend"}
		if decision := fixture.authorize(t, readA); !decision.Allowed {
			t.Error("Authorize(app-a) = deny, want allow")
		}
		if decision := fixture.authorize(t, readB); decision.Allowed {
			t.Error("Authorize(app-b) = allow, want default deny (cross-application isolation)")
		}
	})
}

// TestRoleEditingImmediateEffect proves editing a role's grant set changes
// every assignee's effective access immediately through the service's
// application-wide cache invalidation (AUTH-004 role editing, AUTH-002).
func TestRoleEditingImmediateEffect_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "editor@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
		write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "editor", "Editor", "viewer"); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		if _, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), user.ID, "editor"); err != nil {
			t.Fatalf("AssignRole: %v", err)
		}
		if decision := fixture.authorize(t, write); decision.Allowed {
			t.Fatal("Authorize before role edit = allow, want deny (viewer has no write)")
		}
		// Editing the role grants write to every assignee immediately.
		if _, err := fixture.access.AddRoleGrant(ctx, caller, "acme", fixture.nextKey(t), "editor", domain.ScopeContentWrite); err != nil {
			t.Fatalf("AddRoleGrant: %v", err)
		}
		if decision := fixture.authorize(t, write); !decision.Allowed {
			t.Error("Authorize after AddRoleGrant = deny, want allow (immediate)")
		}
		// Removing the grant revokes it immediately.
		if _, err := fixture.access.RemoveRoleGrant(ctx, caller, "acme", fixture.nextKey(t), "editor", domain.ScopeContentWrite); err != nil {
			t.Fatalf("RemoveRoleGrant: %v", err)
		}
		if decision := fixture.authorize(t, write); decision.Allowed {
			t.Error("Authorize after RemoveRoleGrant = allow, want deny (immediate)")
		}
		// Deleting the role revokes everything it bundled.
		if _, err := fixture.access.DeleteRole(ctx, caller, "acme", fixture.nextKey(t), "editor"); err != nil {
			t.Fatalf("DeleteRole: %v", err)
		}
		read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
		if decision := fixture.authorize(t, read); decision.Allowed {
			t.Error("Authorize after DeleteRole = allow, want deny (cascade revocation)")
		}
	})
}

// mustApplicationID resolves the application's ID through the real store.
func mustApplicationID(t *testing.T, fixture *serviceFixture, slug string) string {
	t.Helper()
	application, err := fixture.applications.BySlug(context.Background(), slug)
	if err != nil {
		t.Fatalf("BySlug(%s): %v", slug, err)
	}
	return application.ID
}

// opContractCase describes one operation's idempotency-contract exercise
// (P2-002 review F4a): setup builds prerequisites and returns the target
// user ID ("" for non-user operations); invoke and mismatch call the
// operation with the same ULID key but different valid payloads; countRows
// captures the relevant table's row count so replay, mismatch, and expiry
// can be proven to write nothing.
type opContractCase struct {
	name       string
	setup      func(t *testing.T, f *serviceFixture, caller authz.Subject) (userID string)
	invoke     func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error)
	mismatch   func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error)
	wantStatus int
	countRows  func(t *testing.T, f *serviceFixture) int
}

// countTable returns a row counter for one table. Each subtest runs against
// a fresh isolated database, so the absolute count is meaningful.
func countTable(table string) func(t *testing.T, f *serviceFixture) int {
	return func(t *testing.T, f *serviceFixture) int {
		t.Helper()
		var count int
		if err := f.handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return count
	}
}

// TestIdempotencyContractAllOperations_API008 is the table-driven
// idempotency-contract proof for ALL nine access mutations (P2-002 review
// F4a): for each operation it proves (1) the happy path executes once with
// the expected status, (2) a same-key same-payload retry replays the
// original status without a second write, (3) the same key with a different
// valid payload returns 409 idempotency_payload_mismatch without executing,
// and (4) at the ULID expiry boundary the key returns 410
// idempotency_key_expired without re-executing.
func TestIdempotencyContractAllOperations_API008(t *testing.T) {
	t.Parallel()
	bg := context.Background()

	// setupApp creates the application every case needs.
	setupApp := func(t *testing.T, f *serviceFixture) {
		t.Helper()
		f.createApplication(t, "acme")
	}
	// setupRole additionally creates the "viewer" role through the service.
	setupRole := func(t *testing.T, f *serviceFixture, caller authz.Subject) {
		t.Helper()
		setupApp(t, f)
		if _, err := f.access.CreateRole(bg, caller, "acme", f.nextKey(t), "viewer", "Viewer", ""); err != nil {
			t.Fatalf("setup CreateRole: %v", err)
		}
	}
	setupUser := func(t *testing.T, f *serviceFixture) string {
		t.Helper()
		return f.createUser(t, "target@example.test").ID
	}

	cases := []opContractCase{
		{
			name: "createRole",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupApp(t, f)
				return ""
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.CreateRole(bg, caller, "acme", key, "viewer", "Viewer", "")
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.CreateRole(bg, caller, "acme", key, "editor", "Editor", "")
			},
			wantStatus: 201,
			countRows:  countTable("application_roles"),
		},
		{
			name: "deleteRole",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				return ""
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.DeleteRole(bg, caller, "acme", key, "viewer")
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.DeleteRole(bg, caller, "acme", key, "other")
			},
			wantStatus: 200,
			countRows:  countTable("application_roles"),
		},
		{
			name: "updateRoleDisplayName",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				return ""
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.UpdateRoleDisplayName(bg, caller, "acme", key, "viewer", "New Name")
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.UpdateRoleDisplayName(bg, caller, "acme", key, "viewer", "Other Name")
			},
			wantStatus: 200,
			countRows:  countTable("application_roles"),
		},
		{
			name: "addRoleGrant",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				return ""
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.AddRoleGrant(bg, caller, "acme", key, "viewer", domain.ScopeContentRead)
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.AddRoleGrant(bg, caller, "acme", key, "viewer", domain.ScopeContentWrite)
			},
			wantStatus: 200,
			countRows:  countTable("application_role_grants"),
		},
		{
			name: "removeRoleGrant",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				if _, err := f.access.AddRoleGrant(bg, caller, "acme", f.nextKey(t), "viewer", domain.ScopeContentRead); err != nil {
					t.Fatalf("setup AddRoleGrant: %v", err)
				}
				return ""
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.RemoveRoleGrant(bg, caller, "acme", key, "viewer", domain.ScopeContentRead)
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, _ string) (idempotency.Result, error) {
				return f.access.RemoveRoleGrant(bg, caller, "acme", key, "viewer", domain.ScopeContentWrite)
			},
			wantStatus: 200,
			countRows:  countTable("application_role_grants"),
		},
		{
			name: "assignRole",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				return setupUser(t, f)
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.AssignRole(bg, caller, "acme", key, userID, "viewer")
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.AssignRole(bg, caller, "acme", key, userID, "other")
			},
			wantStatus: 200,
			countRows:  countTable("application_role_assignments"),
		},
		{
			name: "unassignRole",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupRole(t, f, caller)
				userID := setupUser(t, f)
				if _, err := f.access.AssignRole(bg, caller, "acme", f.nextKey(t), userID, "viewer"); err != nil {
					t.Fatalf("setup AssignRole: %v", err)
				}
				return userID
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.UnassignRole(bg, caller, "acme", key, userID, "viewer")
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.UnassignRole(bg, caller, "acme", key, userID, "other")
			},
			wantStatus: 200,
			countRows:  countTable("application_role_assignments"),
		},
		{
			name: "grantDirect",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupApp(t, f)
				return setupUser(t, f)
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.GrantDirect(bg, caller, "acme", key, userID, domain.ScopeContentRead)
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.GrantDirect(bg, caller, "acme", key, userID, domain.ScopeContentWrite)
			},
			wantStatus: 200,
			countRows:  countTable("application_grants"),
		},
		{
			name: "revokeDirect",
			setup: func(t *testing.T, f *serviceFixture, caller authz.Subject) string {
				setupApp(t, f)
				userID := setupUser(t, f)
				if _, err := f.access.GrantDirect(bg, caller, "acme", f.nextKey(t), userID, domain.ScopeContentRead); err != nil {
					t.Fatalf("setup GrantDirect: %v", err)
				}
				return userID
			},
			invoke: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.RevokeDirect(bg, caller, "acme", key, userID, domain.ScopeContentRead)
			},
			mismatch: func(f *serviceFixture, caller authz.Subject, key, userID string) (idempotency.Result, error) {
				return f.access.RevokeDirect(bg, caller, "acme", key, userID, domain.ScopeContentWrite)
			},
			wantStatus: 200,
			countRows:  countTable("application_grants"),
		},
	}

	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					// A fresh isolated database per operation keeps the row-count
					// assertions absolute.
					fixture := newServiceFixture(t, openTestDB(t, backend))
					caller := adminSubject(fixture)
					userID := tc.setup(t, fixture, caller)
					key := fixture.nextKey(t)

					// (1) Happy path: exactly one execution at the expected status.
					first, err := tc.invoke(fixture, caller, key, userID)
					if err != nil {
						t.Fatalf("first invoke: %v", err)
					}
					if first.Replayed || first.Status != tc.wantStatus {
						t.Fatalf("first = %+v, want first-execution %d", first, tc.wantStatus)
					}
					rowsAfterFirst := tc.countRows(t, fixture)

					// (2) Replay: same key and payload replays without a write.
					second, err := tc.invoke(fixture, caller, key, userID)
					if err != nil {
						t.Fatalf("replay invoke: %v", err)
					}
					if !second.Replayed || second.Status != tc.wantStatus {
						t.Errorf("replay = %+v, want replayed %d", second, tc.wantStatus)
					}
					if got := tc.countRows(t, fixture); got != rowsAfterFirst {
						t.Errorf("rows after replay = %d, want %d (replay must not re-execute)", got, rowsAfterFirst)
					}

					// (3) Payload mismatch: same key, different valid payload.
					_, err = tc.mismatch(fixture, caller, key, userID)
					var contractErr *idempotency.Error
					if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
						t.Errorf("mismatch error = %v, want 409 idempotency_payload_mismatch", err)
					}
					if got := tc.countRows(t, fixture); got != rowsAfterFirst {
						t.Errorf("rows after mismatch = %d, want %d (mismatch must not execute)", got, rowsAfterFirst)
					}

					// (4) Expiry: at the ULID expiry boundary the key is rejected
					// without re-execution.
					keyULID, err := idempotency.ParseULID(key)
					if err != nil {
						t.Fatalf("ParseULID: %v", err)
					}
					fixture.clock.Set(fixture.idem.Policy().ExpiryAt(keyULID))
					_, err = tc.invoke(fixture, caller, key, userID)
					if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
						t.Errorf("expiry error = %v, want 410 idempotency_key_expired", err)
					}
					if got := tc.countRows(t, fixture); got != rowsAfterFirst {
						t.Errorf("rows after expiry = %d, want %d (expired key must not re-execute)", got, rowsAfterFirst)
					}
				})
			}
		})
	}
}

// TestUpdateRoleDisplayName_AUTH004 proves the display-name mutation
// (P2-002 review F4b): it updates the mutable name, records a 404 for a
// missing role, replays on a same-key retry, and leaves effective grants
// untouched.
func TestUpdateRoleDisplayName_AUTH004(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		application := fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "viewer", "Viewer", "viewer"); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		key := fixture.nextKey(t)
		result, err := fixture.access.UpdateRoleDisplayName(ctx, caller, "acme", key, "viewer", "Read Only")
		if err != nil {
			t.Fatalf("UpdateRoleDisplayName: %v", err)
		}
		if result.Replayed || result.Status != 200 {
			t.Fatalf("UpdateRoleDisplayName = %+v, want first-execution 200", result)
		}
		role, err := fixture.roles.Get(ctx, application.ID, "viewer")
		if err != nil || role.DisplayName != "Read Only" {
			t.Errorf("role after update = %+v, %v; want display name %q", role, err, "Read Only")
		}
		// Same-key retry replays without re-executing.
		replay, err := fixture.access.UpdateRoleDisplayName(ctx, caller, "acme", key, "viewer", "Read Only")
		if err != nil || !replay.Replayed || replay.Status != 200 {
			t.Errorf("replay = %+v, %v; want replayed 200", replay, err)
		}
		// A missing role records a 404 outcome.
		missing, err := fixture.access.UpdateRoleDisplayName(ctx, caller, "acme", fixture.nextKey(t), "missing", "X")
		if err != nil {
			t.Fatalf("UpdateRoleDisplayName(missing): %v", err)
		}
		if missing.Status != 404 {
			t.Errorf("UpdateRoleDisplayName(missing) = %+v, want 404", missing)
		}
		// An invalid display name is a request-shape ValidationError.
		_, err = fixture.access.UpdateRoleDisplayName(ctx, caller, "acme", fixture.nextKey(t), "viewer", "  padded  ")
		var validationErr *access.ValidationError
		if !errors.As(err, &validationErr) {
			t.Errorf("invalid display name error = %v, want *access.ValidationError", err)
		}
	})
}

// TestValidationTaxonomy proves every request-shape rejection has the single
// *ValidationError shape (P2-002 review F1) and never burns the ULID key:
// after a rejection the same key executes a valid payload. It also proves a
// malformed target user ID reports ErrInvalidUserID, not ErrUserNotFound
// (spec minor 2), and a malformed application slug is rejected before any
// record exists (F1b).
func TestValidationTaxonomy(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newServiceFixture(t, handle)
		fixture.createApplication(t, "acme")
		caller := adminSubject(fixture)
		user := fixture.createUser(t, "taxonomy@example.test")
		if _, err := fixture.access.CreateRole(ctx, caller, "acme", fixture.nextKey(t), "viewer", "Viewer", ""); err != nil {
			t.Fatalf("CreateRole: %v", err)
		}

		var validationErr *access.ValidationError

		// Malformed application slug: rejected before the idempotency flow.
		key := fixture.nextKey(t)
		_, err := fixture.access.DeleteRole(ctx, caller, "Invalid_Slug", key, "viewer")
		if !errors.As(err, &validationErr) {
			t.Fatalf("malformed application slug error = %v, want *ValidationError", err)
		}
		if !errors.Is(err, domain.ErrInvalidSlug) {
			t.Errorf("malformed slug error does not unwrap to ErrInvalidSlug: %v", err)
		}
		// The same key remains usable: no record was burned (F1b).
		if _, err := fixture.access.DeleteRole(ctx, caller, "acme", key, "viewer"); err != nil {
			t.Errorf("valid DeleteRole after slug rejection: %v (key was burned)", err)
		}

		// Empty target user ID: ErrInvalidUserID, not ErrUserNotFound.
		_, err = fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), "", "viewer")
		if !errors.As(err, &validationErr) {
			t.Fatalf("empty userID error = %v, want *ValidationError", err)
		}
		if !errors.Is(err, access.ErrInvalidUserID) {
			t.Errorf("empty userID error does not unwrap to ErrInvalidUserID: %v", err)
		}
		if errors.Is(err, domain.ErrUserNotFound) {
			t.Errorf("empty userID error must not be ErrUserNotFound (spec minor 2): %v", err)
		}
		// A malformed (bad-character) user ID is rejected the same way.
		_, err = fixture.access.GrantDirect(ctx, caller, "acme", fixture.nextKey(t), "bad id!", domain.ScopeContentRead)
		if !errors.As(err, &validationErr) || !errors.Is(err, access.ErrInvalidUserID) {
			t.Errorf("malformed userID error = %v, want ValidationError wrapping ErrInvalidUserID", err)
		}
		// A well-formed but unknown user ID is a RECORDED 404 outcome (domain
		// state), not a request-shape error — the distinction matters.
		result, err := fixture.access.AssignRole(ctx, caller, "acme", fixture.nextKey(t), "01MISSING0000000000000001", "viewer")
		if err != nil {
			t.Fatalf("AssignRole(unknown user): %v", err)
		}
		if result.Status != 404 {
			t.Errorf("AssignRole(unknown user) = %+v, want recorded 404", result)
		}

		// An invalid caller subject is a ValidationError too.
		_, err = fixture.access.DeleteRole(ctx, authz.Subject{Kind: authz.SubjectUser, ID: ""}, "acme", fixture.nextKey(t), "viewer")
		if !errors.As(err, &validationErr) {
			t.Errorf("invalid caller error = %v, want *ValidationError", err)
		}
		_ = user
	})
}
