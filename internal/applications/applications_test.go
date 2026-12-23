package applications

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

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

// This file adds the `make test` regression net for the internal/applications
// service (P2-013). The pure-logic units (command validation, summary
// rendering, boundResourceID, error classification, constructor validation)
// run without a database. The integration tests build the full P2-013 stack
// over the real adapters and production migrations on SQLite always and
// PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is set — the same
// dual-backend discipline as the domain and translations packages. The
// comprehensive dual-backend acceptance evidence lives in the conformance
// suite (`make conformance SUITE=application_creation`); test-file imports of
// adapters and harness packages are excluded from the production import graph
// by the architecture tests.

// ---- Pure-logic units ----

// TestValidateCommand pins the grant-independent request-shape validation:
// every malformed input is a 400-class *Error, and a valid minimal command
// passes.
func TestValidateCommand(t *testing.T) {
	valid := CreateApplicationCommand{
		Slug:         "acme",
		DisplayName:  "Acme App",
		SourceLocale: "en",
		Languages:    []LanguageInput{{Locale: "en", Custom: false}},
	}
	if err := validateCommand(valid); err != nil {
		t.Fatalf("valid command rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*CreateApplicationCommand)
	}{
		{"bad slug", func(c *CreateApplicationCommand) { c.Slug = "Acme" }},
		{"empty slug", func(c *CreateApplicationCommand) { c.Slug = "" }},
		{"bad display name", func(c *CreateApplicationCommand) { c.DisplayName = "" }},
		{"padded display name", func(c *CreateApplicationCommand) { c.DisplayName = " Acme" }},
		{"no languages", func(c *CreateApplicationCommand) { c.Languages = nil }},
		{"bad locale", func(c *CreateApplicationCommand) { c.Languages[0].Locale = "NOT_A_LOCALE!" }},
		{"duplicate locale", func(c *CreateApplicationCommand) {
			c.Languages = append(c.Languages, LanguageInput{Locale: "en", Custom: false})
		}},
		{"bad source locale", func(c *CreateApplicationCommand) { c.SourceLocale = "!!" }},
		{"source not in list", func(c *CreateApplicationCommand) { c.SourceLocale = "de" }},
		{"bad namespace slug", func(c *CreateApplicationCommand) {
			c.Namespaces = []NamespaceInput{{Slug: "Bad_Slug", DisplayName: "N"}}
		}},
		{"bad namespace display name", func(c *CreateApplicationCommand) {
			c.Namespaces = []NamespaceInput{{Slug: "app", DisplayName: ""}}
		}},
		{"duplicate namespace", func(c *CreateApplicationCommand) {
			c.Namespaces = []NamespaceInput{
				{Slug: "app", DisplayName: "A"},
				{Slug: "app", DisplayName: "B"},
			}
		}},
		{"bad environment slug", func(c *CreateApplicationCommand) {
			c.Environments = []EnvironmentInput{{Slug: "Bad_Slug", DisplayName: "E"}}
		}},
		{"duplicate environment", func(c *CreateApplicationCommand) {
			c.Environments = []EnvironmentInput{
				{Slug: "dev", DisplayName: "D"},
				{Slug: "dev", DisplayName: "E"},
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := valid
			// Deep-copy the slices so mutations do not leak between cases.
			cmd.Languages = append([]LanguageInput(nil), valid.Languages...)
			cmd.Namespaces = append([]NamespaceInput(nil), valid.Namespaces...)
			cmd.Environments = append([]EnvironmentInput(nil), valid.Environments...)
			tc.mutate(&cmd)
			err := validateCommand(cmd)
			if err == nil {
				t.Fatal("validateCommand succeeded, want error")
			}
			var svcErr *Error
			if !errors.As(err, &svcErr) {
				t.Fatalf("error is %T, want *Error", err)
			}
			if svcErr.Status != 400 {
				t.Errorf("status = %d, want 400", svcErr.Status)
			}
		})
	}
}

// TestBoundResourceID pins the published resourceId maxLength:128 bound: the
// readable form is kept when it fits, longer identities collapse to the
// compact deterministic hash form.
func TestBoundResourceID(t *testing.T) {
	short := "acme"
	if got := boundResourceID("application", short); got != short {
		t.Errorf("boundResourceID(%q) = %q, want the readable form", short, got)
	}
	long := strings.Repeat("a", 200)
	got := boundResourceID("application", long)
	if len(got) > maxSummaryResourceIDBytes {
		t.Errorf("boundResourceID(long) length = %d, want <= %d", len(got), maxSummaryResourceIDBytes)
	}
	if !strings.HasPrefix(got, "application.") {
		t.Errorf("boundResourceID(long) = %q, want the application. prefix", got)
	}
	// Deterministic: the same identity always collapses to the same form.
	if again := boundResourceID("application", long); again != got {
		t.Errorf("boundResourceID not deterministic: %q vs %q", got, again)
	}
	// Distinct identities collapse to distinct forms.
	other := boundResourceID("application", strings.Repeat("b", 200))
	if other == got {
		t.Error("distinct identities collapsed to the same form")
	}
}

// TestBoundResourceIDGuardBranch proves the P2-013 round-2 quality M1 fix:
// when the resourceType prefix alone exceeds maxSummaryResourceIDBytes, the
// function returns the bare 64-char sha256 hex without panicking. The round-1
// guard sliced hexFull[:maxSummaryResourceIDBytes] (128) against a 64-char
// string, which panicked; the round-2 fix returns hexFull directly.
func TestBoundResourceIDGuardBranch(t *testing.T) {
	// resourceType of 200 chars → prefix is 201 chars ≥ 128 → guard branch.
	oversizedType := strings.Repeat("T", 200)
	long := strings.Repeat("a", 200)
	got := boundResourceID(oversizedType, long)
	// Must not panic and must stay within the published bound.
	if len(got) > maxSummaryResourceIDBytes {
		t.Errorf("boundResourceID(oversized type) length = %d, want <= %d", len(got), maxSummaryResourceIDBytes)
	}
	// The result is the bare 64-char sha256 hex (no prefix).
	if len(got) != 64 {
		t.Errorf("boundResourceID(oversized type) length = %d, want 64 (bare sha256 hex)", len(got))
	}
	// Deterministic.
	if again := boundResourceID(oversizedType, long); again != got {
		t.Errorf("boundResourceID guard branch not deterministic: %q vs %q", got, again)
	}
}

// TestBuildSummary pins the closed non-secret summary shape: resourceType,
// resourceId, state — no changeCounts (the translation-grid field names do
// not describe application structure truthfully), no revisionVector.
func TestBuildSummary(t *testing.T) {
	raw := buildSummary("application", "acme", "created")
	text := string(raw)
	for _, want := range []string{`"resourceType":"application"`, `"resourceId":"acme"`, `"state":"created"`} {
		if !strings.Contains(text, want) {
			t.Errorf("summary %s missing %s", text, want)
		}
	}
	for _, unwanted := range []string{"changeCounts", "revisionVector", "secret"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("summary %s unexpectedly contains %q", text, unwanted)
		}
	}
}

// TestNewServiceRequiresDependencies pins the composition-time failure on nil
// required dependencies.
func TestNewServiceRequiresDependencies(t *testing.T) {
	if _, err := NewService(Config{}); err == nil {
		t.Error("NewService(Config{}) succeeded, want an error")
	}
}

// TestActorValidate pins the actor subject shape validation.
func TestActorValidate(t *testing.T) {
	if err := (Actor{}).Validate(); err == nil {
		t.Error("zero Actor validated, want error")
	}
	valid := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "user-1"}}
	if err := valid.Validate(); err != nil {
		t.Errorf("valid actor rejected: %v", err)
	}
}

