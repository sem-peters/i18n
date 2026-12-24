package conformance

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/translations"
)

// This file bundles the shared P4-006 fixture the atomic_copy and
// copy_outbox_integration conformance suites run against: the real P2 stack
// (through newCRUDFixture, which applies the current production migrations)
// plus the P4-006 wiring — the internal/receipts service, the P4-005 generic
// outbox appender/reader pair, and a translations.Service constructed with
// the in-transaction authorization factory (Config.EngineOn), the outbox
// appender, and the leg's manual clock — the same options the production
// composition root wires (cmd/server/api.go, ADR-0055).

// p4_006Hooks carries the deterministic test instrumentation the P4-006
// service exposes (recorded in ADR-0055 §15): the before-tx hook fires after
// the copy apply's pre-execution authorization and phase-A/B planning and
// before the idempotency DoTx (a case commits a revocation, reorder, or
// concurrent edit inside that window — barrier-synchronized, no wall-clock),
// the after-snapshot-read hook fires after the apply's phase-B snapshot read
// transaction commits and before the O(K×L) computation (a case commits a
// concurrent edit inside the compute window — the G-1 soundness proving
// case), and the after-writes hook fires inside the apply transaction after
// the staged mirror writes and before the outbox append (mid-apply failure
// injection). Nil disables each.
type p4_006Hooks struct {
	beforeTx          func(ctx context.Context)
	afterSnapshotRead func(ctx context.Context)
	afterWrites       func(ctx context.Context) error
}

// p4_006Fixture bundles the full P4-006 stack over one leg database.
type p4_006Fixture struct {
	crud       *crudFixture
	receipts   *receipts.Service
	outbox     *outbox.Appender
	outboxRead *outbox.Reader
	service    *translations.Service
}

