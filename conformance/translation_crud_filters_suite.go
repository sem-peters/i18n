package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// TranslationCRUDFiltersSuite is the executable mapping for
// `make conformance SUITE=translation_crud_filters` (implementation plan
// P2-007, REQ DOM-007, DOM-010, DOM-012, API-008). It runs the real
// dual-backend behavior of the internal/translations application service —
// which composes the P2-006 TranslationStore, the P2-001 authorization engine,
// the P2-001 shared API-008 idempotency primitive, and the translation audit
// contract port — against the current production migrations on every selected
// backend leg.
//
// Per the P2-007 plan text the suite claims: environment-local
// create/read/update/delete; exact/prefix key filters; locale, namespace, and
// missing/empty state filters; deterministic cursor pagination (including
// under concurrent insertion); the integrated translation-aware
// environment-local DELETE acceptance (key presence, exact/missing values,
// revisions, authorization, and audit evidence); and API-008 on every public
// mutation (replay, concurrent single-flight, payload-mismatch 409, expiry
// 410 without re-execution). It claims NO application/environment/namespace/
// language cascade activation (P7-006) and NO durable mutation auditing
// through the AuditAppender (P2-012); audit evidence here is the contract
// port recorded by a recording implementation.
func TranslationCRUDFiltersSuite() Suite {
	return Suite{
		Name: "translation_crud_filters",
		Cases: []Case{
			{Name: "crud_lifecycle", Requirements: []string{"DOM-007", "DOM-008", "DOM-009"}, Run: crudLifecycle},
			{Name: "environment_locality", Requirements: []string{"DOM-007", "DOM-009"}, Run: crudEnvironmentLocality},
			{Name: "exact_key_filter", Requirements: []string{"DOM-012"}, Run: crudExactKeyFilter},
			{Name: "key_prefix_filter", Requirements: []string{"DOM-012"}, Run: crudKeyPrefixFilter},
			{Name: "namespace_locale_filters", Requirements: []string{"DOM-012"}, Run: crudNamespaceLocaleFilters},
			{Name: "missing_empty_state_filters", Requirements: []string{"DOM-012", "DOM-009"}, Run: crudMissingEmptyStateFilters},
			{Name: "cursor_pagination_deterministic", Requirements: []string{"DOM-012"}, Run: crudCursorPaginationDeterministic},
			{Name: "pagination_under_concurrent_insertion", Requirements: []string{"DOM-012"}, Run: crudPaginationUnderConcurrentInsertion},
			{Name: "list_cells_edge_cases", Requirements: []string{"DOM-012"}, Run: crudListCellsEdgeCases},
			{Name: "put_value_noop_audit", Requirements: []string{"DOM-011", "OPS-004"}, Run: crudPutValueNoOpAudit},
			{Name: "mutation_replay", Requirements: []string{"API-008"}, Run: crudMutationReplay},
			{Name: "mutation_concurrent_replay", Requirements: []string{"API-008"}, Run: crudMutationConcurrentReplay},
			{Name: "mutation_payload_mismatch_409", Requirements: []string{"API-008"}, Run: crudMutationPayloadMismatch},
			{Name: "mutation_expiry_410", Requirements: []string{"API-008"}, Run: crudMutationExpiry},
			{Name: "mutation_put_key_idempotency", Requirements: []string{"API-008"}, Run: crudMutationPutKeyIdempotency},
			{Name: "mutation_delete_key_idempotency", Requirements: []string{"API-008", "DOM-010"}, Run: crudMutationDeleteKeyIdempotency},
			{Name: "mutation_delete_value_idempotency", Requirements: []string{"API-008", "DOM-009"}, Run: crudMutationDeleteValueIdempotency},
			{Name: "mutation_idempotency_scope_isolation", Requirements: []string{"API-008"}, Run: crudMutationIdempotencyScopeIsolation},
			{Name: "api_key_subject_default_deny", Requirements: []string{"AUTH-003"}, Run: crudAPIKeySubjectDefaultDeny},
			{Name: "mutation_authorization", Requirements: []string{"AUTH-003"}, Run: crudMutationAuthorization},
			{Name: "read_path_validation_ordering", Requirements: []string{"AUTH-003", "DOM-007"}, Run: crudReadPathValidationOrdering},
			{Name: "environment_local_delete_integrated", Requirements: []string{"DOM-010", "DOM-007", "DOM-009", "DOM-011"}, Run: crudEnvironmentLocalDeleteIntegrated},
			{Name: "delete_authorization_and_audit", Requirements: []string{"DOM-010", "AUTH-003", "OPS-004"}, Run: crudDeleteAuthorizationAndAudit},
		},
	}
}

// recordingAudit is a recording translations.AuditRecorder used to prove the
// audit contract points fire (the durable AuditAppender bridge is P2-012
// scope). It is safe for concurrent use.
type recordingAudit struct {
	mu     sync.Mutex
	events []translations.AuditEvent
}

func (r *recordingAudit) RecordAudit(_ context.Context, event translations.AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingAudit) snapshot() []translations.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]translations.AuditEvent(nil), r.events...)
}

func (r *recordingAudit) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// crudFixture bundles the full P2-007 stack over one leg database: the real
// P1-003 user directory, the P1-006/P1-007/P1-008/P1-009 domain stores, the
// P2-006 TranslationStore, the P2-001 authorization engine (through the
// production adapters), the P2-001 shared idempotency primitive, the
// internal/translations service under test, and a recording audit recorder.
type crudFixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	translations *domain.TranslationStore
	engine       *authz.Engine
	idem         *idempotency.Service
	service      *translations.Service
	audit        *recordingAudit
	newID        func() (string, error)
}

