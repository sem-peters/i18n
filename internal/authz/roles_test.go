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

// roleReaderFixture bundles the real stores with the engine wired through
// the P2-002 role-expanded grant reader.
type roleReaderFixture struct {
	handle       *contract.Handle
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	roles        *domain.RoleStore
	engine       *authz.Engine
}

func newRoleReaderFixture(t *testing.T, handle *contract.Handle, cached bool) *roleReaderFixture {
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
	engineOptions := []authz.EngineOption{authz.WithClock(clock.Now)}
	if cached {
		engineOptions = append(engineOptions, authz.WithCache())
	}
	engine := authz.NewEngine(
		authz.NewRoleExpandedGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		engineOptions...,
	)
	return &roleReaderFixture{
		handle: handle, users: users, applications: applications, grants: grants, roles: roles, engine: engine,
	}
}

func (f *roleReaderFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

func (f *roleReaderFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// forEachRoleBackend runs the test body against SQLite always and
// PostgreSQL when a DSN is configured.
func forEachRoleBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			body(t, openTestDB(t, backend))
		})
	}
}

// TestRoleExpandedGrantReaderUnion proves the P2-002 reader unions direct
// grants with role-expanded scopes and deduplicates them, and that the
// engine evaluates role-derived scopes through the identical vocabulary
// path (AUTH-002 allow union, AUTH-004).
func TestRoleExpandedGrantReaderUnion_AUTH004(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newRoleReaderFixture(t, handle, false)
		application := fixture.createApplication(t, "acme")
		user := fixture.createUser(t, "union@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}

		reader := authz.NewRoleExpandedGrantReader(fixture.grants)
		// No grants and no assignments: the empty set, never an error.
		scopes, err := reader.ListGrantScopes(ctx, application.ID, subject)
		if err != nil || len(scopes) != 0 {
			t.Fatalf("empty ListGrantScopes = %+v, %v", scopes, err)
		}

		if _, err := fixture.roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := fixture.roles.Assign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		// A direct grant duplicating a role scope collapses to one entry.
		if _, err := fixture.grants.Grant(ctx, application.ID, user.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		if _, err := fixture.grants.Grant(ctx, application.ID, user.ID, domain.ScopeAuditRead); err != nil {
			t.Fatalf("Grant audit.read: %v", err)
		}
		scopes, err = reader.ListGrantScopes(ctx, application.ID, subject)
		if err != nil {
			t.Fatalf("ListGrantScopes: %v", err)
		}
		if len(scopes) != 2 || scopes[0] != "audit.read" || scopes[1] != "content.read" {
			t.Errorf("ListGrantScopes = %+v, want deduplicated sorted [audit.read content.read]", scopes)
		}

		// The engine allows content read through the role, and the direct
		// audit.read grant independently allows audit reading.
		read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
		decision, err := fixture.engine.Authorize(ctx, read)
		if err != nil || !decision.Allowed {
			t.Errorf("Authorize(content.read via role) = %+v, %v, want allow", decision, err)
		}
		audit := authz.Request{Subject: subject, Action: authz.ActionAuditRead, ApplicationID: application.ID}
		decision, err = fixture.engine.Authorize(ctx, audit)
		if err != nil || !decision.Allowed {
			t.Errorf("Authorize(audit.read direct) = %+v, %v, want allow", decision, err)
		}
		// Read does not imply write even when it arrives through a role.
		write := authz.Request{Subject: subject, Action: authz.ActionContentWrite, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}
		decision, err = fixture.engine.Authorize(ctx, write)
		if err != nil || decision.Allowed {
			t.Errorf("Authorize(content.write) = %+v, %v, want default deny", decision, err)
		}

		// API-key subjects still hold no grants through this reader
		// (P2-004 wires their storage): default-deny, the fail-closed
		// direction.
		apiKeyScopes, err := reader.ListGrantScopes(ctx, application.ID, authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-1"})
		if err != nil || len(apiKeyScopes) != 0 {
			t.Errorf("api-key ListGrantScopes = %+v, %v, want empty", apiKeyScopes, err)
		}
	})
}

// TestRoleExpandedGrantReaderImmediateRevocation proves role revocation is
// immediate through the engine: unassignment and role-grant removal flip a
// prior allow to deny on the very next evaluation, including with the
// decision-input cache enabled when the mutation path invalidates it
// (AUTH-002 cache invalidation, AUTH-004 immediate revocation).
func TestRoleExpandedGrantReaderImmediateRevocation_AUTH004(t *testing.T) {
	t.Parallel()
	forEachRoleBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newRoleReaderFixture(t, handle, true)
		application := fixture.createApplication(t, "acme")
		user := fixture.createUser(t, "revoke@example.test")
		subject := authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
		read := authz.Request{Subject: subject, Action: authz.ActionContentRead, ApplicationID: application.ID, Environment: "prod", Namespace: "backend"}

		if _, err := fixture.roles.CreateFromTemplate(ctx, application.ID, "viewer", "Viewer", domain.RoleTemplateViewer); err != nil {
			t.Fatalf("CreateFromTemplate: %v", err)
		}
		if _, err := fixture.roles.Assign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		decision, err := fixture.engine.Authorize(ctx, read)
		if err != nil || !decision.Allowed {
			t.Fatalf("Authorize after Assign = %+v, %v, want allow", decision, err)
		}

		// Unassign plus the mutation path's invalidation: the next
		// evaluation denies immediately despite the warm cache.
		if err := fixture.roles.Unassign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("Unassign: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		decision, err = fixture.engine.Authorize(ctx, read)
		if err != nil || decision.Allowed {
			t.Errorf("Authorize after Unassign = %+v, %v, want default deny", decision, err)
		}

		// Re-assign, then remove the grant from the role: application-wide
		// invalidation flips every assignee to deny.
		if _, err := fixture.roles.Assign(ctx, application.ID, user.ID, "viewer"); err != nil {
			t.Fatalf("re-Assign: %v", err)
		}
		fixture.engine.InvalidateSubject(subject)
		if decision, err = fixture.engine.Authorize(ctx, read); err != nil || !decision.Allowed {
			t.Fatalf("Authorize after re-Assign = %+v, %v, want allow", decision, err)
		}
		if err := fixture.roles.RemoveGrant(ctx, application.ID, "viewer", domain.ScopeContentRead); err != nil {
			t.Fatalf("RemoveGrant: %v", err)
		}
		fixture.engine.InvalidateApplication(application.ID)
		decision, err = fixture.engine.Authorize(ctx, read)
		if err != nil || decision.Allowed {
			t.Errorf("Authorize after RemoveGrant = %+v, %v, want default deny", decision, err)
		}
	})
}
