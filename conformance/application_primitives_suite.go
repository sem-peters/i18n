package conformance

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// ApplicationPrimitivesSuite is the executable mapping for `make conformance
// SUITE=application_primitives` (implementation plan P1-006, REQ DOM-001,
// DOM-002, DOM-003, with approved revision metadata for DOM-011). It runs the
// real dual-backend application/membership/grant/approved-revision metadata
// behavior of the internal/domain primitives against the production
// migrations on every selected backend leg.
//
// Per the P1-006 plan text, the suite claims only real dual-backend
// application/membership/grant/approved-revision metadata behavior. It claims
// no language/namespace/environment behavior (P1-007/P1-008/P1-009), no
// public application-creation endpoint (P2-013), no instance-administrator
// authorization decision (P2-001), and no full aggregate orchestration
// (P2-013); the shared-descriptor, consumer-port, route-absence, and
// orchestration-absence goldens live in `make test` (internal/domain tests).
func ApplicationPrimitivesSuite() Suite {
	return Suite{
		Name: "application_primitives",
		Cases: []Case{
			{Name: "application_crud", Requirements: []string{"DOM-002", "DOM-003"}, Run: applicationPrimitivesCRUD},
			{Name: "slug_immutability", Requirements: []string{"DOM-002"}, Run: applicationPrimitivesSlugImmutability},
			{Name: "membership_and_initial_owner", Requirements: []string{"DOM-001", "DOM-003"}, Run: applicationPrimitivesMembershipAndInitialOwner},
			{Name: "grant_persistence", Requirements: []string{"DOM-003"}, Run: applicationPrimitivesGrantPersistence},
			{Name: "approved_revision_metadata", Requirements: []string{"DOM-011"}, Run: applicationPrimitivesApprovedRevisionMetadata},
			{Name: "existing_user_lookup_identity_agnostic", Requirements: []string{"DOM-003", "AUTH-001"}, Run: applicationPrimitivesExistingUserLookup},
			{Name: "atomic_initial_owner_rollback", Requirements: []string{"DOM-003"}, Run: applicationPrimitivesAtomicRollback},
			{Name: "no_implicit_structure_rows", Requirements: []string{"DOM-003"}, Run: applicationPrimitivesNoImplicitStructureRows},
		},
	}
}

// applicationFixture bundles the domain stores and the real P1-003 user
// directory for one suite case on one backend leg.
type applicationFixture struct {
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	memberships  *domain.MembershipStore
	users        *identity.UserStore
	lookup       domain.ExistingUserLookup
}

// suiteUserDirectory adapts the real P1-003 user directory to the domain's
// identity-agnostic ExistingUserLookup port. The adapter lives in the harness
// (composition scope), not in the domain package, so the domain package never
// imports the identity package.
type suiteUserDirectory struct {
	store *identity.UserStore
}

// ExistingUserByID implements domain.ExistingUserLookup over
// identity.UserStore.ByID, mapping the directory sentinel to the domain
// sentinel and returning identity data only.
func (a suiteUserDirectory) ExistingUserByID(ctx context.Context, id string) (domain.ExistingUser, error) {
	user, err := a.store.ByID(ctx, id)
	if errors.Is(err, identity.ErrUserNotFound) {
		return domain.ExistingUser{}, domain.ErrUserNotFound
	}
	if err != nil {
		return domain.ExistingUser{}, err
	}
	return domain.ExistingUser{ID: user.ID}, nil
}

// dummyPasswordHash is a fixed non-empty PHC-shaped string. UserStore.Create
// only requires a non-empty hash and this suite never authenticates; login
// behavior is P1-003 scope.
const dummyPasswordHash = "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g"