// newCRUDFixture applies the production migrations and builds the P2-007
// stack over the leg database with the leg's manual clock and deterministic
// ULID generator.
func newCRUDFixture(t *testing.T, ctx *Context) *crudFixture {
	t.Helper()
	migrateProduction(t, ctx)
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	users := identity.NewUserStore(ctx.DB, ctx.Backend,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	lookup := suiteUserDirectory{store: users}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend, storeOptions...)
	grants := domain.NewGrantStore(ctx.DB, ctx.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(ctx.DB, ctx.Backend, loadSuiteCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(ctx.DB, ctx.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(ctx.DB, ctx.Backend, storeOptions...)
	translationStore := domain.NewTranslationStore(ctx.DB, ctx.Backend, storeOptions...)

	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(ctx.Clock.Now),
	)
	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewIdempotencyService: %v", err)
	}
	audit := &recordingAudit{}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        audit,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &crudFixture{
		users:        users,
		applications: applications,
		grants:       grants,
		languages:    languages,
		namespaces:   namespaces,
		environments: environments,
		translations: translationStore,
		engine:       engine,
		idem:         idem,
		service:      service,
		audit:        audit,
		newID:        newID,
	}
}

// createUser registers a user through the real P1-003 directory.
func (f *crudFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// actorFor returns the service actor for a user.
func actorFor(user identity.User) translations.Actor {
	return translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
}

// createApplication creates an application through the real domain store.
func (f *crudFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// grant issues one direct grant through the real domain store.
func (f *crudFixture) grant(t *testing.T, applicationID, userID, scope string) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, domain.Scope(scope)); err != nil {
		t.Fatalf("grant %q: %v", scope, err)
	}
}

// grantReadWrite grants application-scope content.read and content.write.
func (f *crudFixture) grantReadWrite(t *testing.T, applicationID, userID string) {
	t.Helper()
	f.grant(t, applicationID, userID, "content.read")
	f.grant(t, applicationID, userID, "content.write")
}

// buildStructure adds a known structure: locales en (default source) and de,
// namespaces app and admin, environments dev and prod.
func (f *crudFixture) buildStructure(t *testing.T, applicationID string) {
	t.Helper()
	bg := context.Background()
	for _, locale := range []string{"en", "de"} {
		if _, err := f.languages.Add(bg, applicationID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := f.namespaces.Add(bg, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := f.environments.Create(bg, applicationID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
}

// contentRevision reads the environment content revision via the domain store.
func (f *crudFixture) contentRevision(t *testing.T, applicationID, environmentSlug string) int64 {
	t.Helper()
	revision, err := f.translations.EnvironmentContentRevision(context.Background(), applicationID, environmentSlug)
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(%q): %v", environmentSlug, err)
	}
	return revision
}

// namespaceContentRevision reads the per-(environment, namespace) revision.
func (f *crudFixture) namespaceContentRevision(t *testing.T, applicationID, environmentSlug, namespaceSlug string) int64 {
	t.Helper()
	revision, err := f.translations.NamespaceContentRevision(context.Background(), applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		t.Fatalf("NamespaceContentRevision(%q/%q): %v", environmentSlug, namespaceSlug, err)
	}
	return revision
}

// nextKey returns a fresh deterministic idempotency key.
func (f *crudFixture) nextKey(t *testing.T, ctx *Context) string {
	t.Helper()
	return ctx.NextULID().String()
}

// requireServiceError asserts err is a *translations.Error with the wanted
// status and code.
func requireServiceError(t *testing.T, err error, wantStatus int, wantCode, context string) {
	t.Helper()
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) {
		t.Fatalf("%s: error = %v (%T), want *translations.Error %d %s", context, err, err, wantStatus, wantCode)
	}
	if serviceErr.Status != wantStatus || serviceErr.Code != wantCode {
		t.Fatalf("%s: error = %d %s, want %d %s", context, serviceErr.Status, serviceErr.Code, wantStatus, wantCode)
	}
}

// decodeSummary parses a canonical result summary.
func decodeSummary(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode summary %q: %v", raw, err)
	}
	return document
}

// putValue runs a service PutValue and fails the test on error.
func (f *crudFixture) putValue(t *testing.T, ctx *Context, actor translations.Actor, app domain.Application, env, ns, key, locale, value string) translations.MutationResult {
	t.Helper()
	result, err := f.service.PutValue(context.Background(), actor, translations.PutValueCommand{
		ApplicationSlug: app.Slug,
		EnvironmentSlug: env,
		NamespaceSlug:   ns,
		Key:             key,
		Locale:          locale,
		Value:           value,
		IdempotencyKey:  f.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("PutValue(%s/%s/%s/%s): %v", env, ns, key, locale, err)
	}
	return result
}

// listCells runs a service ListCells and fails the test on error.
func (f *crudFixture) listCells(t *testing.T, actor translations.Actor, app domain.Application, filter translations.CellFilter, cursor string, limit int) translations.CellPage {
	t.Helper()
	page, err := f.service.ListCells(context.Background(), actor, app.Slug, filter, cursor, limit)
	if err != nil {
		t.Fatalf("ListCells(%+v): %v", filter, err)
	}
	return page
}

// listCellsErr runs a service ListCells and returns the error (for
// negative-path assertions) instead of failing the test.
func (f *crudFixture) listCellsErr(actor translations.Actor, app domain.Application, filter translations.CellFilter, cursor string, limit int) (translations.CellPage, error) {
	return f.service.ListCells(context.Background(), actor, app.Slug, filter, cursor, limit)
}

// cellKeys renders a page's cells as "ns/key/locale" strings for comparison.
func cellKeys(page translations.CellPage) []string {
	out := make([]string, 0, len(page.Cells))
	for _, cell := range page.Cells {
		out = append(out, cell.NamespaceSlug+"/"+cell.Key+"/"+cell.Locale)
	}
	return out
}

// ---- Cases ----

// crudLifecycle proves environment-local create/read/update/delete of key
// presence and values, the exact-value rule (DOM-008), and the
// missing-versus-empty distinction (DOM-009) through the service.
func crudLifecycle(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "lifecycle@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Create key presence, then read it back.
	putKey, err := fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "hello.world", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("PutKey: %v", err)
	}
	if putKey.Status != 200 || !putKey.Created {
		t.Errorf("PutKey = %+v, want status 200 created", putKey)
	}
	gotKey, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "hello.world")
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	if gotKey.Key != "hello.world" || gotKey.NamespaceSlug != "app" || gotKey.EnvironmentSlug != "dev" {
		t.Errorf("GetKey = %+v", gotKey)
	}

	// A missing value reads as present=false (DOM-009), distinct from empty.
	_, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue(missing): %v", err)
	}
	if present {
		t.Errorf("GetValue before write: present=true, want missing")
	}

	// Write an exact value (bytes preserved) and read it back.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "hello.world", "en", "  Hello\nWorld  ")
	value, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if !present || value.Value != "  Hello\nWorld  " {
		t.Errorf("GetValue = %+v present=%v, want exact bytes preserved", value, present)
	}
	if value.Version != 1 {
		t.Errorf("Version = %d, want 1", value.Version)
	}

	// Update the value: the per-value version increments (DOM-011).
	fixture.putValue(t, ctx, actor, application, "dev", "app", "hello.world", "en", "updated")
	value, _, err = fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello.world", "en")
	if err != nil {
		t.Fatalf("GetValue(updated): %v", err)
	}
	if value.Value != "updated" || value.Version != 2 {
		t.Errorf("after update = %+v, want value=updated version=2", value)
	}

	// An empty string is a present, intentional value (DOM-009).
	fixture.putValue(t, ctx, actor, application, "dev", "app", "hello.world", "de", "")
	empty, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello.world", "de")
	if err != nil {
		t.Fatalf("GetValue(empty): %v", err)
	}
	if !present || empty.Value != "" {
		t.Errorf("empty value = %+v present=%v, want present empty string", empty, present)
	}

	// DeleteValue returns the value to missing while key presence remains.
	delValue, err := fixture.service.DeleteValue(bg, actor, translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "hello.world", Locale: "de", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("DeleteValue: %v", err)
	}
	if delValue.Status != 200 || !delValue.Removed {
		t.Errorf("DeleteValue = %+v, want status 200 removed", delValue)
	}
	_, present, err = fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello.world", "de")
	if err != nil {
		t.Fatalf("GetValue(after DeleteValue): %v", err)
	}
	if present {
		t.Errorf("after DeleteValue: present=true, want missing")
	}
	if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "hello.world"); err != nil {
		t.Errorf("key presence must remain after DeleteValue: %v", err)
	}

	// DeleteKey removes presence; a subsequent GetKey reports not found.
	delKey, err := fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "hello.world", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if delKey.Status != 200 {
		t.Errorf("DeleteKey = %+v, want status 200", delKey)
	}
	_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "hello.world")
	requireServiceError(t, err, 404, translations.CodeTranslationKeyNotFound, "GetKey after DeleteKey")
}

// crudEnvironmentLocality proves key presence and values are environment-local
// (DOM-007): the same key text in another environment is independent, and no
// read path falls back across environments (DOM-009).
func crudEnvironmentLocality(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "locality@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	fixture.putValue(t, ctx, actor, application, "dev", "app", "shared.key", "en", "dev-value")

	// The same key in prod is a separate presence with a missing value.
	_, present, err := fixture.service.GetValue(bg, actor, application.Slug, "prod", "app", "shared.key", "en")
	if err != nil {
		t.Fatalf("GetValue(prod): %v", err)
	}
	if present {
		t.Errorf("prod value present=true, want missing (no cross-environment fallback)")
	}
	if _, err := fixture.service.GetKey(bg, actor, application.Slug, "prod", "app", "shared.key"); err == nil {
		t.Errorf("prod key presence must be independent (absent), got no error")
	} else {
		requireServiceError(t, err, 404, translations.CodeTranslationKeyNotFound, "GetKey(prod)")
	}

	// Writing prod independently must not disturb dev.
	fixture.putValue(t, ctx, actor, application, "prod", "app", "shared.key", "en", "prod-value")
	dev, _, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "shared.key", "en")
	if err != nil {
		t.Fatalf("GetValue(dev): %v", err)
	}
	if dev.Value != "dev-value" {
		t.Errorf("dev value = %q, want dev-value (unchanged)", dev.Value)
	}
}

// crudExactKeyFilter proves the exact-key filter (DOM-012).
func crudExactKeyFilter(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	user := fixture.createUser(t, "exact@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.title", "en", "Title")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.title.sub", "en", "Sub")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.body", "en", "Body")

	page := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en", KeyExact: "app.title",
	}, "", 100)
	got := cellKeys(page)
	if len(got) != 1 || got[0] != "app/app.title/en" {
		t.Errorf("exact filter cells = %v, want [app/app.title/en]", got)
	}
}

