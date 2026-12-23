package conformance

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/secrets"
	"github.com/sempeters/i18n/internal/translations"
)

// MutationAuditSuite is the executable mapping for `make conformance
// SUITE=mutation_audit` (implementation plan P2-012, REQ OPS-004). It runs
// the real dual-backend operation-level mutation auditing: the
// internal/translations service wired through the audit package's durable
// TranslationBridge (internal/audit/translations.go) to the P1-005 early
// durable AuditAppender, against the current production migrations on every
// selected backend leg.
//
// Per the P2-012 plan text the suite proves: translation writes record actor,
// scope, revision, and change counts through the durable AuditAppender
// (durable-append evidence, at the service layer and through the canonical
// HTTP API layer); required-field and closed-set rejections fail closed and
// write nothing (required-field evidence); a rolled-back mutation emits no
// audit event and a recorded known-failure outcome emits none either
// (rollback evidence); replays never re-emit; an audit-sink failure never
// fails the already-committed mutation (best-effort emission); and no
// old/new value history is retained. It claims NO P7-003 tamper-evidence
// completion (checkpoints, compaction, key rotation remain separately owned)
// and NO old/new value history (OPS-004).
func MutationAuditSuite() Suite {
	return Suite{
		Name: "mutation_audit",
		Cases: []Case{
			{Name: "durable_append_translation_writes", Requirements: []string{"OPS-004"}, Run: mutationDurableAppendTranslationWrites},
			{Name: "durable_append_through_http_api", Requirements: []string{"OPS-004", "API-001"}, Run: mutationDurableAppendThroughHTTP},
			{Name: "durable_append_bulk_upsert_aggregate", Requirements: []string{"OPS-004", "API-004"}, Run: mutationDurableAppendBulkUpsertAggregate},
			{Name: "required_fields_fail_closed", Requirements: []string{"OPS-004"}, Run: mutationRequiredFieldsFailClosed},
			{Name: "rollback_emits_no_audit_event", Requirements: []string{"OPS-004"}, Run: mutationRollbackEmitsNoAuditEvent},
			{Name: "known_failure_records_no_audit_event", Requirements: []string{"OPS-004", "API-008"}, Run: mutationKnownFailureRecordsNoAuditEvent},
			{Name: "replay_emits_no_second_event", Requirements: []string{"OPS-004", "API-008"}, Run: mutationReplayEmitsNoSecondEvent},
			{Name: "append_failure_does_not_fail_mutation", Requirements: []string{"OPS-004"}, Run: mutationAppendFailureDoesNotFailMutation},
			{Name: "no_value_history_retained", Requirements: []string{"OPS-004"}, Run: mutationNoValueHistoryRetained},
		},
	}
}

// mutationAppendErrors captures the TranslationBridge's onError failures. The
// AuditRecorder contract has no error return, so the bridge reports mapping
// and append failures here; tests assert both their presence (failures are
// never swallowed) and their absence (clean paths never error).
type mutationAppendErrors struct {
	mu     sync.Mutex
	errors []error
}

func (e *mutationAppendErrors) record(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errors = append(e.errors, err)
}

func (e *mutationAppendErrors) snapshot() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]error(nil), e.errors...)
}

func (e *mutationAppendErrors) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.errors)
}

// mutationFixture bundles the full P2-012 stack over one leg database: the
// P1-003 identity service and user directory, the P1-006/P1-007/P1-008/P1-009
// domain stores, the P2-004 APIKeyStore with its durable HMAC key provisioned
// through the real internal/secrets store, the P2-001 authorization engine
// (unified subject grant reader, decision cache with invalidation wiring per
// ADR-0035 section 6), the P2-001 shared idempotency primitive, the
// P2-007/P2-008 internal/translations service under test, and — the P2-012
// addition — the P1-005 durable audit Appender over the secrets-backed key
// source with the audit package's TranslationBridge wired into the service's
// AuditRecorder port, exactly as the production composition root wires the
// identity bridge (cmd/server/identity.go). The P2-009
// internal/api/translationapi Handler can be mounted over the same service
// for the HTTP-layer case.
type mutationFixture struct {
	users        *identity.UserStore
	identity     *identity.Service
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	translations *domain.TranslationStore
	apiKeys      *domain.APIKeyStore
	engine       *authz.Engine
	idem         *idempotency.Service
	service      *translations.Service
	bridge       *audit.TranslationBridge
	keySource    audit.KeyMaterialSource
	appendErrors *mutationAppendErrors
	storeOptions []domain.StoreOption
}