// newP4_006Fixture applies the production migrations (through newCRUDFixture)
// and builds the P4-006 stack over the leg database with the leg's manual
// clock and deterministic ULID generator.
func newP4_006Fixture(t *testing.T, ctx *Context, hooks p4_006Hooks) *p4_006Fixture {
	t.Helper()
	crud := newCRUDFixture(t, ctx)
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(crud.newID),
	}
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	outboxAppender, err := outbox.NewAppender(ctx.DB, ctx.Backend, outbox.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewAppender(outbox): %v", err)
	}
	outboxReader, err := outbox.NewReader(ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("NewReader(outbox): %v", err)
	}
	// The tx-bound authorization factory (coordinator pin 5, ADR-0055): a
	// cache-less engine per call whose every input read runs through the
	// given handle — the same shape cmd/server wires (SubjectGrantReader over
	// tx-bound stores + the tx-bound marker reader). The fixed 32-byte HMAC
	// key stands in for the production secrets-store-provisioned key; no
	// API-key subject is used by these suites, so the key material never
	// verifies a credential here.
	hmacKey := []byte("0123456789abcdef0123456789abcdef")
	engineOn := func(db domain.DBTX) *authz.Engine {
		lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := crud.users.ByIDTx(ctx, db, id)
			if err != nil {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(db, ctx.Backend, lookup, storeOptions...),
				domain.NewAPIKeyStore(db, ctx.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: crud.users, DB: db},
			authz.WithClock(ctx.Clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: crud.applications,
		Languages:    crud.languages,
		Namespaces:   crud.namespaces,
		Environments: crud.environments,
		Engine:       crud.engine,
		Idempotency:  crud.idem,
		Receipts:     receiptService,
		Audit:        crud.audit,
		EngineOn:     engineOn,
		Outbox:       outboxAppender,
		Clock:        ctx.Clock.Now,

		CopyApplyBeforeTxHook:          hooks.beforeTx,
		CopyApplyAfterSnapshotReadHook: hooks.afterSnapshotRead,
		CopyApplyAfterWritesHook:       hooks.afterWrites,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	return &p4_006Fixture{
		crud:       crud,
		receipts:   receiptService,
		outbox:     outboxAppender,
		outboxRead: outboxReader,
		service:    service,
	}
}

// setupCopyApp creates the standard structure (locales en+de, namespaces
// app+admin, environments dev+prod in that order), one user holding the
// application-scope grants the copy flows need (content.read on both sides
// and the AUTH-003 copy row environment.copy), and returns the application,
// the user, and the service actor.
func (f *p4_006Fixture) setupCopyApp(t *testing.T, appSlug string) (domain.Application, identity.User, translations.Actor) {
	t.Helper()
	application := f.crud.createApplication(t, appSlug)
	f.crud.buildStructure(t, application.ID)
	user := f.crud.createUser(t, "copy@example.test")
	f.grantCopyScope(t, application.ID, user.ID)
	return application, user, actorFor(user)
}

// grantCopyScope grants the application-scope content.read + environment.copy
// scopes the preview (both-sides read) and the apply (AUTH-003 copy row)
// require.
func (f *p4_006Fixture) grantCopyScope(t *testing.T, applicationID, userID string) {
	t.Helper()
	f.crud.grant(t, applicationID, userID, string(domain.ScopeContentRead))
	f.crud.grant(t, applicationID, userID, string(domain.ScopeEnvironmentCopy))
}

// revokeCopyScope revokes the environment.copy scope (the authorization
// revocation cases).
func (f *p4_006Fixture) revokeCopyScope(t *testing.T, applicationID, userID string) {
	t.Helper()
	if err := f.crud.grants.Revoke(context.Background(), applicationID, userID, domain.ScopeEnvironmentCopy); err != nil {
		t.Fatalf("revoke environment.copy: %v", err)
	}
}

// grantEnvironmentCopyScope grants ONLY the environment.copy scope (the
// restore after a revocation — content.read was never revoked, so re-granting
// it would conflict with the existing grant).
func (f *p4_006Fixture) grantEnvironmentCopyScope(t *testing.T, applicationID, userID string) {
	t.Helper()
	f.crud.grant(t, applicationID, userID, string(domain.ScopeEnvironmentCopy))
}

// copyPreview runs one copy preview through the real service with a fresh
// deterministic idempotency key and fails the test on error or non-200.
func (f *p4_006Fixture) copyPreview(t *testing.T, ctx *Context, actor translations.Actor, app, target string) translations.CopyPreviewResult {
	t.Helper()
	result, err := f.service.PreviewPreviousCopy(context.Background(), actor, translations.CopyPreviewCommand{
		ApplicationSlug:       app,
		TargetEnvironmentSlug: target,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy(%s/%s): %v", app, target, err)
	}
	if result.Status != 200 {
		t.Fatalf("preview status = %d code %q, want 200 (summary %s)", result.Status, result.Code, result.Summary)
	}
	return result
}

// copyApplyBody builds the canonical copy-apply-v1 body representation for
// one preview result (the values the preview returned) — the same canonical
// document the HTTP layer strict-decodes and hashes.
func copyApplyBody(t *testing.T, preview translations.CopyPreviewResult) (translations.CopyApplyCommand, idempotency.Body) {
	t.Helper()
	plan := preview.Plan
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": plan.SourceVector.ContentRevision,
		"targetContentRevision": plan.TargetVector.ContentRevision,
		"structureRevision":     plan.TargetVector.StructureRevision,
		"changeSetHash":         plan.ChangeSetHash,
	})
	if err != nil {
		t.Fatalf("marshal copy-apply body: %v", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody: %v", err)
	}
	return translations.CopyApplyCommand{
		SourceContentRevision: plan.SourceVector.ContentRevision,
		TargetContentRevision: plan.TargetVector.ContentRevision,
		StructureRevision:     plan.TargetVector.StructureRevision,
		ChangeSetHash:         plan.ChangeSetHash,
	}, idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadSHA256,
	}
}

// copyApply runs one copy apply with a fresh deterministic idempotency key
// and returns the raw result (recorded outcomes included).
func (f *p4_006Fixture) copyApply(t *testing.T, ctx *Context, actor translations.Actor, app, target, token string, cmd translations.CopyApplyCommand, body idempotency.Body) translations.CopyApplyResult {
	t.Helper()
	cmd.ApplicationSlug = app
	cmd.TargetEnvironmentSlug = target
	cmd.ReceiptToken = token
	cmd.Body = body
	cmd.IdempotencyKey = ctx.NextULID().String()
	result, err := f.service.ApplyPreviousCopy(context.Background(), actor, cmd)
	if err != nil {
		t.Fatalf("ApplyPreviousCopy(%s/%s): %v", app, target, err)
	}
	return result
}

// copyApplyErr runs one copy apply returning the raw error (for the
// pre-execution rejections that are never recorded).
func (f *p4_006Fixture) copyApplyErr(actor translations.Actor, cmd translations.CopyApplyCommand) error {
	_, err := f.service.ApplyPreviousCopy(context.Background(), actor, cmd)
	return err
}

// p4_006ContentSnapshot captures the content-row counts, outbox/receipt row
// counts, environment content revisions, and the per-namespace content
// revisions that a rejected apply must leave untouched (zero row deltas). The
// namespace-revision map (fix round tests-2 minor, ADR-0055) closes the gap
// where a rejected apply could advance per-namespace revision rows
// (advanceNamespaceContentRevisionsTx) while leaving every counted table
// untouched — the map keys are "environment/namespace" and the values are the
// content revisions, so any advance is caught.
type p4_006ContentSnapshot struct {
	keys               int
	values             int
	events             int
	receipts           int
	devRevision        int64
	prodRevision       int64
	namespaceRevisions map[string]int64
}

// snapshotContent captures the zero-row-delta snapshot over the leg database.
func (f *p4_006Fixture) snapshotContent(t *testing.T, ctx *Context, applicationID string) p4_006ContentSnapshot {
	t.Helper()
	bg := context.Background()
	var snap p4_006ContentSnapshot
	snap.keys = countRows(t, ctx, "translation_keys")
	snap.values = countRows(t, ctx, "translation_values")
	snap.events = countRows(t, ctx, "outbox_events")
	snap.receipts = countRows(t, ctx, "receipt_records")
	var err error
	snap.devRevision, err = domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, applicationID, "dev")
	if err != nil {
		t.Fatalf("dev revision: %v", err)
	}
	snap.prodRevision, err = domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, applicationID, "prod")
	if err != nil {
		t.Fatalf("prod revision: %v", err)
	}
	// The per-namespace content revisions of BOTH environments (one set-based
	// read; a scope whose content never changed has no row and is absent from
	// the map — rows are created lazily on the first actual change).
	snap.namespaceRevisions = map[string]int64{}
	rows, err := ctx.DB.QueryContext(bg, ctx.Backend.Rebind(
		"SELECT environment_slug, namespace_slug, content_revision FROM translation_namespace_revisions WHERE application_id = ?"),
		applicationID)
	if err != nil {
		t.Fatalf("read namespace revisions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var env, ns string
		var revision int64
		if err := rows.Scan(&env, &ns, &revision); err != nil {
			t.Fatalf("scan namespace revision: %v", err)
		}
		snap.namespaceRevisions[env+"/"+ns] = revision
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read namespace revisions: %v", err)
	}
	return snap
}