// crudKeyPrefixFilter proves the key-prefix filter (DOM-012), including that
// dotted keys are matched as literal prefixes (dots are key characters, not
// nesting, DOM-007).
func crudKeyPrefixFilter(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	user := fixture.createUser(t, "prefix@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.title", "en", "Title")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.title.sub", "en", "Sub")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "app.body", "en", "Body")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "other", "en", "Other")

	page := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en", KeyPrefix: "app.",
	}, "", 100)
	got := cellKeys(page)
	want := []string{"app/app.body/en", "app/app.title/en", "app/app.title.sub/en"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("prefix filter cells = %v, want %v", got, want)
	}

	// A prefix that is also a complete key matches that key and its
	// extensions (literal prefix semantics).
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en", KeyPrefix: "app.title",
	}, "", 100)
	got = cellKeys(page)
	want = []string{"app/app.title/en", "app/app.title.sub/en"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("prefix 'app.title' cells = %v, want %v", got, want)
	}
}

// crudNamespaceLocaleFilters proves the namespace and locale filters (DOM-012).
func crudNamespaceLocaleFilters(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	user := fixture.createUser(t, "nsloc@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	fixture.putValue(t, ctx, actor, application, "dev", "app", "k1", "en", "app-en")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k1", "de", "app-de")
	fixture.putValue(t, ctx, actor, application, "dev", "admin", "k1", "en", "admin-en")

	// Namespace filter isolates one namespace.
	page := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "admin",
	}, "", 100)
	for _, cell := range page.Cells {
		if cell.NamespaceSlug != "admin" {
			t.Errorf("namespace filter returned cell in %q", cell.NamespaceSlug)
		}
	}
	if len(page.Cells) == 0 {
		t.Errorf("namespace filter returned no cells, want admin cells")
	}

	// Locale filter isolates one locale across namespaces.
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", Locale: "de",
	}, "", 100)
	for _, cell := range page.Cells {
		if cell.Locale != "de" {
			t.Errorf("locale filter returned cell in %q", cell.Locale)
		}
	}

	// Combined namespace + locale filter.
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "de",
	}, "", 100)
	got := cellKeys(page)
	if len(got) != 1 || got[0] != "app/k1/de" {
		t.Errorf("combined filter cells = %v, want [app/k1/de]", got)
	}

	// A nonexistent namespace filter is a 404 (round-1 coherence-M2: uniform
	// filter-target existence classification across env/namespace/locale).
	_, err := fixture.listCellsErr(actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "nonexistent",
	}, "", 100)
	requireServiceError(t, err, 404, translations.CodeNamespaceNotFound, "nonexistent namespace filter")

	// A nonexistent locale filter is likewise a 404.
	_, err = fixture.listCellsErr(actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "fr",
	}, "", 100)
	requireServiceError(t, err, 404, translations.CodeLanguageNotFound, "nonexistent locale filter")
}

// crudMissingEmptyStateFilters proves the missing/empty state filters
// (DOM-012) and the missing-versus-empty distinction (DOM-009): missing cells
// are synthesized across the application locales, and an empty string is a
// present cell distinct from missing.
func crudMissingEmptyStateFilters(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	user := fixture.createUser(t, "state@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// k1 has en present, de missing. k2 has en empty, de present.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k1", "en", "value")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k2", "en", "")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k2", "de", "wert")

	// Missing filter: k1/de is missing; k2 has both locales present.
	page := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", State: translations.CellStateMissing,
	}, "", 100)
	got := cellKeys(page)
	if len(got) != 1 || got[0] != "app/k1/de" {
		t.Errorf("missing filter cells = %v, want [app/k1/de]", got)
	}
	for _, cell := range page.Cells {
		if cell.Present {
			t.Errorf("missing filter returned present cell %+v", cell)
		}
	}

	// Empty filter: only k2/en (present empty string).
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", State: translations.CellStateEmpty,
	}, "", 100)
	got = cellKeys(page)
	if len(got) != 1 || got[0] != "app/k2/en" {
		t.Errorf("empty filter cells = %v, want [app/k2/en]", got)
	}
	if !page.Cells[0].Present || page.Cells[0].Value != "" {
		t.Errorf("empty filter cell = %+v, want present empty", page.Cells[0])
	}

	// Non-empty filter: k1/en and k2/de.
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", State: translations.CellStateNonEmpty,
	}, "", 100)
	got = cellKeys(page)
	want := []string{"app/k1/en", "app/k2/de"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("non-empty filter cells = %v, want %v", got, want)
	}

	// All states: the full grid of 2 keys x 2 locales = 4 cells.
	page = fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app",
	}, "", 100)
	if len(page.Cells) != 4 {
		t.Errorf("all-states grid = %d cells, want 4 (2 keys x 2 locales)", len(page.Cells))
	}
}

// crudCursorPaginationDeterministic proves deterministic cursor pagination
// (DOM-012): a total (namespace, key, locale) ASCII ordering, stable pages,
// and no duplicates or skips across pages.
func crudCursorPaginationDeterministic(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	user := fixture.createUser(t, "page@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Seed keys whose ASCII order differs from insertion order.
	for _, key := range []string{"b.key", "a.key", "c.key", "a.key.x", "d.key"} {
		fixture.putValue(t, ctx, actor, application, "dev", "app", key, "en", "v-"+key)
	}

	// Page through with limit 2 and collect every cell.
	var collected []string
	cursor := ""
	pages := 0
	for {
		page := fixture.listCells(t, actor, application, translations.CellFilter{
			EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en",
		}, cursor, 2)
		collected = append(collected, cellKeys(page)...)
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		if pages > 10 {
			t.Fatalf("pagination did not terminate after %d pages", pages)
		}
	}
	want := []string{"app/a.key/en", "app/a.key.x/en", "app/b.key/en", "app/c.key/en", "app/d.key/en"}
	if strings.Join(collected, ",") != strings.Join(want, ",") {
		t.Errorf("paginated cells = %v, want deterministic ASCII order %v", collected, want)
	}

	// Re-running the first page returns the identical page (determinism).
	first := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en",
	}, "", 2)
	again := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en",
	}, "", 2)
	if strings.Join(cellKeys(first), ",") != strings.Join(cellKeys(again), ",") || first.NextCursor != again.NextCursor {
		t.Errorf("repeated first page differs: %v vs %v", cellKeys(first), cellKeys(again))
	}

	// An invalid cursor is a 400, never a silent restart.
	_, err := fixture.service.ListCells(context.Background(), actor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "dev",
	}, "not-a-valid-cursor!!!", 10)
	requireServiceError(t, err, 400, translations.CodeInvalidArgument, "invalid cursor")
}