// newApplicationFixture applies the production migrations and builds the
// domain stores over the leg database with the leg's manual clock and
// deterministic ULID generator.
func newApplicationFixture(t *testing.T, ctx *Context) *applicationFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	options := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	users := identity.NewUserStore(ctx.DB, ctx.Backend,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	lookup := suiteUserDirectory{store: users}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend, options...)
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, options...)
	memberships := domain.NewMembershipStore(ctx.DB, ctx.Backend, grants, lookup, options...)
	return &applicationFixture{
		applications: applications,
		grants:       grants,
		memberships:  memberships,
		users:        users,
		lookup:       lookup,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *applicationFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createApplication creates an application through the domain store.
func (f *applicationFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// countTable returns the row count of one table on the leg database.
func countTable(t *testing.T, ctx *Context, table string) int {
	t.Helper()
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count rows in %s: %v", table, err)
	}
	return count
}

// applicationPrimitivesCRUD proves real dual-backend application CRUD:
// create, get by slug/ID, deterministic list, mutable display name, unique
// instance-wide slug, and grammar validation (DOM-002, DOM-003).
func applicationPrimitivesCRUD(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()

	application, err := fixture.applications.Create(background, "my-app", "My App")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if application.ID == "" || len(application.ID) != 26 {
		t.Errorf("application ID = %q, want a 26-character ULID", application.ID)
	}
	if !application.CreatedAt.Equal(ctx.Clock.Now()) {
		t.Errorf("CreatedAt = %v, want the leg clock %v", application.CreatedAt, ctx.Clock.Now())
	}

	bySlug, err := fixture.applications.BySlug(background, "my-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	if bySlug.ID != application.ID || bySlug.DisplayName != "My App" {
		t.Errorf("BySlug = %+v, want %+v", bySlug, application)
	}
	byID, err := fixture.applications.ByID(background, application.ID)
	if err != nil {
		t.Fatalf("ByID: %v", err)
	}
	if byID.Slug != "my-app" {
		t.Errorf("ByID slug = %q, want my-app", byID.Slug)
	}

	if _, err := fixture.applications.Create(background, "another-app", "Another App"); err != nil {
		t.Fatalf("Create second: %v", err)
	}
	list, err := fixture.applications.List(background)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].Slug != "another-app" || list[1].Slug != "my-app" {
		t.Errorf("List = %+v, want [another-app my-app] in slug order", list)
	}

	// Display names are mutable.
	ctx.Clock.Advance(1000)
	updated, err := fixture.applications.UpdateDisplayName(background, application.ID, "Renamed App")
	if err != nil {
		t.Fatalf("UpdateDisplayName: %v", err)
	}
	if updated.DisplayName != "Renamed App" || updated.Slug != "my-app" {
		t.Errorf("updated = %+v, want display-name change only", updated)
	}

	// Application slugs are instance-unique (DOM-002).
	if _, err := fixture.applications.Create(background, "my-app", "Duplicate"); !errors.Is(err, domain.ErrDuplicateApplicationSlug) {
		t.Errorf("duplicate slug error = %v, want ErrDuplicateApplicationSlug", err)
	}
	// Slug grammar is validated before persistence (ADR-0006).
	for _, slug := range []string{"", "-app", "app-", "my--app", "MyApp", "my_app", "café", "a/b"} {
		if _, err := fixture.applications.Create(background, slug, "Name"); !errors.Is(err, domain.ErrInvalidSlug) {
			t.Errorf("Create(%q) error = %v, want ErrInvalidSlug", slug, err)
		}
	}
	if _, err := fixture.applications.BySlug(background, "missing"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("BySlug missing error = %v, want ErrApplicationNotFound", err)
	}
}

// applicationPrimitivesSlugImmutability proves slug immutability is enforced
// at the persistence layer on both backends: an explicit slug change is
// rejected with ErrImmutableSlug and the stored row is untouched (DOM-002).
func applicationPrimitivesSlugImmutability(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "immutable-app")

	_, err := fixture.applications.Save(background, domain.Application{
		ID:          application.ID,
		Slug:        "renamed-app",
		DisplayName: "Renamed",
	})
	if !errors.Is(err, domain.ErrImmutableSlug) {
		t.Fatalf("Save with changed slug error = %v, want ErrImmutableSlug", err)
	}
	stored, err := fixture.applications.ByID(background, application.ID)
	if err != nil {
		t.Fatalf("ByID: %v", err)
	}
	if stored.Slug != "immutable-app" || stored.DisplayName != "Suite Application" {
		t.Errorf("stored row changed after rejected save: %+v", stored)
	}
	// The slug remains resolvable by its original value and not by the
	// rejected one.
	if _, err := fixture.applications.BySlug(background, "immutable-app"); err != nil {
		t.Errorf("BySlug original: %v", err)
	}
	if _, err := fixture.applications.BySlug(background, "renamed-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("BySlug rejected slug error = %v, want ErrApplicationNotFound", err)
	}
}