// requireUnchanged asserts a rejected apply left every content row, revision,
// namespace revision, outbox event, and receipt row untouched.
func (f *p4_006Fixture) requireUnchanged(t *testing.T, ctx *Context, applicationID string, before p4_006ContentSnapshot) {
	t.Helper()
	after := f.snapshotContent(t, ctx, applicationID)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("content state changed by a rejected apply: before %+v after %+v", before, after)
	}
}

// seedCopyContent seeds an asymmetric dev→prod pair through the P2-006 store:
// dev holds creations, modifications, and a key prod lacks; prod holds a key
// dev lacks (a deletion) and a value dev lacks (a missing-value propagation).
func (f *p4_006Fixture) seedCopyContent(t *testing.T, applicationID string) {
	t.Helper()
	bg := context.Background()
	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := f.crud.translations.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
			t.Fatalf("PutValue %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	// Shared key with a modification and a both-missing cell.
	put("dev", "app", "hello", "en", "Hello")
	put("dev", "app", "hello", "de", "Hallo")
	put("prod", "app", "hello", "en", "Hello old")
	// dev-only key (target creation) with one missing locale.
	put("dev", "app", "bye", "en", "Bye")
	// prod-only key (target deletion).
	put("prod", "admin", "legacy", "en", "Legacy")
	// Shared key where prod has a value dev lacks (missing-value propagation).
	put("dev", "admin", "shared", "en", "Shared")
	put("prod", "admin", "shared", "en", "Shared")
	put("prod", "admin", "shared", "de", "Nur prod")
}

// readEnvValues reads one environment's complete value set through
// independent store reads (the verification read for full-mirror equality).
func (f *p4_006Fixture) readEnvValues(t *testing.T, applicationID, env string) map[string]string {
	t.Helper()
	values, err := f.crud.translations.ListSnapshotValues(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(%s): %v", env, err)
	}
	out := make(map[string]string, len(values))
	for _, value := range values {
		out[value.NamespaceSlug+"/"+value.Key+"/"+value.Locale] = value.Value
	}
	return out
}

// readEnvKeys reads one environment's complete key-presence set through
// independent store reads.
func (f *p4_006Fixture) readEnvKeys(t *testing.T, applicationID, env string) map[string]bool {
	t.Helper()
	keys, err := f.crud.translations.ListSnapshotKeys(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
	}
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key.NamespaceSlug+"/"+key.Key] = true
	}
	return out
}