// crudPaginationUnderConcurrentInsertion proves keyset pagination stays
// correct (no duplicates, no skips of returned cells) when cells are inserted
// CONCURRENTLY with page fetches (DOM-012). Round-1 tests-m2: the inserts run
// in a separate goroutine released by a start barrier so they genuinely
// overlap the pagination loop, rather than happening sequentially between
// fetches in the test goroutine.
func crudPaginationUnderConcurrentInsertion(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "concurrent@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	for _, key := range []string{"a", "c", "e", "g"} {
		fixture.putValue(t, ctx, actor, application, "dev", "app", key, "en", "v")
	}

	filter := translations.CellFilter{EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en"}

	// First page (limit 2) returns a, c; the cursor rests at c.
	page := fixture.listCells(t, actor, application, filter, "", 2)
	first := cellKeys(page)
	if strings.Join(first, ",") != "app/a/en,app/c/en" {
		t.Fatalf("first page = %v, want [app/a/en app/c/en]", first)
	}

	// Pre-generate the writer's idempotency keys on the test goroutine (the
	// deterministic generator and t.Helper/t.Fatalf are test-goroutine bound).
	writerKeys := []string{"aa", "b", "d", "f", "h"}
	writerIdemKeys := make([]string, len(writerKeys))
	for i := range writerKeys {
		writerIdemKeys[i] = fixture.nextKey(t, ctx)
	}

	// The writer inserts cells sorting before, between, and after the cursor
	// position, in its own goroutine, concurrently with the page fetches.
	start := make(chan struct{})
	writerDone := make(chan struct{})
	writeErrs := make(chan error, len(writerKeys))
	go func() {
		defer close(writerDone)
		<-start
		for i, key := range writerKeys {
			_, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: key, Locale: "en", Value: "v", IdempotencyKey: writerIdemKeys[i],
			})
			if err != nil {
				writeErrs <- err
				return
			}
		}
	}()

	// Release the writer and paginate concurrently with it. Already-returned
	// cells (a, c) must not reappear; cells sorting after the cursor may appear.
	close(start)
	var concurrent []string
	cursor := page.NextCursor
	for cursor != "" {
		page = fixture.listCells(t, actor, application, filter, cursor, 2)
		concurrent = append(concurrent, cellKeys(page)...)
		cursor = page.NextCursor
	}
	<-writerDone
	close(writeErrs)
	for err := range writeErrs {
		t.Errorf("concurrent PutValue: %v", err)
	}

	// Keyset invariant: no cell is returned twice across the concurrent sweep.
	seen := map[string]bool{}
	for _, cell := range first {
		seen[cell] = true
	}
	for _, cell := range concurrent {
		if seen[cell] {
			t.Errorf("cell %q returned twice across pages", cell)
		}
		seen[cell] = true
	}

	// After the writer completes, a final full sweep returns the definitive
	// set: every seeded and concurrently-inserted cell exactly once, in order.
	var final []string
	cursor = ""
	for {
		page = fixture.listCells(t, actor, application, filter, cursor, 100)
		final = append(final, cellKeys(page)...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	want := []string{"app/a/en", "app/aa/en", "app/b/en", "app/c/en", "app/d/en", "app/e/en", "app/f/en", "app/g/en", "app/h/en"}
	if strings.Join(final, ",") != strings.Join(want, ",") {
		t.Errorf("final sweep = %v, want %v", final, want)
	}
}

// crudListCellsEdgeCases pins the ListCells boundary and filter-binding
// behavior (round-1 tests-m4, ux-m6, tests-m7): limit boundaries, an exact-key
// filter across the full grid, a nonexistent-locale 404, cursor/fingerprint
// binding, and that structure (the locale set) is read fresh per call while
// content within one call is snapshot-consistent.
func crudListCellsEdgeCases(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "edges@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Seed two namespaces x two locales so the full grid is 2 keys x 2
	// namespaces x 2 locales.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k1", "en", "app-en")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k1", "de", "app-de")
	fixture.putValue(t, ctx, actor, application, "dev", "admin", "k1", "en", "admin-en")
	fixture.putValue(t, ctx, actor, application, "dev", "admin", "k2", "de", "admin-de")

	// Limit boundaries: 0 means the default page size; 1 and maxPageSize (1000)
	// are valid; negative and over-max are 400.
	page := fixture.listCells(t, actor, application, translations.CellFilter{EnvironmentSlug: "dev"}, "", 0)
	if len(page.Cells) == 0 {
		t.Errorf("limit 0 (default) returned no cells")
	}
	one := fixture.listCells(t, actor, application, translations.CellFilter{EnvironmentSlug: "dev"}, "", 1)
	if len(one.Cells) != 1 || one.NextCursor == "" {
		t.Errorf("limit 1 = %d cells cursor=%q, want exactly 1 cell with a continuation", len(one.Cells), one.NextCursor)
	}
	max := fixture.listCells(t, actor, application, translations.CellFilter{EnvironmentSlug: "dev"}, "", 1000)
	if max.NextCursor != "" {
		t.Errorf("limit 1000 left a continuation %q, want the whole grid in one page", max.NextCursor)
	}
	for _, bad := range []int{-1, 1001} {
		_, err := fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{EnvironmentSlug: "dev"}, "", bad)
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, fmt.Sprintf("limit %d", bad))
	}

	// Exact-key filter across the FULL grid: KeyExact matches the key in every
	// namespace and locale, synthesizing missing cells across the application
	// locales (DOM-012 grid model). k1 has presence in both namespaces; admin
	// lacks a de value, so admin/k1/de is a synthesized missing cell. Total
	// order is ASCII by (namespace, key, locale).
	exact := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", KeyExact: "k1",
	}, "", 100)
	gotExact := cellKeys(exact)
	wantExact := []string{"admin/k1/de", "admin/k1/en", "app/k1/de", "app/k1/en"}
	if strings.Join(gotExact, ",") != strings.Join(wantExact, ",") {
		t.Errorf("exact-key grid = %v, want %v", gotExact, wantExact)
	}
	for _, cell := range exact.Cells {
		// admin/k1/de was never written; it must appear as a missing cell.
		wantPresent := !(cell.NamespaceSlug == "admin" && cell.Locale == "de")
		if cell.Present != wantPresent {
			t.Errorf("cell %s/%s/%s Present=%v, want %v", cell.NamespaceSlug, cell.Key, cell.Locale, cell.Present, wantPresent)
		}
	}

	// Nonexistent-locale filter is a 404 (uniform with namespace/env).
	_, err := fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "dev", Locale: "fr",
	}, "", 10)
	requireServiceError(t, err, 404, translations.CodeLanguageNotFound, "nonexistent locale")

	// Nonexistent-environment filter is a 404 too (round-2 coherence minor 2:
	// this leg was untested; environment is the required filter dimension, so a
	// filter naming a missing environment is classified with its own sentinel,
	// uniform with the namespace/locale legs above).
	_, err = fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "staging",
	}, "", 10)
	requireServiceError(t, err, 404, translations.CodeEnvironmentNotFound, "nonexistent environment")

	// Contrast (round-1 ux-m1 / round-2 ux minor 2): a VALID filter that simply
	// matches no cells — an exact key that does not exist in an existing
	// environment/namespace — returns an empty page whose Cells slice is
	// NON-NIL (so JSON marshaling emits [] rather than null), not a 404.
	empty := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", KeyExact: "no.such.key",
	}, "", 10)
	if len(empty.Cells) != 0 {
		t.Errorf("valid no-match filter returned %d cells, want 0", len(empty.Cells))
	}
	if empty.Cells == nil {
		t.Error("empty page Cells is nil, want a non-nil empty slice (ux-m1 normalization)")
	}

	// Cursor/fingerprint binding (ux-m6): a cursor minted for one filter is
	// rejected against a different filter rather than paginating the wrong set.
	firstPage := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app",
	}, "", 1)
	if firstPage.NextCursor == "" {
		t.Fatalf("expected a continuation cursor for the app-namespace page")
	}
	_, err = fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "admin", // different filter
	}, firstPage.NextCursor, 1)
	requireServiceError(t, err, 400, translations.CodeInvalidArgument, "cursor filter mismatch")

	// Structure read-through freshness (tests-m7): the grid dimensions are read
	// fresh on each call (on the pool), NOT pinned to a stale snapshot. Adding a
	// locale after the first call is reflected in the NEXT call's synthesized
	// missing cells.
	before := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", KeyExact: "k1",
	}, "", 100)
	if len(before.Cells) != 2 {
		t.Fatalf("before adding locale: %d cells, want 2 (en+de)", len(before.Cells))
	}
	if _, err := fixture.languages.Add(bg, application.ID, "fr", false); err != nil {
		t.Fatalf("add locale fr: %v", err)
	}
	after := fixture.listCells(t, actor, application, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app", KeyExact: "k1",
	}, "", 100)
	if len(after.Cells) != 3 {
		t.Errorf("after adding locale: %d cells, want 3 (en+de+fr synthesized)", len(after.Cells))
	}
	var sawFrMissing bool
	for _, cell := range after.Cells {
		if cell.Locale == "fr" && !cell.Present {
			sawFrMissing = true
		}
	}
	if !sawFrMissing {
		t.Errorf("new locale fr not synthesized as a missing cell: %+v", cellKeys(after))
	}
}