// applicationPrimitivesMembershipAndInitialOwner proves direct membership
// (DOM-001) and initial-Owner designation with full-grant persistence
// (DOM-003) on both backends: one call persists the membership and the
// complete application-level grant set, and nothing else.
func applicationPrimitivesMembershipAndInitialOwner(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "owner-app")
	owner := fixture.createUser(t, "owner@example.test")
	bystander := fixture.createUser(t, "bystander@example.test")

	membership, err := fixture.memberships.DesignateInitialOwner(background, application.ID, owner.ID)
	if err != nil {
		t.Fatalf("DesignateInitialOwner: %v", err)
	}
	if membership.ApplicationID != application.ID || membership.UserID != owner.ID {
		t.Errorf("membership = %+v", membership)
	}

	// Exactly one membership exists: no implicit memberships beyond the
	// initial Owner (DOM-003).
	all, err := fixture.memberships.ListForApplication(background, application.ID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if len(all) != 1 || all[0].UserID != owner.ID {
		t.Errorf("memberships = %+v, want exactly the initial Owner", all)
	}

	// The full application-level grant set persisted for the Owner.
	wantScopes := domain.FullApplicationGrantScopes()
	ownerGrants, err := fixture.grants.ListForUser(background, application.ID, owner.ID)
	if err != nil {
		t.Fatalf("ListForUser grants: %v", err)
	}
	if len(ownerGrants) != len(wantScopes) {
		t.Fatalf("owner grants = %d, want the full set of %d", len(ownerGrants), len(wantScopes))
	}
	for _, scope := range wantScopes {
		has, err := fixture.grants.Has(background, application.ID, owner.ID, scope)
		if err != nil || !has {
			t.Errorf("Has(%q) = %t, %v, want true, nil", scope, has, err)
		}
	}
	bystanderGrants, err := fixture.grants.ListForUser(background, application.ID, bystander.ID)
	if err != nil {
		t.Fatalf("ListForUser bystander: %v", err)
	}
	if len(bystanderGrants) != 0 {
		t.Errorf("bystander grants = %d, want 0 (no implicit grants)", len(bystanderGrants))
	}

	// A second designation of the same user is a duplicate and writes nothing.
	if _, err := fixture.memberships.DesignateInitialOwner(background, application.ID, owner.ID); !errors.Is(err, domain.ErrDuplicateMembership) {
		t.Errorf("second designation error = %v, want ErrDuplicateMembership", err)
	}
	if got := countTable(t, ctx, "application_grants"); got != len(wantScopes) {
		t.Errorf("grant rows after duplicate designation = %d, want %d", got, len(wantScopes))
	}

	// Plain membership adds are direct and application-scoped (DOM-001).
	second := fixture.createApplication(t, "second-app")
	if _, err := fixture.memberships.Add(background, second.ID, bystander.ID); err != nil {
		t.Fatalf("Add membership: %v", err)
	}
	if exists, _ := fixture.memberships.Exists(background, second.ID, bystander.ID); !exists {
		t.Error("added membership does not exist")
	}
	if exists, _ := fixture.memberships.Exists(background, application.ID, bystander.ID); exists {
		t.Error("membership leaked across applications")
	}

	// Unknown users and applications are domain sentinels.
	if _, err := fixture.memberships.Add(background, application.ID, "01MISSING000000000000000001"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("Add unknown user error = %v, want ErrUserNotFound", err)
	}
	if _, err := fixture.memberships.Add(background, "01MISSING000000000000000001", owner.ID); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Add unknown application error = %v, want ErrApplicationNotFound", err)
	}
}