// newMutationFixture applies the production migrations and builds the full
// P2-012 stack over the leg database with the leg's manual clock and
// deterministic ULID generator.
func newMutationFixture(t *testing.T, ctx *Context) *mutationFixture {
	t.Helper()
	migrateProduction(t, ctx)
	bg := context.Background()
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

	hasher, err := identity.NewHasher(suiteHashParams, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	identityService, err := identity.NewService(ctx.DB, ctx.Backend, hasher, p2SuiteSessionConfig,
		identity.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(identity): %v", err)
	}

	// The API-key HMAC key and the audit HMAC key are provisioned through the
	// real internal/secrets durable store, exactly as the production
	// composition root wires them.
	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend, secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewStore(secrets): %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, secrets.NameAPIKeyHash, 32); err != nil {
		t.Fatalf("provision api-key HMAC key material: %v", err)
	}
	apiKeyHMAC, err := secretStore.Load(bg, secrets.NameAPIKeyHash)
	if err != nil {
		t.Fatalf("load api-key HMAC key: %v", err)
	}
	apiKeys := domain.NewAPIKeyStore(ctx.DB, ctx.Backend, apiKeyHMAC, storeOptions...)

	engine := authz.NewEngine(
		authz.NewSubjectGrantReader(grants, apiKeys),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(ctx.Clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}

	// P2-012 durable audit stack: the per-key material source derives the
	// instance_secrets row name from the key_id (the production wiring, so a
	// future P7-003 rotation adds a new material row per key), the appender
	// runs over the leg storage handle, and the TranslationBridge adapts it to
	// the service's AuditRecorder port.
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(ctx.Storage, ctx.Backend, keySource,
		audit.WithClock(ctx.Clock.Now))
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
	appendErrors := &mutationAppendErrors{}
	bridge := audit.NewTranslationBridge(appender, func(f audit.AuditFailure) { appendErrors.record(f.Err) },
		audit.WithBridgeClock(ctx.Clock.Now))
	// P2-012 round-1 M1: emission is asynchronous (bounded queue + background
	// appender), so the fixture closes the bridge on cleanup (draining the
	// queue) and every case synchronizes through flushAudit before asserting
	// durable rows.
	t.Cleanup(bridge.Close)

	service := newMutationService(t, ctx, storeOptions, applications, languages, namespaces, environments, engine, idem, bridge)
	return &mutationFixture{
		users:        users,
		identity:     identityService,
		applications: applications,
		grants:       grants,
		languages:    languages,
		namespaces:   namespaces,
		environments: environments,
		translations: translationStore,
		apiKeys:      apiKeys,
		engine:       engine,
		idem:         idem,
		service:      service,
		bridge:       bridge,
		keySource:    keySource,
		appendErrors: appendErrors,
		storeOptions: storeOptions,
	}
}

// newMutationService builds one translations.Service over the shared fixture
// stores with the given audit recorder, so a case can rewire the audit port
// (for example to a failing bridge) without rebuilding the stack.
func newMutationService(t *testing.T, ctx *Context, storeOptions []domain.StoreOption,
	applications *domain.ApplicationStore, languages *domain.LanguageStore,
	namespaces *domain.NamespaceStore, environments *domain.EnvironmentStore,
	engine *authz.Engine, idem *idempotency.Service, recorder translations.AuditRecorder,
) *translations.Service {
	t.Helper()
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
		Audit:        recorder,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	return service
}

// serviceWithAudit returns a service over the same stores with a different
// audit recorder.
func (f *mutationFixture) serviceWithAudit(t *testing.T, ctx *Context, recorder translations.AuditRecorder) *translations.Service {
	t.Helper()
	return newMutationService(t, ctx, f.storeOptions, f.applications, f.languages, f.namespaces, f.environments, f.engine, f.idem, recorder)
}

// api builds the mounted HTTP surface for the API-layer case: the
// translationapi Handler's routes behind the reqscope Authenticator (API-key
// bearer under the loopback transport mode), with the Enforcer gates.
func (f *mutationFixture) api(t *testing.T, ctx *Context) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(f.identity, f.apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(f.engine, f.applications,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	handler, err := translationapi.NewHandler(f.service, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return authenticator.Middleware(handler.Routes())
}

// createUser registers a user through the real P1-003 directory.
func (f *mutationFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

// createApplication creates an application through the real domain store.
func (f *mutationFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Suite Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

// buildStructure adds the standard structure: locales en (default source) and
// de, namespaces app and admin, environments dev and prod.
func (f *mutationFixture) buildStructure(t *testing.T, applicationID string) {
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

// grant issues one direct user grant through the real domain store and
// invalidates the engine's decision cache (ADR-0035 section 6 wiring).
func (f *mutationFixture) grant(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
	f.engine.InvalidateAll()
}

// grantReadWrite grants application-scope content.read and content.write.
func (f *mutationFixture) grantReadWrite(t *testing.T, applicationID, userID string) {
	t.Helper()
	f.grant(t, applicationID, userID, domain.ScopeContentRead)
	f.grant(t, applicationID, userID, domain.ScopeContentWrite)
}

// createAPIKey seeds one API key through the real domain store and returns
// its ID and raw secret.
func (f *mutationFixture) createAPIKey(t *testing.T, applicationID, name string) (keyID, rawSecret string) {
	t.Helper()
	key, secret, err := f.apiKeys.Create(context.Background(), applicationID, name, "suite-seed", nil)
	if err != nil {
		t.Fatalf("create api key %s: %v", name, err)
	}
	return key.ID, secret
}

// grantAPIKey issues one direct API-key grant and invalidates the decision
// cache.
func (f *mutationFixture) grantAPIKey(t *testing.T, applicationID, keyID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.apiKeys.Grant(context.Background(), applicationID, keyID, scope); err != nil {
		t.Fatalf("grant %q to key %s: %v", scope, keyID, err)
	}
	f.engine.InvalidateAll()
}

// nextKey returns a fresh deterministic idempotency key.
func (f *mutationFixture) nextKey(t *testing.T, ctx *Context) string {
	t.Helper()
	return ctx.NextULID().String()
}

// contentRevision reads the environment content revision through the real
// domain store.
func (f *mutationFixture) contentRevision(t *testing.T, applicationID, environmentSlug string) int64 {
	t.Helper()
	revision, err := f.translations.EnvironmentContentRevision(context.Background(), applicationID, environmentSlug)
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(%q): %v", environmentSlug, err)
	}
	return revision
}

// auditCount returns the number of durable audit events.
func (f *mutationFixture) auditCount(t *testing.T, ctx *Context) int {
	t.Helper()
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM audit_events").Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	return count
}

// flushAudit blocks until the bridge's background appender has processed
// every accepted event (P2-012 round-1 M1: emission is asynchronous, so
// durable-row and failure-count assertions must synchronize through Flush
// first — otherwise they race the background appender).
func (f *mutationFixture) flushAudit(t *testing.T) {
	t.Helper()
	flushCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.bridge.Flush(flushCtx); err != nil {
		t.Fatalf("audit bridge Flush: %v", err)
	}
}

// readEvent reads back one durable audit event by sequence.
func (f *mutationFixture) readEvent(t *testing.T, ctx *Context, sequence int64) audit.StoredEvent {
	t.Helper()
	stored, err := audit.ReadEvent(context.Background(), ctx.Storage, ctx.Backend, sequence)
	if err != nil {
		t.Fatalf("ReadEvent(%d): %v", sequence, err)
	}
	return stored
}

// idempotencyState returns the state and original status of the single
// idempotency record, and the record count.
func (f *mutationFixture) idempotencyRecords(t *testing.T, ctx *Context) (count int, states []string) {
	t.Helper()
	rows, err := ctx.DB.QueryContext(context.Background(), "SELECT state FROM idempotency_records ORDER BY idempotency_key")
	if err != nil {
		t.Fatalf("read idempotency_records: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			t.Fatalf("scan idempotency state: %v", err)
		}
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate idempotency_records: %v", err)
	}
	return len(states), states
}

// requireChangeCounts asserts the durable event's change_counts map is
// EXACTLY the wanted set — no missing entry, no extra entry. The exactness is
// the no-value-content evidence: the map carries identifiers and bounded
// counts only, so any leaked value byte or unexpected field fails here.
func requireChangeCounts(t *testing.T, stored audit.StoredEvent, want map[string]string) {
	t.Helper()
	if len(stored.ChangeCounts) != len(want) {
		t.Errorf("event %d change_counts = %v, want exactly %v", stored.Sequence, stored.ChangeCounts, want)
		return
	}
	for key, wantValue := range want {
		if got := stored.ChangeCounts[key]; got != wantValue {
			t.Errorf("event %d change_counts[%q] = %q, want %q", stored.Sequence, key, got, wantValue)
		}
	}
}

// requireMutationStatus asserts a service mutation returned the wanted status
// with no error.
func requireMutationStatus(t *testing.T, result translations.MutationResult, err error, want int) {
	t.Helper()
	if err != nil {
		t.Fatalf("mutation returned error: %v", err)
	}
	if result.Status != want {
		t.Fatalf("mutation status = %d, want %d", result.Status, want)
	}
}

// ---- cases ----

// mutationDurableAppendTranslationWrites proves the durable-append evidence
// at the service layer: a full key/value lifecycle (PutKey, two PutValue
// writes, DeleteValue, DeleteKey) appends exactly one hash-chained durable
// event per committed mutation, each carrying the actor, the application
// scope, the full resource identity, the environment content revision the
// mutation advanced to, the triggering idempotency key, and the operation's
// change counts — and the chain verifies end to end under the durable
// per-key material.
func mutationDurableAppendTranslationWrites(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	putKeyID := fixture.nextKey(t, ctx)
	result, err := fixture.service.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "home.title", IdempotencyKey: putKeyID,
	})
	requireMutationStatus(t, result, err, 200)
	if !result.Created {
		t.Fatal("PutKey did not report created")
	}
	revAfterKey := fixture.contentRevision(t, application.ID, "dev")

	putENID := fixture.nextKey(t, ctx)
	result, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "home.title", Locale: "en", Value: "Hello", IdempotencyKey: putENID,
	})
	requireMutationStatus(t, result, err, 200)
	revAfterEN := fixture.contentRevision(t, application.ID, "dev")

	putDEID := fixture.nextKey(t, ctx)
	result, err = fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "home.title", Locale: "de", Value: "Hallo", IdempotencyKey: putDEID,
	})
	requireMutationStatus(t, result, err, 200)
	revAfterDE := fixture.contentRevision(t, application.ID, "dev")

	deleteValueID := fixture.nextKey(t, ctx)
	result, err = fixture.service.DeleteValue(bg, actor, translations.DeleteValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "home.title", Locale: "de", IdempotencyKey: deleteValueID,
	})
	requireMutationStatus(t, result, err, 200)
	if !result.Removed {
		t.Fatal("DeleteValue did not report removed")
	}
	revAfterDeleteValue := fixture.contentRevision(t, application.ID, "dev")

	deleteKeyID := fixture.nextKey(t, ctx)
	result, err = fixture.service.DeleteKey(bg, actor, translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "home.title", IdempotencyKey: deleteKeyID,
	})
	requireMutationStatus(t, result, err, 200)
	revAfterDeleteKey := fixture.contentRevision(t, application.ID, "dev")

	// Exactly one durable event per committed mutation, in commit order.
	// Flush first: emission is asynchronous (round-1 M1), so the background
	// appender must drain before durable rows are asserted.
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 5 {
		t.Fatalf("audit_events = %d, want 5 (one per committed mutation)", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Fatalf("bridge reported %d append errors on the clean path: %v", got, fixture.appendErrors.snapshot())
	}
	// Round-1 M2 visibility: the bridge counters account for every emission —
	// five appended, zero dropped, zero failed.
	if got := fixture.bridge.Appended(); got != 5 {
		t.Errorf("bridge Appended() = %d, want 5", got)
	}
	if got := fixture.bridge.Drops(); got != 0 {
		t.Errorf("bridge Drops() = %d, want 0", got)
	}
	if got := fixture.bridge.Failures(); got != 0 {
		t.Errorf("bridge Failures() = %d, want 0", got)
	}

	keyIdentity := map[string]string{"environment": "dev", "namespace": "app", "key": "home.title"}

	first := fixture.readEvent(t, ctx, 1)
	if first.Action != string(translations.ActionKeyCreated) {
		t.Errorf("event 1 action = %q, want %q", first.Action, translations.ActionKeyCreated)
	}
	if first.ActorType != audit.ActorTypeUser || first.ActorID != user.ID {
		t.Errorf("event 1 actor = %s/%s, want user/%s", first.ActorType, first.ActorID, user.ID)
	}
	if first.ScopeType != audit.ScopeTypeApplication || first.ScopeID != application.Slug {
		t.Errorf("event 1 scope = %s/%s, want application/%s", first.ScopeType, first.ScopeID, application.Slug)
	}
	if first.ContentRevision == nil || *first.ContentRevision != revAfterKey {
		t.Errorf("event 1 content revision = %v, want %d", first.ContentRevision, revAfterKey)
	}
	if first.IdempotencyKey != putKeyID {
		t.Errorf("event 1 idempotency key = %q, want %q", first.IdempotencyKey, putKeyID)
	}
	requireChangeCounts(t, first, map[string]string{
		"environment": keyIdentity["environment"], "namespace": keyIdentity["namespace"],
		"key": keyIdentity["key"], "created": "1",
	})

	second := fixture.readEvent(t, ctx, 2)
	if second.Action != string(translations.ActionValueWritten) {
		t.Errorf("event 2 action = %q, want %q", second.Action, translations.ActionValueWritten)
	}
	if second.ContentRevision == nil || *second.ContentRevision != revAfterEN {
		t.Errorf("event 2 content revision = %v, want %d", second.ContentRevision, revAfterEN)
	}
	if second.IdempotencyKey != putENID {
		t.Errorf("event 2 idempotency key = %q, want %q", second.IdempotencyKey, putENID)
	}
	requireChangeCounts(t, second, map[string]string{
		"environment": "dev", "namespace": "app", "key": "home.title",
		"locale": "en", "version": "1",
	})

	third := fixture.readEvent(t, ctx, 3)
	if third.Action != string(translations.ActionValueWritten) {
		t.Errorf("event 3 action = %q, want %q", third.Action, translations.ActionValueWritten)
	}
	if third.ContentRevision == nil || *third.ContentRevision != revAfterDE {
		t.Errorf("event 3 content revision = %v, want %d", third.ContentRevision, revAfterDE)
	}
	requireChangeCounts(t, third, map[string]string{
		"environment": "dev", "namespace": "app", "key": "home.title",
		"locale": "de", "version": "1",
	})

	fourth := fixture.readEvent(t, ctx, 4)
	if fourth.Action != string(translations.ActionValueDeleted) {
		t.Errorf("event 4 action = %q, want %q", fourth.Action, translations.ActionValueDeleted)
	}
	if fourth.ContentRevision == nil || *fourth.ContentRevision != revAfterDeleteValue {
		t.Errorf("event 4 content revision = %v, want %d", fourth.ContentRevision, revAfterDeleteValue)
	}
	if fourth.IdempotencyKey != deleteValueID {
		t.Errorf("event 4 idempotency key = %q, want %q", fourth.IdempotencyKey, deleteValueID)
	}
	requireChangeCounts(t, fourth, map[string]string{
		"environment": "dev", "namespace": "app", "key": "home.title",
		"locale": "de", "deleted": "1",
	})

	fifth := fixture.readEvent(t, ctx, 5)
	if fifth.Action != string(translations.ActionKeyDeleted) {
		t.Errorf("event 5 action = %q, want %q", fifth.Action, translations.ActionKeyDeleted)
	}
	if fifth.ContentRevision == nil || *fifth.ContentRevision != revAfterDeleteKey {
		t.Errorf("event 5 content revision = %v, want %d", fifth.ContentRevision, revAfterDeleteKey)
	}
	if fifth.IdempotencyKey != deleteKeyID {
		t.Errorf("event 5 idempotency key = %q, want %q", fifth.IdempotencyKey, deleteKeyID)
	}
	// A key-level event carries no locale and no value counts.
	requireChangeCounts(t, fifth, map[string]string{
		"environment": "dev", "namespace": "app", "key": "home.title",
	})

	// The whole chain verifies under the durable per-key material.
	verified, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.EventsVerified != 5 || verified.HeadSequence != 5 {
		t.Errorf("Verify = %+v, want 5 events", verified)
	}
}