// crudPutValueNoOpAudit pins the actual-change no-op semantics for PutValue
// (round-1 tests-m5, DOM-011) and its documented audit asymmetry (ADR-0030
// section 6). Writing bytes identical to the stored value advances no version
// and no content revision. Unlike PutKey/DeleteValue — whose stores return a
// created/removed actual-change signal — the P2-006 store exposes no
// actual-change signal for PutValue (and ADR-0029 forbids redefining that
// API), so a no-op value-write STILL emits a translation.value.written event
// recording the unmoved version and content revision. Suppressing no-op
// value-write events was deferred to P2-012, which dispositioned the
// deferral as OPEN (ADR-0037 section 5: it needs an ADR-0029-guarded additive
// store signal, scheduled separately). This case pins the contract-level
// emission behavior through a recording recorder.
func crudPutValueNoOpAudit(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "noop@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// First write: creates the value (version 1) and emits one audit event.
	first, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "noop.k", Locale: "en", Value: "same", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("first PutValue: %v", err)
	}
	if first.Status != 200 {
		t.Fatalf("first PutValue status = %d, want 200", first.Status)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Fatalf("audit after first write = %d, want 1", got)
	}
	revBefore := fixture.contentRevision(t, application.ID, "dev")

	// No-op write (fresh ULID): identical bytes -> 200, NO version bump, NO
	// content-revision bump. Per ADR-0030 section 6 the value-written event IS
	// still emitted (no store actual-change signal exists to suppress it), and
	// it records the UNMOVED version and content revision.
	noop, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "noop.k", Locale: "en", Value: "same", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("no-op PutValue: %v", err)
	}
	if noop.Status != 200 {
		t.Errorf("no-op PutValue status = %d, want 200", noop.Status)
	}
	value, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "noop.k", "en")
	if err != nil || !present {
		t.Fatalf("GetValue after no-op: present=%v err=%v", present, err)
	}
	if value.Version != 1 {
		t.Errorf("version after no-op = %d, want 1 (no-op must not advance the version)", value.Version)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got != revBefore {
		t.Errorf("content revision after no-op = %d, want unchanged %d", got, revBefore)
	}
	// The documented asymmetry: the no-op value-write event IS present...
	if got := fixture.audit.count(); got != 2 {
		t.Fatalf("audit after no-op = %d, want 2 (ADR-0030 §6: no-op value-write still emits)", got)
	}
	// ...and it records the unmoved version and content revision.
	events := fixture.audit.snapshot()
	noopEvent := events[len(events)-1]
	if noopEvent.Action != translations.ActionValueWritten {
		t.Errorf("no-op audit action = %q, want %q", noopEvent.Action, translations.ActionValueWritten)
	}
	if noopEvent.AuditChangeCounts["version"] != "1" {
		t.Errorf("no-op audit version = %q, want 1 (unmoved)", noopEvent.AuditChangeCounts["version"])
	}
	if noopEvent.ContentRevision != revBefore {
		t.Errorf("no-op audit content revision = %d, want unmoved %d", noopEvent.ContentRevision, revBefore)
	}

	// A real change (different bytes, fresh ULID) advances the version, moves
	// the content revision, and emits another event — confirming the no-op
	// above was a true no-op in storage terms.
	changed, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "noop.k", Locale: "en", Value: "different", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("changed PutValue: %v", err)
	}
	if changed.Status != 200 {
		t.Errorf("changed PutValue status = %d, want 200", changed.Status)
	}
	value, _, err = fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "noop.k", "en")
	if err != nil {
		t.Fatalf("GetValue after change: %v", err)
	}
	if value.Version != 2 {
		t.Errorf("version after real change = %d, want 2", value.Version)
	}
	if got := fixture.contentRevision(t, application.ID, "dev"); got <= revBefore {
		t.Errorf("content revision after real change = %d, want > %d", got, revBefore)
	}
	if got := fixture.audit.count(); got != 3 {
		t.Errorf("audit after real change = %d, want 3", got)
	}
}

// crudMutationReplay proves API-008 replay: the same scoped ULID key with the
// same canonical payload replays the original status and bounded summary
// without re-executing the write (the per-value version does not advance).
func crudMutationReplay(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "replay@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	key := fixture.nextKey(t, ctx)
	cmd := translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "replay.key", Locale: "en", Value: "once", IdempotencyKey: key,
	}
	first, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first PutValue: %v", err)
	}
	if first.Replayed {
		t.Errorf("first execution marked replayed")
	}

	// Same key + same payload replays the original result.
	second, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("replay PutValue: %v", err)
	}
	if !second.Replayed {
		t.Errorf("second call not marked replayed")
	}
	if second.Status != first.Status {
		t.Errorf("replay status = %d, want original %d", second.Status, first.Status)
	}
	if string(second.Summary) != string(first.Summary) {
		t.Errorf("replay summary = %s, want original %s", second.Summary, first.Summary)
	}

	// The write executed exactly once: the version is still 1 and only one
	// audit event was emitted (replays never re-emit).
	value, _, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "replay.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if value.Version != 1 {
		t.Errorf("version = %d after replay, want 1 (no re-execution)", value.Version)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1 (replay must not re-emit)", got)
	}
}

// crudMutationConcurrentReplay proves API-008 single-flight: concurrent
// same-key, same-payload callers execute exactly once and every other caller
// replays the original result.
func crudMutationConcurrentReplay(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "concurrent-replay@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	key := fixture.nextKey(t, ctx)
	cmd := translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "flight.key", Locale: "en", Value: "single", IdempotencyKey: key,
	}

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var replays, firsts, failures int
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			result, err := fixture.service.PutValue(bg, actor, cmd)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures++
				return
			}
			if result.Replayed {
				replays++
			} else {
				firsts++
			}
		}()
	}
	wg.Wait()
	if failures != 0 {
		t.Errorf("failures = %d, want 0", failures)
	}
	if firsts != 1 {
		t.Errorf("first executions = %d, want exactly 1 (single-flight)", firsts)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}
	// Exactly one domain write and one audit event.
	value, _, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "flight.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if value.Version != 1 {
		t.Errorf("version = %d, want 1 (single execution)", value.Version)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1", got)
	}
}

// crudMutationPayloadMismatch proves API-008 payload-mismatch: the same
// scoped ULID key with a different canonical payload returns 409
// idempotency_payload_mismatch and never executes the new write.
func crudMutationPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "mismatch@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	key := fixture.nextKey(t, ctx)
	first, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "mismatch.key", Locale: "en", Value: "original", IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("first PutValue: %v", err)
	}
	if first.Replayed {
		t.Fatalf("first execution marked replayed")
	}

	// Same key, different value bytes -> different payload hash -> 409.
	_, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "mismatch.key", Locale: "en", Value: "changed", IdempotencyKey: key,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "payload mismatch")

	// Same key, different target cell (locale) -> different payload hash -> 409.
	_, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "mismatch.key", Locale: "de", Value: "original", IdempotencyKey: key,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "target mismatch")

	// The stored value is the original; the mismatched writes never executed.
	value, _, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "mismatch.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if value.Value != "original" || value.Version != 1 {
		t.Errorf("value = %+v, want original version 1 (mismatch must not write)", value)
	}
}

// crudMutationExpiry proves API-008 expiry: at/after the retention boundary
// the same ULID key returns 410 idempotency_key_expired and is never
// re-executed, even though the original write committed.
func crudMutationExpiry(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "expiry@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	key := fixture.nextKey(t, ctx)
	cmd := translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "expiry.key", Locale: "en", Value: "first", IdempotencyKey: key,
	}
	if _, err := fixture.service.PutValue(bg, actor, cmd); err != nil {
		t.Fatalf("first PutValue: %v", err)
	}

	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// One instant before the boundary still replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	replay, err := fixture.service.PutValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("just before expiry must replay: %v", err)
	}
	if !replay.Replayed {
		t.Errorf("just before expiry: Replayed=false, want true")
	}

	// Exactly at the boundary: 410 and no re-execution.
	ctx.Clock.Set(expiry)
	_, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "expiry.key", Locale: "en", Value: "second", IdempotencyKey: key,
	})
	requireServiceError(t, err, 410, "idempotency_key_expired", "expiry boundary")

	// The stored value is still the original first write (no re-execution).
	value, _, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "expiry.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if value.Value != "first" || value.Version != 1 {
		t.Errorf("value = %+v, want first version 1 (expired key must not re-execute)", value)
	}
}