// readStream replays one outbox stream through the fixture reader.
func (f *p4_006Fixture) readStream(t *testing.T, stream string, after int64, limit int) []outbox.Record {
	t.Helper()
	records, err := f.outboxRead.ReadStream(context.Background(), stream, after, limit)
	if err != nil {
		t.Fatalf("ReadStream(%s, after=%d): %v", stream, after, err)
	}
	return records
}

// ---- HTTP fixture (full authenticated stack with the P4-006 service wired) ----

// p4_006HTTPFixture bundles the full authenticated HTTP stack with the P4-006
// service wired: the p2_009 fixture's identity, API keys, engine, and
// idempotency service; a translations.Service with the receipts, outbox, and
// in-transaction authorization factory configured; and the mounted
// translationapi handler behind the reqscope Authenticator and Enforcer — the
// same composition the production root wires in cmd/server.
type p4_006HTTPFixture struct {
	base    *p2_009Fixture
	service *translations.Service
	handler http.Handler
	app     domain.Application
	actor   translations.Actor
	secret  string
}

// newP4_006HTTPFixture applies the production migrations (through
// newP2_009Fixture) and builds the full HTTP stack over the leg database with
// the P4-006 service substituted for the base's own service.
func newP4_006HTTPFixture(t *testing.T, ctx *Context) *p4_006HTTPFixture {
	t.Helper()
	base := newP2_009Fixture(t, ctx)
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(base.newID),
	}
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	outboxAppender, err := outbox.NewAppender(ctx.DB, ctx.Backend, outbox.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewAppender(outbox): %v", err)
	}
	// The tx-bound cache-less authorization factory (pin 5). The apply actor
	// in these suites is a user subject, so the APIKeyStore's fixed test HMAC
	// key never verifies a credential here; user grants read through the
	// tx-bound GrantStore.
	hmacKey := []byte("0123456789abcdef0123456789abcdef")
	engineOn := func(db domain.DBTX) *authz.Engine {
		lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := base.users.ByIDTx(ctx, db, id)
			if err != nil {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(db, ctx.Backend, lookup, storeOptions...),
				domain.NewAPIKeyStore(db, ctx.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: base.users, DB: db},
			authz.WithClock(ctx.Clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: base.applications,
		Languages:    base.languages,
		Namespaces:   base.namespaces,
		Environments: base.environments,
		Engine:       base.engine,
		Idempotency:  base.idem,
		Receipts:     receiptService,
		Audit:        base.audit,
		EngineOn:     engineOn,
		Outbox:       outboxAppender,
		Clock:        ctx.Clock.Now,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	// The mounted HTTP surface over THIS service (the p2_009 api() helper
	// mounts over the base's own service, so the composition is mirrored
	// here with the P4-006 service substituted).
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(base.identity, base.apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(base.engine, base.applications,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	handler, err := translationapi.NewHandler(service, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	application := base.setupApp(t, "acme")
	user := base.createUser(t, "copy@example.test", "correct-horse-battery-staple")
	base.grant(t, application.ID, user.ID, domain.ScopeContentRead)
	base.grant(t, application.ID, user.ID, domain.ScopeEnvironmentCopy)
	// The API key serves the HTTP reads AND the HTTP copy apply (the wire
	// case authenticates as the key), so it holds the AUTH-003 copy row too.
	// The tx-bound grant read resolves API-key subjects by key ID through the
	// tx-bound store — no HMAC verification is involved in grant reads.
	secret := base.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeEnvironmentCopy)
	return &p4_006HTTPFixture{
		base:    base,
		service: service,
		handler: authenticator.Middleware(handler.Routes()),
		app:     application,
		actor:   actorFor(user),
		secret:  secret,
	}
}