// mutationDurableAppendThroughHTTP proves the API-layer integration: a
// canonical PUT value request through the P2-009 translationapi Handler
// (behind the reqscope gates, authenticated by an application API key)
// appends one durable event whose actor is the API key, whose scope is the
// application, and whose idempotency key is the request's Idempotency-Key
// header.
func mutationDurableAppendThroughHTTP(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	keyID, secret := fixture.createAPIKey(t, application.ID, "ci")
	fixture.grantAPIKey(t, application.ID, keyID, domain.ScopeContentRead)
	fixture.grantAPIKey(t, application.ID, keyID, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx)

	idemKey := fixture.nextKey(t, ctx)
	recorder := putValue(t, handler, secret, application.Slug, "dev", "app", "http.key", "en",
		valueBodyJSON(t, "Hello HTTP", nil), idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT value status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Fatalf("audit_events = %d, want 1", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Fatalf("bridge reported %d append errors: %v", got, fixture.appendErrors.snapshot())
	}
	stored := fixture.readEvent(t, ctx, 1)
	if stored.Action != string(translations.ActionValueWritten) {
		t.Errorf("action = %q, want %q", stored.Action, translations.ActionValueWritten)
	}
	if stored.ActorType != audit.ActorTypeAPIKey || stored.ActorID != keyID {
		t.Errorf("actor = %s/%s, want api-key/%s", stored.ActorType, stored.ActorID, keyID)
	}
	if stored.ScopeType != audit.ScopeTypeApplication || stored.ScopeID != application.Slug {
		t.Errorf("scope = %s/%s, want application/%s", stored.ScopeType, stored.ScopeID, application.Slug)
	}
	if stored.IdempotencyKey != idemKey {
		t.Errorf("idempotency key = %q, want the request header %q", stored.IdempotencyKey, idemKey)
	}
	revision := fixture.contentRevision(t, application.ID, "dev")
	if stored.ContentRevision == nil || *stored.ContentRevision != revision {
		t.Errorf("content revision = %v, want %d", stored.ContentRevision, revision)
	}
	requireChangeCounts(t, stored, map[string]string{
		"environment": "dev", "namespace": "app", "key": "http.key",
		"locale": "en", "version": "1",
	})
	if _, err := audit.Verify(context.Background(), ctx.Storage, ctx.Backend, fixture.keySource); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// mutationDurableAppendBulkUpsertAggregate proves the P3-005 B2 bridge fix
// end to end through the REAL TranslationBridge (round-2 F1: the bulk_upsert
// suite's audit_event_aggregate_counts case uses a recordingAudit mock and
// never touches internal/audit/translations.go — this case wires the durable
// bridge and asserts the hash-chained audit row). A bulk upsert batch
// appends exactly one durable event whose action is
// translation.bulk.upserted, whose identity is environment-only (no
// namespace/key/locale entries — aggregate events span many scopes by
// design), and whose change_counts carry the bounded aggregate deltas.
func mutationDurableAppendBulkUpsertAggregate(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "bulkwriter@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Build the canonical JSON body the HTTP layer would compute the payload
	// hash from — the service-level call carries the pre-computed
	// idempotency.Body, exactly as the HTTP handler produces it.
	bodyDoc := map[string]any{
		"schemaVersion":             1,
		"kind":                      "upsert",
		"target":                    map[string]any{"application": application.Slug, "environment": "dev"},
		"expectedStructureRevision": "0",
		"items": []any{
			map[string]any{
				"namespace":     "app",
				"key":           "bulk.a",
				"values":        map[string]any{"en": "A", "de": "A-de"},
				"baseRevisions": map[string]any{"en": "0", "de": "0"},
			},
			map[string]any{
				"namespace":     "admin",
				"key":           "bulk.b",
				"values":        map[string]any{"en": "B"},
				"baseRevisions": map[string]any{"en": "0"},
			},
		},
	}
	rawBody, err := canonical.Marshal(bodyDoc)
	if err != nil {
		t.Fatalf("marshal bulk body: %v", err)
	}
	payloadHash, err := idempotency.HashCanonicalJSONBody(rawBody)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody: %v", err)
	}

	zero := int64(0)
	idemKey := fixture.nextKey(t, ctx)
	result, err := fixture.service.BulkUpsert(bg, actor, translations.BulkUpsertCommand{
		ApplicationSlug: application.Slug,
		EnvironmentSlug: "dev",
		Items: []domain.BulkUpsertItem{
			{NamespaceSlug: "app", Key: "bulk.a", Locale: "en", Value: "A", BaseVersion: &zero},
			{NamespaceSlug: "app", Key: "bulk.a", Locale: "de", Value: "A-de", BaseVersion: &zero},
			{NamespaceSlug: "admin", Key: "bulk.b", Locale: "en", Value: "B", BaseVersion: &zero},
		},
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: payloadHash,
		},
		IdempotencyKey: idemKey,
	})
	if err != nil {
		t.Fatalf("BulkUpsert: %v", err)
	}
	if result.Status != 200 {
		t.Fatalf("BulkUpsert status = %d, want 200 (summary %s)", result.Status, result.Summary)
	}
	if result.Result.KeysCreated != 2 || result.Result.ValuesCreated != 3 {
		t.Fatalf("BulkUpsert result = %+v, want KeysCreated=2 ValuesCreated=3", result.Result)
	}
	revision := fixture.contentRevision(t, application.ID, "dev")

	// Flush: emission is asynchronous (round-1 M1), so the background
	// appender must drain before durable rows are asserted.
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Fatalf("audit_events = %d, want 1 (one aggregate event per batch)", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Fatalf("bridge reported %d append errors on the clean bulk path: %v", got, fixture.appendErrors.snapshot())
	}
	// Round-1 M2 visibility: the bridge counters account for the emission.
	if got := fixture.bridge.Appended(); got != 1 {
		t.Errorf("bridge Appended() = %d, want 1", got)
	}
	if got := fixture.bridge.Failures(); got != 0 {
		t.Errorf("bridge Failures() = %d, want 0 (the B2 fix must accept aggregate events)", got)
	}

	stored := fixture.readEvent(t, ctx, 1)
	if stored.Action != string(translations.ActionBulkUpserted) {
		t.Errorf("action = %q, want %q", stored.Action, translations.ActionBulkUpserted)
	}
	if stored.ActorType != audit.ActorTypeUser || stored.ActorID != user.ID {
		t.Errorf("actor = %s/%s, want user/%s", stored.ActorType, stored.ActorID, user.ID)
	}
	if stored.ScopeType != audit.ScopeTypeApplication || stored.ScopeID != application.Slug {
		t.Errorf("scope = %s/%s, want application/%s", stored.ScopeType, stored.ScopeID, application.Slug)
	}
	if stored.IdempotencyKey != idemKey {
		t.Errorf("idempotency key = %q, want %q", stored.IdempotencyKey, idemKey)
	}
	if stored.ContentRevision == nil || *stored.ContentRevision != revision {
		t.Errorf("content revision = %v, want %d", stored.ContentRevision, revision)
	}
	// Aggregate identity: environment only — NO namespace/key/locale entries
	// (those are empty by design for aggregate events, ADR-0042 §2). The
	// bounded aggregate counts are the truthful identity.
	requireChangeCounts(t, stored, map[string]string{
		"environment":     "dev",
		"createdKeys":     "2",
		"createdValues":   "3",
		"modifiedValues":  "0",
		"deletedValues":   "0",
		"unchangedValues": "0",
	})

	// The whole chain verifies under the durable per-key material.
	verified, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.EventsVerified != 1 || verified.HeadSequence != 1 {
		t.Errorf("Verify = %+v, want 1 event", verified)
	}
}