// crudMutationPutKeyIdempotency proves API-008 on PutKey (round-1 F4: the
// original suite drove only PutValue): replay returns the original result
// without re-executing, a payload mismatch returns 409, expiry returns 410,
// and the already-present no-op records a 200 with no audit event.
func crudMutationPutKeyIdempotency(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "pk-idem@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	key := fixture.nextKey(t, ctx)
	cmd := translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.pk", IdempotencyKey: key,
	}
	first, err := fixture.service.PutKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first PutKey: %v", err)
	}
	if first.Replayed || !first.Created {
		t.Errorf("first PutKey = %+v, want first-execution created", first)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Fatalf("audit after create = %d, want 1", got)
	}

	// Replay: same key + same payload replays without re-executing.
	second, err := fixture.service.PutKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("replay PutKey: %v", err)
	}
	if !second.Replayed {
		t.Errorf("replay not marked replayed")
	}
	if second.Status != first.Status || string(second.Summary) != string(first.Summary) {
		t.Errorf("replay = %+v, want original status/summary", second)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit after replay = %d, want 1 (replay must not re-emit)", got)
	}

	// Payload mismatch: same ULID key, different target key -> 409.
	_, err = fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.pk.other", IdempotencyKey: key,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "PutKey payload mismatch")

	// No-op semantics (fresh ULID): PutKey on an already-present key is an
	// actual-change no-op — 200, created=false, and NO audit event.
	noop, err := fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.pk", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("no-op PutKey: %v", err)
	}
	if noop.Status != 200 || noop.Created {
		t.Errorf("no-op PutKey = %+v, want 200 created=false", noop)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit after no-op PutKey = %d, want 1 (no-op must not emit)", got)
	}

	// Expiry (last: moves the monotonic clock forward, never backward): at the
	// retention boundary the same ULID key returns 410.
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ctx.Clock.Set(fixture.idem.Policy().ExpiryAt(keyULID))
	_, err = fixture.service.PutKey(bg, actor, cmd)
	requireServiceError(t, err, 410, "idempotency_key_expired", "PutKey expiry")
}

// crudMutationDeleteKeyIdempotency proves API-008 on DeleteKey (round-1 F4):
// replay, payload-mismatch 409, expiry 410, and that deleting a missing key is
// a recorded 404 known-failure (replayable, no audit) rather than a 200 no-op.
func crudMutationDeleteKeyIdempotency(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "dk-idem@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Seed a key+value to delete.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "idem.dk", "en", "v")
	auditBefore := fixture.audit.count()

	key := fixture.nextKey(t, ctx)
	cmd := translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dk", IdempotencyKey: key,
	}
	first, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first DeleteKey: %v", err)
	}
	if first.Replayed || first.Status != 200 {
		t.Errorf("first DeleteKey = %+v, want first-execution 200", first)
	}
	if got := fixture.audit.count(); got != auditBefore+1 {
		t.Fatalf("audit after delete = %d, want %d", got, auditBefore+1)
	}

	// Replay: the key stays deleted and no second audit event is emitted.
	second, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("replay DeleteKey: %v", err)
	}
	if !second.Replayed {
		t.Errorf("replay not marked replayed")
	}
	if got := fixture.audit.count(); got != auditBefore+1 {
		t.Errorf("audit after replay = %d, want %d (replay must not re-emit)", got, auditBefore+1)
	}
	_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "idem.dk")
	requireServiceError(t, err, 404, translations.CodeTranslationKeyNotFound, "GetKey after delete replay")

	// Payload mismatch: same ULID key, different target key -> 409.
	_, err = fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dk.other", IdempotencyKey: key,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "DeleteKey payload mismatch")

	// Missing-key semantics (fresh ULID): deleting a missing key is a RECORDED
	// 404 known-failure outcome (DOM-010), returned with a nil error and
	// Replayed=false on first execution — distinct from DeleteValue's 200
	// no-op. It emits no audit event (status >= 400).
	auditBeforeMissing := fixture.audit.count()
	missing, err := fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dk.never", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("DeleteKey missing returned error: %v (want recorded outcome, nil error)", err)
	}
	if missing.Status != 404 {
		t.Errorf("DeleteKey missing status = %d, want recorded 404", missing.Status)
	}
	if got := fixture.audit.count(); got != auditBeforeMissing {
		t.Errorf("audit after missing DeleteKey = %d, want %d (known-failure emits nothing)", got, auditBeforeMissing)
	}

	// Expiry (last: moves the monotonic clock forward, never backward): at the
	// retention boundary the same ULID key returns 410.
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ctx.Clock.Set(fixture.idem.Policy().ExpiryAt(keyULID))
	_, err = fixture.service.DeleteKey(bg, actor, cmd)
	requireServiceError(t, err, 410, "idempotency_key_expired", "DeleteKey expiry")
}

// crudMutationDeleteValueIdempotency proves API-008 on DeleteValue (round-1
// F4): replay, payload-mismatch 409, expiry 410, and the already-missing
// no-op records a 200 with no audit event.
func crudMutationDeleteValueIdempotency(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "dv-idem@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Seed a key with an en value (de stays missing).
	fixture.putValue(t, ctx, actor, application, "dev", "app", "idem.dv", "en", "v")
	auditBefore := fixture.audit.count()

	key := fixture.nextKey(t, ctx)
	cmd := translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dv", Locale: "en", IdempotencyKey: key,
	}
	first, err := fixture.service.DeleteValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first DeleteValue: %v", err)
	}
	if first.Replayed || !first.Removed {
		t.Errorf("first DeleteValue = %+v, want first-execution removed", first)
	}
	if got := fixture.audit.count(); got != auditBefore+1 {
		t.Fatalf("audit after delete = %d, want %d", got, auditBefore+1)
	}

	// Replay: the value stays missing, key presence remains, no re-emit.
	second, err := fixture.service.DeleteValue(bg, actor, cmd)
	if err != nil {
		t.Fatalf("replay DeleteValue: %v", err)
	}
	if !second.Replayed {
		t.Errorf("replay not marked replayed")
	}
	if got := fixture.audit.count(); got != auditBefore+1 {
		t.Errorf("audit after replay = %d, want %d", got, auditBefore+1)
	}
	// Key presence remains (DOM-009): GetKey still succeeds, value is missing.
	if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "idem.dv"); err != nil {
		t.Errorf("GetKey after DeleteValue: %v (key presence must remain)", err)
	}
	if _, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "idem.dv", "en"); err != nil || present {
		t.Errorf("GetValue after DeleteValue = present=%v err=%v, want missing", present, err)
	}

	// Payload mismatch: same ULID key, different locale -> 409.
	_, err = fixture.service.DeleteValue(bg, actor, translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dv", Locale: "de", IdempotencyKey: key,
	})
	requireServiceError(t, err, 409, "idempotency_payload_mismatch", "DeleteValue payload mismatch")

	// No-op semantics (fresh ULID): DeleteValue on an already-missing value
	// (de was never set) is an actual-change no-op — 200, removed=false, and
	// NO audit event.
	noop, err := fixture.service.DeleteValue(bg, actor, translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "idem.dv", Locale: "de", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("no-op DeleteValue: %v", err)
	}
	if noop.Status != 200 || noop.Removed {
		t.Errorf("no-op DeleteValue = %+v, want 200 removed=false", noop)
	}
	if got := fixture.audit.count(); got != auditBefore+1 {
		t.Errorf("audit after no-op DeleteValue = %d, want %d (no-op must not emit)", got, auditBefore+1)
	}

	// Expiry (last: moves the monotonic clock forward, never backward): at the
	// retention boundary the same ULID key returns 410.
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	ctx.Clock.Set(fixture.idem.Policy().ExpiryAt(keyULID))
	_, err = fixture.service.DeleteValue(bg, actor, cmd)
	requireServiceError(t, err, 410, "idempotency_key_expired", "DeleteValue expiry")
}