// TestOperationsRegistry pins the pinned operation registry against drift.
func TestOperationsRegistry(t *testing.T) {
	ops := Operations()
	if len(ops) != 1 {
		t.Fatalf("Operations() returned %d operations, want 1", len(ops))
	}
	op := ops[0]
	if op.ID != OperationCreateApplication || op.Method != "POST" || op.Route != RouteApplications ||
		op.Action != authz.ActionCreateApplication || !op.Mutation {
		t.Errorf("operation = %+v, want the pinned createApplication shape", op)
	}
	if _, ok := OperationByID(OperationCreateApplication); !ok {
		t.Error("OperationByID(createApplication) not found")
	}
	if _, ok := OperationByID("nonexistent"); ok {
		t.Error("OperationByID(nonexistent) found, want false")
	}
}

// ---- Integration tests (real stack, dual backend) ----

// recordingAuditLog is a thread-safe recording AuditRecorder for tests.
type recordingAuditLog struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (r *recordingAuditLog) RecordAudit(_ context.Context, event AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingAuditLog) snapshot() []AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AuditEvent(nil), r.events...)
}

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

func loadTestCatalog(t *testing.T) *domain.LanguageCatalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file))) // internal/applications/ -> repository root
	data, err := os.ReadFile(filepath.Join(root, "docs", "contract", "language-catalog-v1.json"))
	if err != nil {
		t.Fatalf("read language catalog: %v", err)
	}
	catalog, err := domain.ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("parse language catalog: %v", err)
	}
	return catalog
}