// mutationRequiredFieldsFailClosed proves the required-field evidence: every
// contract event that lacks a required field or falls outside the closed
// actor/action sets is rejected before any write — reported through the
// bridge's error path, never stringified into the durable chain — and the
// positive control proves the rejections have teeth.
func mutationRequiredFieldsFailClosed(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()

	valid := func() translations.AuditEvent {
		return translations.AuditEvent{
			Action:            translations.ActionKeyCreated,
			ActorType:         audit.ActorTypeUser,
			ActorID:           "user-1",
			ApplicationSlug:   "acme",
			EnvironmentSlug:   "dev",
			NamespaceSlug:     "app",
			Key:               "home.title",
			ContentRevision:   3,
			AuditChangeCounts: map[string]string{"created": "1"},
			IdempotencyKey:    fixture.nextKey(t, ctx),
		}
	}

	rejections := []struct {
		name        string
		mutate      func(*translations.AuditEvent)
		wantErrorIs error
		wantMessage string
	}{
		{name: "missing actor type", mutate: func(e *translations.AuditEvent) { e.ActorType = "" }, wantMessage: "unknown translation audit actor type"},
		{name: "unknown actor type", mutate: func(e *translations.AuditEvent) { e.ActorType = "service-account" }, wantMessage: "unknown translation audit actor type"},
		{name: "missing actor id", mutate: func(e *translations.AuditEvent) { e.ActorID = "" }, wantErrorIs: audit.ErrInvalidEvent},
		{name: "missing action", mutate: func(e *translations.AuditEvent) { e.Action = "" }, wantMessage: "unknown translation audit action"},
		{name: "unknown action", mutate: func(e *translations.AuditEvent) { e.Action = translations.AuditAction("translation.key.evil") }, wantMessage: "unknown translation audit action"},
		{name: "missing application slug", mutate: func(e *translations.AuditEvent) { e.ApplicationSlug = "" }, wantMessage: "lacks required application slug"},
		{name: "missing environment slug", mutate: func(e *translations.AuditEvent) { e.EnvironmentSlug = "" }, wantMessage: "lacks required environment slug"},
		{name: "missing namespace slug", mutate: func(e *translations.AuditEvent) { e.NamespaceSlug = "" }, wantMessage: "lacks required namespace slug"},
		{name: "missing key", mutate: func(e *translations.AuditEvent) { e.Key = "" }, wantMessage: "lacks required key"},
		{name: "zero content revision", mutate: func(e *translations.AuditEvent) { e.ContentRevision = 0 }, wantMessage: "non-positive content revision"},
		{name: "negative content revision", mutate: func(e *translations.AuditEvent) { e.ContentRevision = -1 }, wantMessage: "non-positive content revision"},
		{name: "key-level event with locale", mutate: func(e *translations.AuditEvent) { e.Locale = "en" }, wantMessage: "carries a locale"},
		{name: "value-level event without locale", mutate: func(e *translations.AuditEvent) {
			e.Action = translations.ActionValueWritten
			e.Locale = ""
		}, wantMessage: "lacks a locale"},
		{name: "over-long change count value", mutate: func(e *translations.AuditEvent) {
			e.AuditChangeCounts = map[string]string{"blob": strings.Repeat("x", 300)}
		}, wantErrorIs: audit.ErrInvalidEvent},
		{name: "over-long key identity", mutate: func(e *translations.AuditEvent) {
			e.Key = strings.Repeat("k", 300)
		}, wantErrorIs: audit.ErrInvalidEvent},
	}
	for _, rejection := range rejections {
		event := valid()
		rejection.mutate(&event)
		before := fixture.appendErrors.count()
		fixture.bridge.RecordAudit(bg, event)
		// Mapping rejections report synchronously; appender-level rejections
		// (required fields, field caps) report from the background appender —
		// Flush makes both deterministic (round-1 M1).
		fixture.flushAudit(t)
		if got := fixture.appendErrors.count(); got != before+1 {
			t.Errorf("%s: onError count = %d, want %d (rejection must be reported)", rejection.name, got, before+1)
			continue
		}
		reported := fixture.appendErrors.snapshot()[before]
		if rejection.wantErrorIs != nil && !errors.Is(reported, rejection.wantErrorIs) {
			t.Errorf("%s: error = %v, want errors.Is(_, %v)", rejection.name, reported, rejection.wantErrorIs)
		}
		if rejection.wantMessage != "" && !strings.Contains(reported.Error(), rejection.wantMessage) {
			t.Errorf("%s: error = %q, want it to contain %q", rejection.name, reported, rejection.wantMessage)
		}
		if got := fixture.auditCount(t, ctx); got != 0 {
			t.Errorf("%s: audit_events = %d, want 0 (rejection wrote nothing)", rejection.name, got)
		}
	}

	// Positive control: a well-formed event appends, so the rejections above
	// are proven to have teeth.
	fixture.bridge.RecordAudit(bg, valid())
	fixture.flushAudit(t)
	if got := fixture.appendErrors.count(); got != len(rejections) {
		t.Errorf("onError count = %d, want %d (no new error on the valid event)", got, len(rejections))
	}
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Errorf("audit_events = %d, want 1 (valid event appended)", got)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// mutationRollbackEmitsNoAuditEvent proves the rollback evidence: when the
// domain mutation fails inside the idempotency DoTx handler (here by fault
// injection — the value table is dropped on the fresh case database, so the
// store's value read raises an infrastructure error), the transaction rolls
// back, NO audit event is emitted (the recorder is only reached after a
// committed first execution), no content row persists, and the idempotency
// record is marked recovery_required rather than completed.
func mutationRollbackEmitsNoAuditEvent(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// Fault injection on the fresh isolated case database.
	if _, err := ctx.DB.ExecContext(bg, "DROP TABLE translation_values"); err != nil {
		t.Fatalf("drop translation_values: %v", err)
	}

	_, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "rollback.key", Locale: "en", Value: "never persisted", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	if err == nil {
		t.Fatal("PutValue succeeded against a dropped table; want an infrastructure failure")
	}
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) {
		t.Fatalf("error type = %T, want *translations.Error", err)
	}
	if serviceErr.Status != 503 || serviceErr.Code != "idempotency_recovery_required" {
		t.Errorf("error = HTTP %d %s, want 503 idempotency_recovery_required (rolled-back execution)", serviceErr.Status, serviceErr.Code)
	}

	// No audit event: the recorder is never reached for a rolled-back mutation.
	// Flush first so the zero-row assertion is not vacuous (round-1 M1: the
	// background appender drains before we assert nothing was enqueued).
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 0 {
		t.Errorf("audit_events = %d, want 0 (rolled-back mutation emits nothing)", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Errorf("bridge reported %d errors, want 0 (the recorder was never called)", got)
	}
	// No content row persists: the key presence insert never ran and the
	// value write rolled back (translation_values itself was dropped by the
	// fault injection, so only translation_keys is assertable).
	var keyRows int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM translation_keys").Scan(&keyRows); err != nil {
		t.Fatalf("count translation_keys: %v", err)
	}
	if keyRows != 0 {
		t.Errorf("translation_keys holds %d rows after the rolled-back mutation, want 0", keyRows)
	}
	// The idempotency record was marked recovery_required, not completed: the
	// content transaction rolled back and the outcome is uncertain.
	count, states := fixture.idempotencyRecords(t, ctx)
	if count != 1 || states[0] != "recovery_required" {
		t.Errorf("idempotency_records = %d %v, want exactly one recovery_required record", count, states)
	}
}