// crudMutationIdempotencyScopeIsolation proves the API-008 uniqueness boundary
// (round-1 F4 service-level scope isolation): the scoped key is
// (subject, operation, application_scope, idempotency_key), so reusing one
// ULID across a different subject, a different operation, or a different
// application is an INDEPENDENT execution — never a replay and never a 409.
func crudMutationIdempotencyScopeIsolation(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	userA := fixture.createUser(t, "scope-a@example.com")
	userB := fixture.createUser(t, "scope-b@example.com")
	appOne := fixture.createApplication(t, "acme")
	appTwo := fixture.createApplication(t, "globex")
	for _, app := range []domain.Application{appOne, appTwo} {
		fixture.buildStructure(t, app.ID)
	}
	fixture.grantReadWrite(t, appOne.ID, userA.ID)
	fixture.grantReadWrite(t, appOne.ID, userB.ID)
	fixture.grantReadWrite(t, appTwo.ID, userA.ID)
	actorA := actorFor(userA)
	actorB := actorFor(userB)

	// One ULID key reused across every scope dimension.
	shared := fixture.nextKey(t, ctx)

	// Baseline: userA PutValue on appOne executes (first execution).
	base, err := fixture.service.PutValue(bg, actorA, translations.PutValueCommand{
		ApplicationSlug: appOne.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "scope.k", Locale: "en", Value: "a", IdempotencyKey: shared,
	})
	if err != nil || base.Replayed {
		t.Fatalf("baseline PutValue = %+v err=%v, want first execution", base, err)
	}
	// Same scope + same key replays (control).
	control, err := fixture.service.PutValue(bg, actorA, translations.PutValueCommand{
		ApplicationSlug: appOne.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "scope.k", Locale: "en", Value: "a", IdempotencyKey: shared,
	})
	if err != nil || !control.Replayed {
		t.Fatalf("control replay = %+v err=%v, want replayed", control, err)
	}

	// Different SUBJECT (userB), same operation+application+ULID: independent
	// first execution, not a replay of userA's record and not a 409.
	otherSubject, err := fixture.service.PutValue(bg, actorB, translations.PutValueCommand{
		ApplicationSlug: appOne.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "scope.k", Locale: "en", Value: "b", IdempotencyKey: shared,
	})
	if err != nil {
		t.Fatalf("different-subject PutValue: %v (want independent execution)", err)
	}
	if otherSubject.Replayed {
		t.Errorf("different subject replayed userA's record; scopes must isolate")
	}

	// Different OPERATION (PutKey vs PutValue), same subject+application+ULID:
	// independent first execution.
	otherOp, err := fixture.service.PutKey(bg, actorA, translations.PutKeyCommand{
		ApplicationSlug: appOne.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "scope.k", IdempotencyKey: shared,
	})
	if err != nil {
		t.Fatalf("different-operation PutKey: %v (want independent execution)", err)
	}
	if otherOp.Replayed {
		t.Errorf("different operation replayed; scopes must isolate")
	}

	// Different APPLICATION (appTwo), same subject+operation+ULID: independent
	// first execution (application_scope differs).
	otherApp, err := fixture.service.PutValue(bg, actorA, translations.PutValueCommand{
		ApplicationSlug: appTwo.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "scope.k", Locale: "en", Value: "a", IdempotencyKey: shared,
	})
	if err != nil {
		t.Fatalf("different-application PutValue: %v (want independent execution)", err)
	}
	if otherApp.Replayed {
		t.Errorf("different application replayed; scopes must isolate")
	}
}

// crudAPIKeySubjectDefaultDeny proves the authorization boundary for api-key
// subjects (round-1 coherence-M6: the original suite covered only user
// subjects). Until P2-004 wires API-key grant storage, an api-key subject
// holds no grants and is default-denied on every mutation and read, and the
// denial is NOT recorded as an idempotency outcome (authorization runs before
// the primitive).
func crudAPIKeySubjectDefaultDeny(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	// A user grant exists on the application, but the api-key subject holds no
	// grants of its own.
	user := fixture.createUser(t, "api-key-owner@example.com")
	fixture.grantReadWrite(t, application.ID, user.ID)

	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: "key_1"}}
	auditBefore := fixture.audit.count()

	_, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", Locale: "en", Value: "v", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key PutValue")
	_, err = fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key PutKey")
	_, err = fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key DeleteKey")
	_, err = fixture.service.DeleteValue(bg, actor, translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", Locale: "en", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key DeleteValue")
	_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "k")
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key GetKey")
	_, err = fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{EnvironmentSlug: "dev"}, "", 10)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "api-key ListCells")

	// Authorization denials are never recorded: no audit events and no
	// idempotency outcome was stored for the denied calls.
	if got := fixture.audit.count(); got != auditBefore {
		t.Errorf("audit after api-key denials = %d, want %d (denials emit nothing)", got, auditBefore)
	}
}

// crudMutationAuthorization proves the P2-001 authorization boundary on the
// translation mutations and reads (AUTH-003): default-deny without a grant,
// read/write independence, and namespace-scope fail-closed behavior.
func crudMutationAuthorization(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "authz@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	actor := actorFor(user)

	// No grants: every mutation and read is default-denied (403).
	_, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", Locale: "en", Value: "v", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "PutValue without grant")
	_, err = fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "PutKey without grant")
	_, err = fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "DeleteKey without grant")
	_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "k")
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "GetKey without grant")
	_, err = fixture.service.ListCells(bg, actor, application.Slug, translations.CellFilter{EnvironmentSlug: "dev"}, "", 10)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "ListCells without grant")

	// Read and write are independent (AUTH-002): a read-only grant allows
	// reads but not writes.
	fixture.grant(t, application.ID, user.ID, "content.read")
	if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "k"); err != nil {
		// key does not exist yet, but the decision must be authorization-pass
		// (404 key not found), not 403.
		requireServiceError(t, err, 404, translations.CodeTranslationKeyNotFound, "GetKey with read grant")
	}
	_, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", Locale: "en", Value: "v", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "PutValue with read-only grant")

	// A namespace-scoped write grant never satisfies a whole-environment
	// search (fail-closed, AUTH-009): ListCells without a namespace filter
	// requires whole-environment read.
	other := fixture.createUser(t, "nsonly@example.com")
	fixture.grant(t, application.ID, other.ID, "ns:dev:app:content.read")
	fixture.grant(t, application.ID, other.ID, "ns:dev:app:content.write")
	otherActor := actorFor(other)
	// Namespace-scoped search is allowed.
	if _, err := fixture.service.ListCells(bg, otherActor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "dev", NamespaceSlug: "app",
	}, "", 10); err != nil {
		t.Errorf("namespace-scoped ListCells with ns grant: %v", err)
	}
	// Whole-environment search is denied (namespace grant insufficient).
	_, err = fixture.service.ListCells(bg, otherActor, application.Slug, translations.CellFilter{
		EnvironmentSlug: "dev",
	}, "", 10)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "whole-environment ListCells with ns-only grant")
}

// crudReadPathValidationOrdering pins round-1 F1: the read paths (GetKey,
// GetValue) validate input BEFORE authorizing, exactly like the mutations, so
// the error contract is grant-independent. The same malformed input returns
// the same 400 for a fully-granted actor and for an actor with NO grants —
// previously the no-grant actor got a 403 because authorization fired on the
// raw unvalidated slug first (a grant-dependent error contract).
func crudReadPathValidationOrdering(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)

	granted := fixture.createUser(t, "f1-granted@example.com")
	fixture.grantReadWrite(t, application.ID, granted.ID)
	grantedActor := actorFor(granted)
	noGrant := fixture.createUser(t, "f1-nogrant@example.com")
	noGrantActor := actorFor(noGrant) // no grants at all

	// A slug that violates the ADR-0006 grammar (uppercase, underscore, "!").
	const badEnv = "Bad_Env!"
	const badNS = "Bad_Ns!"
	const badKey = "Bad Key!"

	// GetKey: identical malformed input -> identical 400 for both actors.
	for _, actor := range []translations.Actor{grantedActor, noGrantActor} {
		_, err := fixture.service.GetKey(bg, actor, application.Slug, badEnv, "app", "k")
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, "GetKey malformed environment")
		_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", badNS, "k")
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, "GetKey malformed namespace")
		_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", badKey)
		requireServiceError(t, err, 400, translations.CodeInvalidTranslationKey, "GetKey malformed key")
	}

	// GetValue: same grant-independent 400, including a malformed locale.
	for _, actor := range []translations.Actor{grantedActor, noGrantActor} {
		_, _, err := fixture.service.GetValue(bg, actor, application.Slug, badEnv, "app", "k", "en")
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, "GetValue malformed environment")
		_, _, err = fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "k", "Bad_Locale!")
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, "GetValue malformed locale")
	}

	// Read/write consistency: the mutation PutKey returns the SAME 400 for the
	// same malformed environment slug (validate -> resolve -> authorize order is
	// identical across reads and writes).
	for _, actor := range []translations.Actor{grantedActor, noGrantActor} {
		_, err := fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: badEnv, NamespaceSlug: "app",
			Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
		})
		requireServiceError(t, err, 400, translations.CodeInvalidArgument, "PutKey malformed environment")
	}
}