// applicationPrimitivesGrantPersistence proves application-level grant
// persistence on both backends: grant, has, list, duplicate rejection,
// revocation, and cross-application isolation (DOM-003).
func applicationPrimitivesGrantPersistence(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "grant-app")
	other := fixture.createApplication(t, "other-app")
	user := fixture.createUser(t, "grantee@example.test")

	if _, err := fixture.grants.Grant(background, application.ID, user.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if has, _ := fixture.grants.Has(background, application.ID, user.ID, domain.ScopeContentRead); !has {
		t.Error("grant not present after Grant")
	}
	if _, err := fixture.grants.Grant(background, application.ID, user.ID, domain.ScopeContentRead); !errors.Is(err, domain.ErrDuplicateGrant) {
		t.Errorf("duplicate Grant error = %v, want ErrDuplicateGrant", err)
	}
	// The same user and scope in another application is independent.
	if _, err := fixture.grants.Grant(background, other.ID, user.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("Grant in second application: %v", err)
	}
	if err := fixture.grants.Revoke(background, application.ID, user.ID, domain.ScopeContentRead); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if has, _ := fixture.grants.Has(background, application.ID, user.ID, domain.ScopeContentRead); has {
		t.Error("grant still present after Revoke")
	}
	if has, _ := fixture.grants.Has(background, other.ID, user.ID, domain.ScopeContentRead); !has {
		t.Error("revocation leaked across applications")
	}
	if err := fixture.grants.Revoke(background, application.ID, user.ID, domain.ScopeContentRead); !errors.Is(err, domain.ErrGrantNotFound) {
		t.Errorf("second Revoke error = %v, want ErrGrantNotFound", err)
	}
	if _, err := fixture.grants.Grant(background, application.ID, "01MISSING000000000000000001", domain.ScopeContentRead); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("Grant unknown user error = %v, want ErrUserNotFound", err)
	}
}

// applicationPrimitivesApprovedRevisionMetadata proves the approved revision
// metadata primitive (DOM-011) on both backends: the revision row is created
// atomically with the application at the approved defaults, allocation is
// atomic and monotonic, and unrelated applications are unaffected.
func applicationPrimitivesApprovedRevisionMetadata(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "revision-app")
	other := fixture.createApplication(t, "other-app")

	revisions, err := fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if revisions.StructureRevision != domain.InitialStructureRevision || revisions.RealtimeSequence != domain.InitialRealtimeSequence {
		t.Errorf("initial revisions = %+v, want structure %d sequence %d",
			revisions, domain.InitialStructureRevision, domain.InitialRealtimeSequence)
	}

	next, err := fixture.applications.AdvanceStructureRevision(background, application.ID)
	if err != nil {
		t.Fatalf("AdvanceStructureRevision: %v", err)
	}
	if next != 2 {
		t.Errorf("AdvanceStructureRevision = %d, want 2", next)
	}
	sequence, err := fixture.applications.AdvanceRealtimeSequence(background, application.ID)
	if err != nil {
		t.Fatalf("AdvanceRealtimeSequence: %v", err)
	}
	if sequence != 1 {
		t.Errorf("AdvanceRealtimeSequence = %d, want 1", sequence)
	}
	revisions, err = fixture.applications.Revisions(background, application.ID)
	if err != nil {
		t.Fatalf("Revisions after advances: %v", err)
	}
	if revisions.StructureRevision != 2 || revisions.RealtimeSequence != 1 {
		t.Errorf("revisions after advances = %+v, want structure 2 sequence 1", revisions)
	}

	// Unrelated applications must not invalidate an operation (DOM-011).
	otherRevisions, err := fixture.applications.Revisions(background, other.ID)
	if err != nil {
		t.Fatalf("Revisions other: %v", err)
	}
	if otherRevisions.StructureRevision != domain.InitialStructureRevision || otherRevisions.RealtimeSequence != domain.InitialRealtimeSequence {
		t.Errorf("other application revisions = %+v, want untouched defaults", otherRevisions)
	}
	if _, err := fixture.applications.Revisions(background, "01MISSING000000000000000001"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("Revisions missing error = %v, want ErrApplicationNotFound", err)
	}
}