// testFixture bundles the full P2-013 stack over one leg database.
type testFixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	memberships  *domain.MembershipStore
	engine       *authz.Engine
	idem         *idempotency.Service
	service      *Service
	audit        *recordingAuditLog
	clock        *testutil.ManualClock
	ulids        *testutil.DeterministicULIDGenerator
	handle       *contract.Handle
}

func newTestFixture(t *testing.T, handle *contract.Handle) *testFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			if errors.Is(err, identity.ErrUserNotFound) {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{}, err
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	// The tx-aware user lookup (P2-013 round-1 PERF MAJOR-1 fix): reads
	// through the given handle, which may be the ambient DoTx transaction.
	userByIDTx := func(ctx context.Context, db domain.DBTX, id string) (domain.ExistingUser, error) {
		user, err := users.ByIDTx(ctx, db, id)
		if err != nil {
			if errors.Is(err, identity.ErrUserNotFound) {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{}, err
		}
		return domain.ExistingUser{ID: user.ID}, nil
	}
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	memberships := domain.NewMembershipStore(handle.DB, handle.Backend, grants, lookup, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	audit := &recordingAuditLog{}
	service, err := NewService(Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Catalog:      loadTestCatalog(t),
		UserByIDTx:   userByIDTx,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        audit,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &testFixture{
		users: users, applications: applications, grants: grants, languages: languages,
		namespaces: namespaces, environments: environments, memberships: memberships,
		engine: engine, idem: idem, service: service, audit: audit,
		clock: clock, ulids: ulids, handle: handle,
	}
}

func (f *testFixture) nextKey(t *testing.T) string {
	t.Helper()
	value, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return value
}

// createUser registers a user through the P1-003 directory.
func (f *testFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("Create user %s: %v", email, err)
	}
	return user
}

// setInstanceAdmin sets or clears the instance-administrator marker directly
// (the same statement the conformance fixtures use; the marker is identity
// data, and no public mutation path writes it — AUTH-010).
func (f *testFixture) setInstanceAdmin(t *testing.T, userID string, marker bool) {
	t.Helper()
	if _, err := f.handle.DB.ExecContext(context.Background(),
		f.handle.Backend.Rebind("UPDATE users SET is_instance_administrator = ? WHERE id = ?"), marker, userID); err != nil {
		t.Fatalf("set instance admin marker: %v", err)
	}
	f.engine.InvalidateAll()
}

// minimalCommand returns a valid minimal creation command (one language, no
// namespaces, no environments).
func minimalCommand(slug string) CreateApplicationCommand {
	return CreateApplicationCommand{
		Slug:         slug,
		DisplayName:  "Test Application",
		SourceLocale: "en",
		Languages:    []LanguageInput{{Locale: "en", Custom: false}},
	}
}

// fullCommand returns a valid fully-specified creation command.
func fullCommand(slug string) CreateApplicationCommand {
	return CreateApplicationCommand{
		Slug:         slug,
		DisplayName:  "Test Application",
		SourceLocale: "de",
		Languages: []LanguageInput{
			{Locale: "en", Custom: false},
			{Locale: "de", Custom: false},
		},
		Namespaces: []NamespaceInput{
			{Slug: "app", DisplayName: "Application"},
			{Slug: "admin", DisplayName: "Administration"},
		},
		Environments: []EnvironmentInput{
			{Slug: "dev", DisplayName: "Development"},
			{Slug: "prod", DisplayName: "Production"},
		},
	}
}

// TestCreateApplicationEndToEnd exercises the critical service wiring —
// instance-admin authorization, full aggregate orchestration, initial-Owner
// designation with full grants, idempotent replay, payload-mismatch 409,
// duplicate-slug 409, unknown-owner 404, and audit evidence — over the real
// stack on both backends.
func TestCreateApplicationEndToEnd(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()

			admin := fixture.createUser(t, "admin@example.com")
			fixture.setInstanceAdmin(t, admin.ID, true)
			adminActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}}

			t.Run("minimal creation with default owner", func(t *testing.T) {
				cmd := minimalCommand("acme")
				cmd.IdempotencyKey = fixture.nextKey(t)
				result, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("CreateApplication: %v", err)
				}
				if result.Status != 201 || result.Replayed {
					t.Errorf("result = status %d replayed %v, want first-execution 201", result.Status, result.Replayed)
				}
				if result.Application.Slug != "acme" {
					t.Errorf("application slug = %q, want acme", result.Application.Slug)
				}
				if result.InitialOwnerUserID != admin.ID {
					t.Errorf("initial owner = %q, want the creator %q", result.InitialOwnerUserID, admin.ID)
				}
				// The application row exists with its revision metadata.
				stored, err := fixture.applications.BySlug(bg, "acme")
				if err != nil {
					t.Fatalf("BySlug: %v", err)
				}
				if stored.DisplayName != "Test Application" {
					t.Errorf("display name = %q", stored.DisplayName)
				}
				// Exactly one language, and it is the default source.
				locales, err := fixture.languages.OrderedLocales(bg, stored.ID)
				if err != nil {
					t.Fatalf("OrderedLocales: %v", err)
				}
				if got := locales.Locales(); len(got) != 1 || got[0] != "en" {
					t.Errorf("locales = %v, want [en]", got)
				}
				if locales.DefaultSource() != "en" {
					t.Errorf("default source = %q, want en", locales.DefaultSource())
				}
				// ZERO namespaces and environments (DOM-003: no implicit
				// resources).
				nsSlugs, err := fixture.namespaces.NamespaceSlugs(bg, stored.ID)
				if err != nil {
					t.Fatalf("NamespaceSlugs: %v", err)
				}
				if len(nsSlugs.Slugs()) != 0 {
					t.Errorf("namespaces = %v, want none", nsSlugs.Slugs())
				}
				envOrder, err := fixture.environments.EnvironmentOrder(bg, stored.ID)
				if err != nil {
					t.Fatalf("EnvironmentOrder: %v", err)
				}
				if envOrder.Len() != 0 {
					t.Errorf("environments = %v, want none", envOrder.Environments())
				}
				// The initial Owner holds the membership and the FULL grant
				// set (DOM-003).
				member, err := fixture.memberships.Exists(bg, stored.ID, admin.ID)
				if err != nil || !member {
					t.Errorf("membership exists = %v, err = %v; want true", member, err)
				}
				grants, err := fixture.grants.ListForUser(bg, stored.ID, admin.ID)
				if err != nil {
					t.Fatalf("ListForUser grants: %v", err)
				}
				if len(grants) != len(domain.FullApplicationGrantScopes()) {
					t.Errorf("owner grants = %d, want %d (full set)", len(grants), len(domain.FullApplicationGrantScopes()))
				}
				// Audit evidence: creation + initial-owner designation.
				events := fixture.audit.snapshot()
				if len(events) != 2 {
					t.Fatalf("audit events = %d, want 2", len(events))
				}
				if events[0].Action != ActionApplicationCreated || events[1].Action != ActionInitialOwnerDesignated {
					t.Errorf("audit actions = %q, %q", events[0].Action, events[1].Action)
				}
				if events[1].OwnerUserID != admin.ID {
					t.Errorf("owner event user = %q, want %q", events[1].OwnerUserID, admin.ID)
				}
			})

			t.Run("idempotent replay", func(t *testing.T) {
				cmd := minimalCommand("replay-app")
				cmd.IdempotencyKey = fixture.nextKey(t)
				first, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("first CreateApplication: %v", err)
				}
				second, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("replay CreateApplication: %v", err)
				}
				if !second.Replayed {
					t.Error("second call not flagged as replay")
				}
				if second.Status != first.Status {
					t.Errorf("replay status = %d, want %d", second.Status, first.Status)
				}
				if string(second.Summary) != string(first.Summary) {
					t.Errorf("replay summary = %s, want byte-identical %s", second.Summary, first.Summary)
				}
				// A replay returns no domain fields (API-008 replays the
				// original result, never a re-execution). P2-013 round-2
				// coherence M1: InitialOwnerUserID must also be zero on replay —
				// the round-1 fix zeroed it but nothing asserted the zeroing.
				if second.Application.ID != "" {
					t.Error("replay returned a domain application, want zero")
				}
				if second.InitialOwnerUserID != "" {
					t.Errorf("replay returned InitialOwnerUserID = %q, want empty (zero on replay)", second.InitialOwnerUserID)
				}
			})

			t.Run("payload mismatch 409", func(t *testing.T) {
				key := fixture.nextKey(t)
				cmd := minimalCommand("mismatch-app")
				cmd.IdempotencyKey = key
				if _, err := fixture.service.CreateApplication(bg, adminActor, cmd); err != nil {
					t.Fatalf("first CreateApplication: %v", err)
				}
				changed := cmd
				changed.DisplayName = "Different Name"
				_, err := fixture.service.CreateApplication(bg, adminActor, changed)
				if err == nil {
					t.Fatal("payload-mismatched retry succeeded, want 409")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 409 {
					t.Errorf("error = %v, want 409", err)
				}
			})

			t.Run("duplicate slug records 409 and replays", func(t *testing.T) {
				cmd := minimalCommand("acme") // already created above
				cmd.IdempotencyKey = fixture.nextKey(t)
				first, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("first duplicate-slug call: %v", err)
				}
				if first.Status != 409 {
					t.Errorf("status = %d, want 409", first.Status)
				}
				if first.Code != CodeApplicationConflict {
					t.Errorf("code = %q, want %q", first.Code, CodeApplicationConflict)
				}
				// A retry with the same key replays the recorded 409.
				second, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("replay: %v", err)
				}
				if !second.Replayed || second.Status != 409 {
					t.Errorf("replay = status %d replayed %v, want 409 replayed", second.Status, second.Replayed)
				}
			})

			t.Run("unknown initial owner records 404", func(t *testing.T) {
				cmd := minimalCommand("owner-missing-app")
				cmd.InitialOwnerUserID = "nonexistent-user-id"
				cmd.IdempotencyKey = fixture.nextKey(t)
				result, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("CreateApplication: %v", err)
				}
				if result.Status != 404 {
					t.Errorf("status = %d, want 404", result.Status)
				}
				if result.Code != CodeUserNotFound {
					t.Errorf("code = %q, want %q", result.Code, CodeUserNotFound)
				}
				// Atomic rollback: the application must NOT exist.
				if _, err := fixture.applications.BySlug(bg, "owner-missing-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
					t.Errorf("application exists after rollback, want ErrApplicationNotFound (err=%v)", err)
				}
			})

			t.Run("designated initial owner", func(t *testing.T) {
				owner := fixture.createUser(t, "owner@example.com")
				cmd := minimalCommand("designated-app")
				cmd.InitialOwnerUserID = owner.ID
				cmd.IdempotencyKey = fixture.nextKey(t)
				result, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("CreateApplication: %v", err)
				}
				if result.Status != 201 {
					t.Errorf("status = %d, want 201", result.Status)
				}
				if result.InitialOwnerUserID != owner.ID {
					t.Errorf("initial owner = %q, want %q", result.InitialOwnerUserID, owner.ID)
				}
				stored, err := fixture.applications.BySlug(bg, "designated-app")
				if err != nil {
					t.Fatalf("BySlug: %v", err)
				}
				member, err := fixture.memberships.Exists(bg, stored.ID, owner.ID)
				if err != nil || !member {
					t.Errorf("designated owner membership = %v, err = %v; want true", member, err)
				}
				// The creator (admin) is NOT a member — no implicit
				// memberships beyond the initial Owner (DOM-003).
				creatorMember, err := fixture.memberships.Exists(bg, stored.ID, admin.ID)
				if err != nil {
					t.Fatalf("Exists: %v", err)
				}
				if creatorMember {
					t.Error("creator holds an implicit membership, want none")
				}
			})

			t.Run("full aggregate creation", func(t *testing.T) {
				cmd := fullCommand("full-app")
				cmd.IdempotencyKey = fixture.nextKey(t)
				result, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err != nil {
					t.Fatalf("CreateApplication: %v", err)
				}
				if result.Status != 201 {
					t.Errorf("status = %d, want 201", result.Status)
				}
				stored, err := fixture.applications.BySlug(bg, "full-app")
				if err != nil {
					t.Fatalf("BySlug: %v", err)
				}
				// Two languages with de as the default source (not the first
				// language in the list).
				locales, err := fixture.languages.OrderedLocales(bg, stored.ID)
				if err != nil {
					t.Fatalf("OrderedLocales: %v", err)
				}
				if got := locales.Locales(); len(got) != 2 || got[0] != "en" || got[1] != "de" {
					t.Errorf("locales = %v, want [en de]", got)
				}
				if locales.DefaultSource() != "de" {
					t.Errorf("default source = %q, want de", locales.DefaultSource())
				}
				// Two namespaces.
				nsSlugs, err := fixture.namespaces.NamespaceSlugs(bg, stored.ID)
				if err != nil {
					t.Fatalf("NamespaceSlugs: %v", err)
				}
				if got := nsSlugs.Slugs(); len(got) != 2 {
					t.Errorf("namespaces = %v, want 2", got)
				}
				// Two environments in request order.
				envOrder, err := fixture.environments.EnvironmentOrder(bg, stored.ID)
				if err != nil {
					t.Fatalf("EnvironmentOrder: %v", err)
				}
				envIdentities := envOrder.Environments()
				if len(envIdentities) != 2 || envIdentities[0].Slug != "dev" || envIdentities[1].Slug != "prod" {
					t.Errorf("environments = %v, want [dev prod]", envIdentities)
				}
			})

			t.Run("non-admin denied", func(t *testing.T) {
				stranger := fixture.createUser(t, "stranger@example.com")
				strangerActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: stranger.ID}}
				cmd := minimalCommand("denied-app")
				cmd.IdempotencyKey = fixture.nextKey(t)
				_, err := fixture.service.CreateApplication(bg, strangerActor, cmd)
				if err == nil {
					t.Fatal("non-admin creation succeeded, want 403")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 403 || svcErr.Code != CodePermissionDenied {
					t.Errorf("error = %v, want 403 permission_denied", err)
				}
				// Nothing was created and no idempotency record was burned.
				if _, err := fixture.applications.BySlug(bg, "denied-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
					t.Errorf("application exists after denial, want ErrApplicationNotFound")
				}
			})

			t.Run("application access admin cannot create", func(t *testing.T) {
				// A user holding access.manage on an existing application has
				// NO instance powers (AUTH-010).
				accessAdmin := fixture.createUser(t, "access-admin@example.com")
				existing, err := fixture.applications.BySlug(bg, "acme")
				if err != nil {
					t.Fatalf("BySlug: %v", err)
				}
				if _, err := fixture.grants.Grant(bg, existing.ID, accessAdmin.ID, domain.ScopeAccessManage); err != nil {
					t.Fatalf("Grant: %v", err)
				}
				fixture.engine.InvalidateAll()
				accessAdminActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: accessAdmin.ID}}
				cmd := minimalCommand("escalation-app")
				cmd.IdempotencyKey = fixture.nextKey(t)
				_, err = fixture.service.CreateApplication(bg, accessAdminActor, cmd)
				if err == nil {
					t.Fatal("application access admin created an application, want 403")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 403 {
					t.Errorf("error = %v, want 403", err)
				}
			})

			t.Run("api-key subject denied", func(t *testing.T) {
				keyActor := Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-1"}}
				cmd := minimalCommand("api-key-app")
				cmd.IdempotencyKey = fixture.nextKey(t)
				_, err := fixture.service.CreateApplication(bg, keyActor, cmd)
				if err == nil {
					t.Fatal("API-key subject creation succeeded, want 403")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 403 {
					t.Errorf("error = %v, want 403", err)
				}
			})

			t.Run("validation rejected before idempotency", func(t *testing.T) {
				cmd := minimalCommand("bad-app")
				cmd.Slug = "Invalid_Slug!"
				cmd.IdempotencyKey = fixture.nextKey(t)
				_, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err == nil {
					t.Fatal("malformed command succeeded, want 400")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 400 {
					t.Errorf("error = %v, want 400", err)
				}
			})

			t.Run("missing idempotency key rejected", func(t *testing.T) {
				cmd := minimalCommand("no-key-app")
				// No IdempotencyKey.
				_, err := fixture.service.CreateApplication(bg, adminActor, cmd)
				if err == nil {
					t.Fatal("missing idempotency key succeeded, want 400")
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) || svcErr.Status != 400 {
					t.Errorf("error = %v, want 400", err)
				}
			})
		})
	}
}