// crudEnvironmentLocalDeleteIntegrated proves the integrated translation-aware
// environment-local DELETE acceptance (DOM-010) built on the P2-006 storage
// semantics and P2-001 authorization: deleting a key removes its environment-
// local presence together with every value under it, advances the environment
// and namespace content revisions exactly once (DOM-011), leaves other
// environments untouched, distinguishes exact/missing values, and emits audit
// evidence.
func crudEnvironmentLocalDeleteIntegrated(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "delete@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Seed dev/app/k with en (present) and de (present), and prod/app/k with en.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k", "en", "dev-en")
	fixture.putValue(t, ctx, actor, application, "dev", "app", "k", "de", "dev-de")
	fixture.putValue(t, ctx, actor, application, "prod", "app", "k", "en", "prod-en")
	// A second key in dev/app to prove the delete is key-scoped.
	fixture.putValue(t, ctx, actor, application, "dev", "app", "other", "en", "other-en")

	beforeEnv := fixture.contentRevision(t, application.ID, "dev")
	beforeNS := fixture.namespaceContentRevision(t, application.ID, "dev", "app")
	beforeProd := fixture.contentRevision(t, application.ID, "prod")
	auditBefore := fixture.audit.count()

	// Delete dev/app/k.
	result, err := fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if result.Status != 200 || result.Replayed {
		t.Errorf("DeleteKey = %+v, want first-execution 200", result)
	}

	// Key presence is gone in dev.
	_, err = fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "k")
	requireServiceError(t, err, 404, translations.CodeTranslationKeyNotFound, "GetKey after delete")

	// Every value under the key is gone in dev (exact/missing: both en and de
	// read as missing, and no fallback substitutes prod's value).
	for _, locale := range []string{"en", "de"} {
		_, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "k", locale)
		if err != nil {
			t.Fatalf("GetValue(dev %s): %v", locale, err)
		}
		if present {
			t.Errorf("dev/%s present after delete, want missing", locale)
		}
	}

	// The deletion advanced the dev environment and namespace content
	// revisions exactly once (DOM-011).
	afterEnv := fixture.contentRevision(t, application.ID, "dev")
	afterNS := fixture.namespaceContentRevision(t, application.ID, "dev", "app")
	if afterEnv != beforeEnv+1 {
		t.Errorf("dev content revision = %d, want %d (advanced exactly once)", afterEnv, beforeEnv+1)
	}
	if afterNS != beforeNS+1 {
		t.Errorf("dev/app namespace revision = %d, want %d (advanced exactly once)", afterNS, beforeNS+1)
	}

	// Other environments and keys are untouched: prod still has its value and
	// its revision did not move; dev/app/other is intact.
	prod, present, err := fixture.service.GetValue(bg, actor, application.Slug, "prod", "app", "k", "en")
	if err != nil || !present || prod.Value != "prod-en" {
		t.Errorf("prod value = %+v present=%v err=%v, want prod-en intact", prod, present, err)
	}
	if got := fixture.contentRevision(t, application.ID, "prod"); got != beforeProd {
		t.Errorf("prod content revision = %d, want unchanged %d", got, beforeProd)
	}
	other, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "other", "en")
	if err != nil || !present || other.Value != "other-en" {
		t.Errorf("dev/app/other = %+v present=%v err=%v, want intact", other, present, err)
	}

	// Audit evidence: exactly one translation.key.deleted event carrying the
	// actor, scope, key, content revision, and idempotency key. (Round-1
	// quality-m3: the deletedValues impact pre-count was removed — it was read
	// before DeleteKey took the revision lock, so it could be stale under
	// concurrency and cost an O(namespace) read. The authoritative DOM-010
	// impact count is P7-006 scope; the lock-held content revision is the
	// accurate post-delete evidence here.)
	events := fixture.audit.snapshot()
	if len(events) != auditBefore+1 {
		t.Fatalf("audit events = %d, want %d", len(events), auditBefore+1)
	}
	event := events[len(events)-1]
	if event.Action != translations.ActionKeyDeleted {
		t.Errorf("audit action = %q, want %q", event.Action, translations.ActionKeyDeleted)
	}
	if event.ActorID != user.ID || event.ActorType != "user" {
		t.Errorf("audit actor = %q/%q, want user/%q", event.ActorType, event.ActorID, user.ID)
	}
	if event.ApplicationSlug != application.Slug || event.EnvironmentSlug != "dev" || event.NamespaceSlug != "app" || event.Key != "k" {
		t.Errorf("audit scope = %+v", event)
	}
	if _, ok := event.AuditChangeCounts["deletedValues"]; ok {
		t.Errorf("audit must not carry a stale deletedValues pre-count: %+v", event.AuditChangeCounts)
	}
	if event.ContentRevision != afterEnv {
		t.Errorf("audit content revision = %d, want %d", event.ContentRevision, afterEnv)
	}
	if event.IdempotencyKey == "" {
		t.Errorf("audit idempotency key is empty")
	}
}

// crudDeleteAuthorizationAndAudit proves the environment-local DELETE is
// authorized (DOM-010, AUTH-003) and that a replayed delete returns the
// original result without re-executing or re-emitting audit evidence
// (API-008, OPS-004).
func crudDeleteAuthorizationAndAudit(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "delauth@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	fixture.putValue(t, ctx, actor, application, "dev", "app", "k", "en", "v")

	// A user with only content.read cannot delete (write is independent).
	reader := fixture.createUser(t, "reader@example.com")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	_, err := fixture.service.DeleteKey(bg, actorFor(reader), translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "DeleteKey with read-only grant")
	// The denied delete wrote nothing and emitted no audit event.
	if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "k"); err != nil {
		t.Errorf("key must survive the denied delete: %v", err)
	}

	// Deleting a missing key is a RECORDED 404 known-failure outcome (the
	// operation ran and definitively failed), surfaced through the result —
	// the same convention the primitive and the logout handler follow — not as
	// a Go error. A retry with the same key replays it without re-executing.
	missingKey := fixture.nextKey(t, ctx)
	absentCmd := translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "absent", IdempotencyKey: missingKey,
	}
	absentFirst, err := fixture.service.DeleteKey(bg, actor, absentCmd)
	if err != nil {
		t.Fatalf("DeleteKey missing key returned a primitive error: %v", err)
	}
	if absentFirst.Status != 404 || absentFirst.Code != translations.CodeTranslationKeyNotFound || absentFirst.Replayed {
		t.Errorf("DeleteKey missing key = %+v, want first-execution 404 %s", absentFirst, translations.CodeTranslationKeyNotFound)
	}
	auditBeforeAbsentReplay := fixture.audit.count()
	absentReplay, err := fixture.service.DeleteKey(bg, actor, absentCmd)
	if err != nil {
		t.Fatalf("DeleteKey missing key replay returned a primitive error: %v", err)
	}
	if absentReplay.Status != 404 || !absentReplay.Replayed {
		t.Errorf("DeleteKey missing key replay = %+v, want replayed 404", absentReplay)
	}
	if got := fixture.audit.count(); got != auditBeforeAbsentReplay {
		t.Errorf("audit events after missing-key replay = %d, want unchanged %d", got, auditBeforeAbsentReplay)
	}

	// A successful delete replays its original result without re-emitting
	// audit evidence.
	deleteKey := fixture.nextKey(t, ctx)
	cmd := translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "k", IdempotencyKey: deleteKey,
	}
	first, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	auditAfterFirst := fixture.audit.count()
	second, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("DeleteKey replay: %v", err)
	}
	if !second.Replayed || second.Status != first.Status {
		t.Errorf("replay = %+v, want replayed status %d", second, first.Status)
	}
	if got := fixture.audit.count(); got != auditAfterFirst {
		t.Errorf("audit events after replay = %d, want unchanged %d (replay must not re-emit)", got, auditAfterFirst)
	}
	// The summary records the deletion impact count.
	summary := decodeSummary(t, first.Summary)
	if summary["resourceType"] != "translation-key" || summary["state"] != "deleted" {
		t.Errorf("delete summary = %v", summary)
	}
}

// ensure fmt is referenced (used by helpers across build tags).
var _ = fmt.Sprintf