// mutationKnownFailureRecordsNoAuditEvent proves that a recorded known-failure
// outcome (deleting a missing key: a committed 404 idempotency record with no
// content write) emits no audit event, and that its replay re-emits nothing
// either.
func mutationKnownFailureRecordsNoAuditEvent(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	idemKey := fixture.nextKey(t, ctx)
	cmd := translations.DeleteKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "missing.key", IdempotencyKey: idemKey,
	}
	result, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("DeleteKey returned error: %v (a recorded known-failure carries a nil error)", err)
	}
	if result.Status != 404 {
		t.Fatalf("DeleteKey status = %d, want the recorded 404", result.Status)
	}
	if result.Replayed {
		t.Fatal("first execution reported Replayed")
	}
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 0 {
		t.Errorf("audit_events = %d, want 0 (a known-failure outcome records nothing)", got)
	}
	// The recorded outcome committed and is replayable.
	count, states := fixture.idempotencyRecords(t, ctx)
	if count != 1 || states[0] != "completed" {
		t.Errorf("idempotency_records = %d %v, want exactly one completed record", count, states)
	}

	// The replay returns the recorded 404 without re-executing and still
	// emits nothing.
	replay, err := fixture.service.DeleteKey(bg, actor, cmd)
	if err != nil {
		t.Fatalf("replay returned error: %v", err)
	}
	if replay.Status != 404 || !replay.Replayed {
		t.Errorf("replay = status %d replayed %t, want 404 replayed", replay.Status, replay.Replayed)
	}
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 0 {
		t.Errorf("audit_events after replay = %d, want 0", got)
	}
}