// TestCreateApplicationExpiry pins the API-008 expiry 410: an expired ULID is
// rejected without re-execution.
func TestCreateApplicationExpiry(t *testing.T) {
	handle := openTestDB(t, contract.BackendSQLite)
	fixture := newTestFixture(t, handle)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com")
	fixture.setInstanceAdmin(t, admin.ID, true)
	adminActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}}

	cmd := minimalCommand("expiry-app")
	cmd.IdempotencyKey = fixture.nextKey(t)
	if _, err := fixture.service.CreateApplication(bg, adminActor, cmd); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	// Advance the clock past the default 400-day idempotency retention.
	fixture.clock.Advance(401 * 24 * time.Hour)
	_, err := fixture.service.CreateApplication(bg, adminActor, cmd)
	if err == nil {
		t.Fatal("expired key succeeded, want 410")
	}
	var svcErr *Error
	if !errors.As(err, &svcErr) || svcErr.Status != 410 {
		t.Errorf("error = %v, want 410", err)
	}
}

// TestDerivedStructureRevisionMatchesStored verifies the P2-013 round-1
// PERF MAJOR-2b revision-derivation optimization: the service computes the
// final structure revision from the known increment count (initial + one per
// language/namespace/environment + one for SetDefaultSource when the source
// differs from the first language) instead of reading it back with a SELECT.
// This test proves the derived formula matches the actual stored revision
// across all creation shapes on both backends.
func TestDerivedStructureRevisionMatchesStored(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()

			admin := fixture.createUser(t, "admin@example.com")
			fixture.setInstanceAdmin(t, admin.ID, true)
			adminActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}}

			cases := []struct {
				name string
				cmd  CreateApplicationCommand
			}{
				{"minimal_source_is_first", minimalCommand("rev-minimal")},
				{"full_source_is_not_first", fullCommand("rev-full")},
				{
					"full_source_is_first",
					func() CreateApplicationCommand {
						cmd := fullCommand("rev-full-first")
						cmd.SourceLocale = "en" // first language, no SetDefaultSource
						return cmd
					}(),
				},
				{
					"one_each_source_is_first",
					CreateApplicationCommand{
						Slug:         "rev-one-each",
						DisplayName:  "Test Application",
						SourceLocale: "en",
						Languages:    []LanguageInput{{Locale: "en", Custom: false}},
						Namespaces:   []NamespaceInput{{Slug: "app", DisplayName: "Application"}},
						Environments: []EnvironmentInput{{Slug: "dev", DisplayName: "Development"}},
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cmd := tc.cmd
					cmd.IdempotencyKey = fixture.nextKey(t)
					if _, err := fixture.service.CreateApplication(bg, adminActor, cmd); err != nil {
						t.Fatalf("CreateApplication: %v", err)
					}
					stored, err := fixture.applications.BySlug(bg, cmd.Slug)
					if err != nil {
						t.Fatalf("BySlug: %v", err)
					}
					revisions, err := fixture.applications.Revisions(bg, stored.ID)
					if err != nil {
						t.Fatalf("Revisions: %v", err)
					}
					// The derivation formula from service.go: initial + one per
					// language + one per namespace + one per environment + one
					// for SetDefaultSource when source != first language.
					expected := domain.InitialStructureRevision +
						int64(len(cmd.Languages)) +
						int64(len(cmd.Namespaces)) +
						int64(len(cmd.Environments))
					if cmd.SourceLocale != cmd.Languages[0].Locale {
						expected++
					}
					if revisions.StructureRevision != expected {
						t.Errorf("stored structure revision = %d, want derived %d "+
							"(initial=%d + %d languages + %d namespaces + %d environments + %d setDefault)",
							revisions.StructureRevision, expected,
							domain.InitialStructureRevision,
							len(cmd.Languages), len(cmd.Namespaces), len(cmd.Environments),
							map[bool]int{true: 1, false: 0}[cmd.SourceLocale != cmd.Languages[0].Locale])
					}
				})
			}
		})
	}
}