// applicationPrimitivesExistingUserLookup proves the identity-agnostic
// existing-user lookup port over the real P1-003 user directory on both
// backends: a local-password account and an OIDC-only-shaped account (no
// local credential row) resolve identically by ID, and unknown IDs return the
// domain sentinel (DOM-003, AUTH-001).
func applicationPrimitivesExistingUserLookup(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()

	local := fixture.createUser(t, "local@example.test")
	resolved, err := fixture.lookup.ExistingUserByID(background, local.ID)
	if err != nil {
		t.Fatalf("lookup local user: %v", err)
	}
	if resolved != (domain.ExistingUser{ID: local.ID}) {
		t.Errorf("resolved = %+v, want identity data only", resolved)
	}

	// OIDC-only shape: a users row with no local_credentials row.
	oidcID := ctx.NextULID().String()
	now := ctx.Clock.Now().UTC().Format("2006-01-02T15:04:05.999999999Z07:00")
	insert := ctx.Rebind(
		"INSERT INTO users (id, email, display_name, is_instance_administrator, disabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
	if _, err := ctx.DB.ExecContext(background, insert, oidcID, "oidc@example.test", "OIDC User", false, false, now, now); err != nil {
		t.Fatalf("insert OIDC-shaped user: %v", err)
	}
	resolved, err = fixture.lookup.ExistingUserByID(background, oidcID)
	if err != nil {
		t.Fatalf("lookup OIDC-shaped user: %v", err)
	}
	if resolved != (domain.ExistingUser{ID: oidcID}) {
		t.Errorf("resolved = %+v, want identity data only", resolved)
	}

	// Both account shapes can be designated initial Owner through the same
	// port, with no provider-specific mapping.
	application := fixture.createApplication(t, "lookup-app")
	if _, err := fixture.memberships.DesignateInitialOwner(background, application.ID, oidcID); err != nil {
		t.Errorf("designate OIDC-shaped owner: %v", err)
	}
	if _, err := fixture.lookup.ExistingUserByID(background, "01MISSING000000000000000001"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("unknown ID error = %v, want ErrUserNotFound", err)
	}
}

// applicationPrimitivesAtomicRollback proves the membership + full-grant set
// commit atomically on both backends: a conflicting grant row and an injected
// before-commit failure each roll back the whole designation (DOM-003).
func applicationPrimitivesAtomicRollback(t *testing.T, ctx *Context) {
	background := context.Background()

	// Conflict path: a pre-seeded grant row makes the designation's grant
	// insert fail after the membership insert has run inside the transaction.
	fixture := newApplicationFixture(t, ctx)
	application := fixture.createApplication(t, "rollback-app")
	user := fixture.createUser(t, "rollback@example.test")
	conflictingScope := domain.FullApplicationGrantScopes()[0]
	seed := ctx.Rebind(
		"INSERT INTO application_grants (application_id, user_id, scope, created_at) VALUES (?, ?, ?, ?)")
	if _, err := ctx.DB.ExecContext(background, seed, application.ID, user.ID, string(conflictingScope),
		ctx.Clock.Now().UTC().Format("2006-01-02T15:04:05.999999999Z07:00")); err != nil {
		t.Fatalf("seed conflicting grant: %v", err)
	}
	if _, err := fixture.memberships.DesignateInitialOwner(background, application.ID, user.ID); !errors.Is(err, domain.ErrDuplicateGrant) {
		t.Fatalf("DesignateInitialOwner error = %v, want ErrDuplicateGrant", err)
	}
	if exists, _ := fixture.memberships.Exists(background, application.ID, user.ID); exists {
		t.Error("membership persisted despite rolled-back designation")
	}
	if got := countTable(t, ctx, "application_grants"); got != 1 {
		t.Errorf("grant rows = %d, want only the pre-seeded row (rolled back)", got)
	}

	// Hook path: an injected before-commit failure rolls back a fresh
	// designation entirely.
	second := fixture.createApplication(t, "hook-app")
	secondUser := fixture.createUser(t, "hook@example.test")
	hooks := &beforeCommitFailureHooks{err: errors.New("injected before-commit failure")}
	hooked := domain.NewMembershipStore(ctx.DB, ctx.Backend, fixture.grants, fixture.lookup,
		domain.WithClock(ctx.Clock.Now),
		domain.WithTxHooks(hooks))
	if _, err := hooked.DesignateInitialOwner(background, second.ID, secondUser.ID); err == nil {
		t.Fatal("DesignateInitialOwner with injected before-commit failure succeeded, want error")
	}
	if exists, _ := fixture.memberships.Exists(background, second.ID, secondUser.ID); exists {
		t.Error("membership persisted despite injected before-commit failure")
	}
	if got := countTable(t, ctx, "application_grants"); got != 1 {
		t.Errorf("grant rows after hook rollback = %d, want only the pre-seeded row", got)
	}
}

// beforeCommitFailureHooks is a domain.TxHooks test double that fails every
// before-commit boundary, forcing a rollback.
type beforeCommitFailureHooks struct {
	err error
}

func (h *beforeCommitFailureHooks) BeforeBegin(ctx context.Context) error  { return nil }
func (h *beforeCommitFailureHooks) AfterBegin(ctx context.Context) error   { return nil }
func (h *beforeCommitFailureHooks) BeforeCommit(ctx context.Context) error { return h.err }
func (h *beforeCommitFailureHooks) AfterCommit(ctx context.Context) error  { return nil }
func (h *beforeCommitFailureHooks) BeforeRollback(ctx context.Context) error {
	return nil
}
func (h *beforeCommitFailureHooks) AfterRollback(ctx context.Context) error { return nil }

// applicationPrimitivesNoImplicitStructureRows proves the P1-006 row catalog
// on both backends: using the primitives creates zero language, namespace,
// and environment rows (DOM-003 forbids implicit resources), the prohibited
// per-environment shell tables do not exist, and constructing the shared pure
// descriptors leaves every production table untouched (virtual-only).
func applicationPrimitivesNoImplicitStructureRows(t *testing.T, ctx *Context) {
	fixture := newApplicationFixture(t, ctx)
	background := context.Background()
	application := fixture.createApplication(t, "catalog-app")
	owner := fixture.createUser(t, "catalog@example.test")
	if _, err := fixture.memberships.DesignateInitialOwner(background, application.ID, owner.ID); err != nil {
		t.Fatalf("DesignateInitialOwner: %v", err)
	}

	for _, table := range []string{"application_languages", "application_namespaces", "environments"} {
		if got := countTable(t, ctx, table); got != 0 {
			t.Errorf("table %s has %d rows after primitive use, want 0 (no implicit resources)", table, got)
		}
	}
	for _, table := range []string{"environment_languages", "environment_namespaces"} {
		var count int
		if err := ctx.DB.QueryRowContext(background, "SELECT COUNT(*) FROM "+table).Scan(&count); err == nil {
			t.Errorf("prohibited shell table %q exists", table)
		}
	}

	// Descriptor construction is virtual-only: every production table keeps
	// its row count while all shared descriptors are built.
	before := map[string]int{}
	for _, table := range []string{
		"applications", "application_memberships", "application_grants", "application_revisions",
		"application_languages", "application_namespaces", "environments", "users",
	} {
		before[table] = countTable(t, ctx, table)
	}
	if _, err := domain.NewApplicationIdentity(application.ID, application.Slug, application.DisplayName); err != nil {
		t.Fatalf("NewApplicationIdentity: %v", err)
	}
	if _, err := domain.NewOrderedLocales([]string{"en", "de"}, "en"); err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	if _, err := domain.NewNamespaceSlugs([]string{"billing", "app"}); err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	if _, err := domain.NewEnvironmentLinearOrder([]domain.EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
	}); err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	if _, err := domain.NewEnvironmentKeyInputs([]domain.EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
	}); err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}
	for table, want := range before {
		if got := countTable(t, ctx, table); got != want {
			t.Errorf("table %s rows = %d after descriptor construction, want %d (descriptors must be virtual-only)", table, got, want)
		}
	}

	// Only the expected rows exist after primitive use.
	if got := countTable(t, ctx, "applications"); got != 1 {
		t.Errorf("applications = %d, want 1", got)
	}
	if got := countTable(t, ctx, "application_revisions"); got != 1 {
		t.Errorf("application_revisions = %d, want 1", got)
	}
	if got := countTable(t, ctx, "application_memberships"); got != 1 {
		t.Errorf("application_memberships = %d, want 1 (initial Owner only)", got)
	}
	if got := countTable(t, ctx, "application_grants"); got != len(domain.FullApplicationGrantScopes()) {
		t.Errorf("application_grants = %d, want the full set %d", got, len(domain.FullApplicationGrantScopes()))
	}
}