// mutationReplayEmitsNoSecondEvent proves that an API-008 replay never
// re-emits: the first execution appends exactly one durable event, an
// own-commit retry replays without a second event, and a same-key
// different-payload retry is rejected with 409 payload mismatch and also
// emits nothing.
func mutationReplayEmitsNoSecondEvent(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	idemKey := fixture.nextKey(t, ctx)
	cmd := translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "replay.key", IdempotencyKey: idemKey,
	}
	first, err := fixture.service.PutKey(bg, actor, cmd)
	requireMutationStatus(t, first, err, 200)
	if first.Replayed {
		t.Fatal("first execution reported Replayed")
	}
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Fatalf("audit_events = %d, want 1 after the first execution", got)
	}

	second, err := fixture.service.PutKey(bg, actor, cmd)
	requireMutationStatus(t, second, err, 200)
	if !second.Replayed {
		t.Error("own-commit retry did not replay")
	}
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Errorf("audit_events after replay = %d, want 1 (replays never re-emit)", got)
	}

	// Same key, different payload: 409 payload mismatch, no event.
	mismatched := cmd
	mismatched.Key = "other.key"
	_, err = fixture.service.PutKey(bg, actor, mismatched)
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
		t.Errorf("payload-mismatch error = %v, want 409 idempotency_payload_mismatch", err)
	}
	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 1 {
		t.Errorf("audit_events after payload mismatch = %d, want 1", got)
	}

	// The single durable event is the first execution's, with its identity.
	stored := fixture.readEvent(t, ctx, 1)
	if stored.Action != string(translations.ActionKeyCreated) {
		t.Errorf("action = %q, want %q", stored.Action, translations.ActionKeyCreated)
	}
	if stored.IdempotencyKey != idemKey {
		t.Errorf("idempotency key = %q, want %q", stored.IdempotencyKey, idemKey)
	}
	requireChangeCounts(t, stored, map[string]string{
		"environment": "dev", "namespace": "app", "key": "replay.key", "created": "1",
	})
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// mutationAppendFailureDoesNotFailMutation proves the best-effort emission
// contract: when the durable append itself fails (here an injected key-source
// failure inside the appender), the already-committed mutation still succeeds
// and commits, the failure is reported through the bridge's error path rather
// than swallowed, and nothing partial is written to the chain.
func mutationAppendFailureDoesNotFailMutation(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	// A bridge whose appender cannot provide key material: every append
	// fails. The mutation must not feel it.
	failingAppender, err := audit.NewAppender(ctx.Storage, ctx.Backend,
		audit.KeyMaterialSourceFunc(func(_ context.Context, _ string) ([]byte, error) {
			return nil, errors.New("injected key source failure")
		}),
		audit.WithClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	appendErrors := &mutationAppendErrors{}
	failingBridge := audit.NewTranslationBridge(failingAppender, func(f audit.AuditFailure) { appendErrors.record(f.Err) },
		audit.WithBridgeClock(ctx.Clock.Now))
	defer failingBridge.Close()
	failingService := fixture.serviceWithAudit(t, ctx, failingBridge)

	result, err := failingService.PutKey(bg, actor, translations.PutKeyCommand{
		ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "unaudited.key", IdempotencyKey: fixture.nextKey(t, ctx),
	})
	requireMutationStatus(t, result, err, 200)

	// The mutation committed despite the audit sink failure.
	if _, err := failingService.GetKey(bg, actor, application.Slug, "dev", "app", "unaudited.key"); err != nil {
		t.Errorf("GetKey after the mutation: %v (the mutation must have committed)", err)
	}
	// The append failure was reported, not swallowed. Flush first: the
	// background appender reports the failure asynchronously (round-1 M1).
	flushCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := failingBridge.Flush(flushCtx); err != nil {
		t.Fatalf("failing bridge Flush: %v", err)
	}
	if got := appendErrors.count(); got != 1 {
		t.Errorf("onError count = %d, want 1 (the append failure must be reported)", got)
	}
	// Nothing partial reached the chain.
	if got := fixture.auditCount(t, ctx); got != 0 {
		t.Errorf("audit_events = %d, want 0 (the failed append wrote nothing)", got)
	}
}

// mutationNoValueHistoryRetained proves OPS-004's no-old/new-value-history
// rule end to end: writing and then overwriting a value appends events that
// carry identifiers and bounded counts only — neither the old nor the new
// value bytes appear in any durable event field or in the raw stored
// change_counts column.
func mutationNoValueHistoryRetained(t *testing.T, ctx *Context) {
	fixture := newMutationFixture(t, ctx)
	bg := context.Background()
	user := fixture.createUser(t, "writer@example.com")
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)

	oldValue := "s3cr3t-old-value-±†"
	newValue := "s3cr3t-new-value-‡‡"
	for _, value := range []string{oldValue, newValue} {
		result, err := fixture.service.PutValue(bg, actor, translations.PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: "secret.key", Locale: "en", Value: value, IdempotencyKey: fixture.nextKey(t, ctx),
		})
		requireMutationStatus(t, result, err, 200)
	}

	fixture.flushAudit(t)
	if got := fixture.auditCount(t, ctx); got != 2 {
		t.Fatalf("audit_events = %d, want 2", got)
	}
	for sequence := int64(1); sequence <= 2; sequence++ {
		stored := fixture.readEvent(t, ctx, sequence)
		fields := map[string]string{
			"action":         stored.Action,
			"actorType":      stored.ActorType,
			"actorId":        stored.ActorID,
			"scopeType":      stored.ScopeType,
			"scopeId":        stored.ScopeID,
			"idempotencyKey": stored.IdempotencyKey,
			"requestId":      stored.RequestID,
			"correlationId":  stored.CorrelationID,
		}
		for name, value := range stored.ChangeCounts {
			fields["changeCounts["+name+"]"] = value
		}
		for name, field := range fields {
			for _, leaked := range []string{oldValue, newValue} {
				if strings.Contains(field, leaked) {
					t.Errorf("event %d field %s contains value bytes %q: %q", sequence, name, leaked, field)
				}
			}
		}
		// The raw stored change_counts column likewise carries no value bytes.
		var raw string
		if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
			"SELECT change_counts FROM audit_events WHERE sequence = ?"), sequence).Scan(&raw); err != nil {
			t.Fatalf("read raw change_counts for event %d: %v", sequence, err)
		}
		for _, leaked := range []string{oldValue, newValue} {
			if strings.Contains(raw, leaked) {
				t.Errorf("event %d raw change_counts contains value bytes %q: %s", sequence, leaked, raw)
			}
		}
	}

	// The events carry exactly the identifiers and the per-value version
	// counts — the change summary, never the content.
	first := fixture.readEvent(t, ctx, 1)
	requireChangeCounts(t, first, map[string]string{
		"environment": "dev", "namespace": "app", "key": "secret.key",
		"locale": "en", "version": "1",
	})
	second := fixture.readEvent(t, ctx, 2)
	requireChangeCounts(t, second, map[string]string{
		"environment": "dev", "namespace": "app", "key": "secret.key",
		"locale": "en", "version": "2",
	})
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
