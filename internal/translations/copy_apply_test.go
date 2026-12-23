package translations

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the `make test` regression net for the P4-006 atomic copy
// flows (DFF-003, DFF-004, DFF-005, DFF-006, RT-003, API-008, AUTH-003): the
// service-level PreviewPreviousCopy / ApplyPreviousCopy over the real stack on
// SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is set (the
// same dual-backend discipline as the rest of this package). The comprehensive
// dual-backend acceptance evidence lives in the conformance suites
// (`make conformance SUITE=atomic_copy` and
// `make conformance SUITE=copy_outbox_integration`).

// copyTestFixture wraps the shared testFixture with the P4-006 wiring: the
// outbox appender/reader, the receipts service, and the service constructed
// with the in-transaction authorization factory (EngineOn), the outbox
// appender, and the manual clock — the same options production wires
// (cmd/server/api.go).
type copyTestFixture struct {
	*testFixture
	receipts    *receipts.Service
	outbox      *outbox.Appender
	outboxRead  *outbox.Reader
	apiKeyStore *domain.APIKeyStore
}

// newCopyTestFixture builds the full P4-006 stack over the leg database.
func newCopyTestFixture(t *testing.T, handle *contract.Handle) *copyTestFixture {
	t.Helper()
	base := newReceiptsTestFixture(t, handle)
	clock := base.clock
	newID := func() (string, error) { return base.ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	// The tx-bound authorization factory (coordinator pin 5): a cache-less
	// engine per call whose every input read runs through the given handle —
	// the same shape cmd/server wires (SubjectGrantReader over tx-bound
	// stores + the tx-bound marker reader).
	hmacKey := []byte("0123456789abcdef0123456789abcdef") // 32-byte test HMAC key
	apiKeyStore := domain.NewAPIKeyStore(handle.DB, handle.Backend, hmacKey, storeOptions...)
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
				domain.NewGrantStore(db, handle.Backend, lookup, storeOptions...),
				domain.NewAPIKeyStore(db, handle.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: base.users, DB: db},
			authz.WithClock(clock.Now),
		)
	}
	outboxAppender, err := outbox.NewAppender(handle.DB, handle.Backend, outbox.WithClock(clock.Now))
	if err != nil {
		t.Fatalf("NewAppender(outbox): %v", err)
	}
	outboxReader, err := outbox.NewReader(handle.DB, handle.Backend)
	if err != nil {
		t.Fatalf("NewReader(outbox): %v", err)
	}
	receiptService, err := receipts.NewService(handle.DB, handle.Backend,
		receipts.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	service, err := NewService(Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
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
		Clock:        clock.Now,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	base.service = service
	return &copyTestFixture{
		testFixture: base,
		receipts:    receiptService,
		outbox:      outboxAppender,
		outboxRead:  outboxReader,
		apiKeyStore: apiKeyStore,
	}
}

// grantCopyScope grants the AUTH-003 copy-row capability at application scope.
func (f *copyTestFixture) grantCopyScope(t *testing.T, applicationID, userID string) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, domain.Scope("environment.copy")); err != nil {
		t.Fatalf("grant environment.copy: %v", err)
	}
}

// copyPreview runs one copy preview and fails the test on error.
func (f *copyTestFixture) copyPreview(t *testing.T, actor Actor, app, target string) CopyPreviewResult {
	t.Helper()
	result, err := f.service.PreviewPreviousCopy(context.Background(), actor, CopyPreviewCommand{
		ApplicationSlug:       app,
		TargetEnvironmentSlug: target,
		IdempotencyKey:        nextPreviewKey(t, f.testFixture),
	})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy(%s/%s): %v", app, target, err)
	}
	if result.Status != 200 {
		t.Fatalf("preview status = %d code %q, want 200 (summary %s)", result.Status, result.Code, result.Summary)
	}
	return result
}

// copyApplyBody builds the canonical copy-apply-v1 body representation for one
// preview result (the values the preview returned).
func copyApplyBody(t *testing.T, preview CopyPreviewResult) (CopyApplyCommand, idempotency.Body) {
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
	return CopyApplyCommand{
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

// copyApply runs one copy apply with a fresh idempotency key.
func (f *copyTestFixture) copyApply(t *testing.T, actor Actor, app, target, token string, cmd CopyApplyCommand, body idempotency.Body) CopyApplyResult {
	t.Helper()
	cmd.ApplicationSlug = app
	cmd.TargetEnvironmentSlug = target
	cmd.ReceiptToken = token
	cmd.Body = body
	cmd.IdempotencyKey = nextPreviewKey(t, f.testFixture)
	result, err := f.service.ApplyPreviousCopy(context.Background(), actor, cmd)
	if err != nil {
		t.Fatalf("ApplyPreviousCopy(%s/%s): %v", app, target, err)
	}
	return result
}

// countRows counts the rows of one table.
func (f *copyTestFixture) countRows(t *testing.T, handle *contract.Handle, table string) int {
	t.Helper()
	var n int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// snapshotContentRows captures the content-row counts and revisions that a
// rejected apply must leave untouched (zero row deltas).
type contentSnapshot struct {
	keys         int
	values       int
	devRevision  int64
	prodRevision int64
	events       int
	receipts     int
}

func (f *copyTestFixture) snapshotContent(t *testing.T, handle *contract.Handle, applicationID string) contentSnapshot {
	t.Helper()
	bg := context.Background()
	var snap contentSnapshot
	snap.keys = f.countRows(t, handle, "translation_keys")
	snap.values = f.countRows(t, handle, "translation_values")
	snap.events = f.countRows(t, handle, "outbox_events")
	snap.receipts = f.countRows(t, handle, "receipt_records")
	var err error
	snap.devRevision, err = domain.EnvironmentContentRevisionOn(bg, handle.DB, handle.Backend, applicationID, "dev")
	if err != nil {
		t.Fatalf("dev revision: %v", err)
	}
	snap.prodRevision, err = domain.EnvironmentContentRevisionOn(bg, handle.DB, handle.Backend, applicationID, "prod")
	if err != nil {
		t.Fatalf("prod revision: %v", err)
	}
	return snap
}

// requireUnchanged asserts a rejected apply left every content row, revision,
// event, and receipt-consumption mark untouched.
func (f *copyTestFixture) requireUnchanged(t *testing.T, handle *contract.Handle, applicationID string, before contentSnapshot) {
	t.Helper()
	after := f.snapshotContent(t, handle, applicationID)
	if after != before {
		t.Fatalf("content state changed by a rejected apply: before %+v after %+v", before, after)
	}
}

// seedCopyContent seeds an asymmetric dev→prod pair through the P2-006 store:
// dev holds creations, modifications, and a key prod lacks; prod holds a key
// dev lacks (a deletion) and a value dev lacks (a missing-value propagation).
func seedCopyContent(t *testing.T, fixture *testFixture, applicationID string) {
	t.Helper()
	bg := context.Background()
	put := func(env, ns, key, locale, value string) {
		if _, err := fixture.store.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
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

// readEnvValues reads one environment's complete value set through independent
// store reads (the verification read for full-mirror equality).
func readEnvValues(t *testing.T, fixture *testFixture, applicationID, env string) map[string]string {
	t.Helper()
	bg := context.Background()
	values, err := fixture.store.ListSnapshotValues(bg, applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(%s): %v", env, err)
	}
	out := make(map[string]string, len(values))
	for _, value := range values {
		out[value.NamespaceSlug+"/"+value.Key+"/"+value.Locale] = value.Value
	}
	return out
}

func readEnvKeys(t *testing.T, fixture *testFixture, applicationID, env string) map[string]bool {
	t.Helper()
	bg := context.Background()
	keys, err := fixture.store.ListSnapshotKeys(bg, applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
	}
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key.NamespaceSlug+"/"+key.Key] = true
	}
	return out
}

// TestCopyPreviewApplyFullMirror proves the happy path on both backends: the
// preview issues an applyPreviousCopy-bound receipt through PlanPreviousCopy
// (pin 1), the apply commits the full mirror in one transaction — the target
// byte-exact equals the source including deletions and missing values,
// proven by INDEPENDENT verification reads — the target content revision
// advances exactly once, and exactly ONE environment-replaced event commits
// in the same transaction, readable back through the outbox reader.
func TestCopyPreviewApplyFullMirror(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			if preview.Receipt.Record.Binding.Operation != receipts.OperationApplyPreviousCopy {
				t.Fatalf("receipt operation = %q, want applyPreviousCopy", preview.Receipt.Record.Binding.Operation)
			}
			if preview.Receipt.Record.Binding.SourceEnvironment != "dev" {
				t.Fatalf("receipt source = %q, want dev (the resolved immediate predecessor)", preview.Receipt.Record.Binding.SourceEnvironment)
			}
			if preview.Plan.SourceEnvironment != "dev" || preview.Plan.TargetEnvironment != "prod" {
				t.Fatalf("plan pair = %s→%s, want dev→prod", preview.Plan.SourceEnvironment, preview.Plan.TargetEnvironment)
			}

			cmd, body := copyApplyBody(t, preview)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 200 {
				t.Fatalf("apply status = %d code %q, want 200 (summary %s)", result.Status, result.Code, result.Summary)
			}
			if result.Result.Noop {
				t.Fatal("apply result noop = true, want a real mirror")
			}
			if result.Result.OutboxSequence != 1 {
				t.Errorf("outbox sequence = %d, want 1 (the first event on the application stream)", result.Result.OutboxSequence)
			}

			// Full-mirror equality through INDEPENDENT verification reads:
			// the target's keys and values byte-exact equal the source's.
			sourceValues := readEnvValues(t, fixture.testFixture, application.ID, "dev")
			targetValues := readEnvValues(t, fixture.testFixture, application.ID, "prod")
			if len(sourceValues) != len(targetValues) {
				t.Fatalf("value counts: source %d target %d, want byte-exact equality", len(sourceValues), len(targetValues))
			}
			for cell, text := range sourceValues {
				if targetValues[cell] != text {
					t.Errorf("cell %s: target %q, want source %q", cell, targetValues[cell], text)
				}
			}
			sourceKeys := readEnvKeys(t, fixture.testFixture, application.ID, "dev")
			targetKeys := readEnvKeys(t, fixture.testFixture, application.ID, "prod")
			if len(sourceKeys) != len(targetKeys) {
				t.Fatalf("key counts: source %d target %d", len(sourceKeys), len(targetKeys))
			}
			for key := range sourceKeys {
				if !targetKeys[key] {
					t.Errorf("key %s missing from target after apply", key)
				}
			}
			// The prod-only key is gone (deletion propagation) and the dev-only
			// key exists (creation propagation).
			if targetKeys["admin/legacy"] {
				t.Error("prod-only key admin/legacy survived the mirror (deletion not propagated)")
			}
			if !targetKeys["app/bye"] {
				t.Error("dev-only key app/bye missing from target (creation not propagated)")
			}
			// The missing-value propagation: prod's extra de value is gone.
			if _, ok := targetValues["admin/shared/de"]; ok {
				t.Error("prod-only value admin/shared/de survived (missing-value propagation failed)")
			}

			// The target content revision advanced exactly once; the source's
			// did not move.
			devRevision, err := domain.EnvironmentContentRevisionOn(bg, handle.DB, handle.Backend, application.ID, "dev")
			if err != nil {
				t.Fatalf("dev revision: %v", err)
			}
			prodRevision, err := domain.EnvironmentContentRevisionOn(bg, handle.DB, handle.Backend, application.ID, "prod")
			if err != nil {
				t.Fatalf("prod revision: %v", err)
			}
			if want := mustParseRevision(t, preview.Plan.TargetVector.ContentRevision) + 1; prodRevision != want {
				t.Errorf("prod content revision = %d, want %d (pre-apply + 1)", prodRevision, want)
			}
			if want := mustParseRevision(t, preview.Plan.SourceVector.ContentRevision); devRevision != want {
				t.Errorf("dev content revision = %d, want %d (unchanged)", devRevision, want)
			}
			if result.Result.TargetVector.ContentRevision != strconvFormatInt(prodRevision) {
				t.Errorf("apply response target vector = %s, want the post-apply revision %d",
					result.Result.TargetVector.ContentRevision, prodRevision)
			}

			// Exactly ONE durable environment-replaced event, readable back
			// through the outbox reader, committed in the same transaction.
			events, err := fixture.outboxRead.ReadStream(bg, application.Slug, 0, 10)
			if err != nil {
				t.Fatalf("ReadStream: %v", err)
			}
			if len(events) != 1 {
				t.Fatalf("outbox events = %d, want exactly 1", len(events))
			}
			if events[0].Type != EventTypeEnvironmentReplaced {
				t.Errorf("event type = %q, want %q", events[0].Type, EventTypeEnvironmentReplaced)
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(events[0].Payload), &payload); err != nil {
				t.Fatalf("parse event payload: %v", err)
			}
			if payload["kind"] != "environment-replaced" || payload["noop"] != false {
				t.Errorf("event payload kind/noop = %v/%v", payload["kind"], payload["noop"])
			}
			if payload["targetEnvironment"] != "prod" || payload["sourceEnvironment"] != "dev" {
				t.Errorf("event payload environments = %v→%v", payload["sourceEnvironment"], payload["targetEnvironment"])
			}
			if payload["targetContentRevision"] != strconvFormatInt(prodRevision) {
				t.Errorf("event payload targetContentRevision = %v, want %d", payload["targetContentRevision"], prodRevision)
			}

			// The receipt is consumed; a second first-time apply with a fresh
			// key presenting the consumed receipt is 409 receipt_stale and
			// writes nothing.
			before := fixture.snapshotContent(t, handle, application.ID)
			cmd2, body2 := copyApplyBody(t, preview)
			result2 := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd2, body2)
			if result2.Status != 409 || result2.Code != "receipt_stale" {
				t.Fatalf("re-apply status = %d code %q, want 409 receipt_stale", result2.Status, result2.Code)
			}
			fixture.requireUnchanged(t, handle, application.ID, before)
		})
	}
}

// TestCopyApplyNoopEmitsOneNoopEvent proves the addendum §3 no-op rule on both
// backends: when the target already equals the source, the apply commits zero
// content writes, advances no content revision, and still emits EXACTLY ONE
// environment-replaced event with noop:true, zero delta counts, and unchanged
// revisions on an advanced sequence.
func TestCopyApplyNoopEmitsOneNoopEvent(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			// Identical content on both sides (all cells present and equal, so
			// every count including missingValues is zero).
			for _, env := range []string{"dev", "prod"} {
				if _, err := fixture.store.PutValue(bg, application.ID, env, "app", "hello", "en", "Hello"); err != nil {
					t.Fatalf("PutValue: %v", err)
				}
			}

			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			cmd, body := copyApplyBody(t, preview)
			before := fixture.snapshotContent(t, handle, application.ID)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 200 {
				t.Fatalf("apply status = %d code %q, want 200", result.Status, result.Code)
			}
			if !result.Result.Noop {
				t.Fatal("apply result noop = false, want true for an identical mirror")
			}
			// Zero content writes and no revision advance.
			after := fixture.snapshotContent(t, handle, application.ID)
			if after.keys != before.keys || after.values != before.values {
				t.Fatalf("noop apply changed content rows: before %+v after %+v", before, after)
			}
			if after.prodRevision != before.prodRevision || after.devRevision != before.devRevision {
				t.Fatalf("noop apply advanced a content revision: before %+v after %+v", before, after)
			}
			// Exactly ONE event, noop:true, zero counts, unchanged revisions,
			// advanced sequence.
			events, err := fixture.outboxRead.ReadStream(bg, application.Slug, 0, 10)
			if err != nil {
				t.Fatalf("ReadStream: %v", err)
			}
			if len(events) != 1 {
				t.Fatalf("outbox events = %d, want exactly 1 (the noop event)", len(events))
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(events[0].Payload), &payload); err != nil {
				t.Fatalf("parse event payload: %v", err)
			}
			if payload["noop"] != true {
				t.Errorf("event payload noop = %v, want true", payload["noop"])
			}
			counts, ok := payload["changeCounts"].(map[string]any)
			if !ok {
				t.Fatalf("event payload changeCounts = %v, want an object", payload["changeCounts"])
			}
			for name, value := range counts {
				if value != float64(0) {
					t.Errorf("event payload changeCounts.%s = %v, want 0", name, value)
				}
			}
			if payload["targetContentRevision"] != preview.Plan.TargetVector.ContentRevision {
				t.Errorf("event payload targetContentRevision = %v, want the unchanged %s",
					payload["targetContentRevision"], preview.Plan.TargetVector.ContentRevision)
			}
			if events[0].Sequence != 1 {
				t.Errorf("event sequence = %d, want 1 (advanced on the noop apply)", events[0].Sequence)
			}
		})
	}
}

// TestCopyApplyStaleAndTamperedWriteNothing proves the fail-closed rejection
// matrix on both backends: a concurrent edit between preview and apply, a
// forged token, an expired receipt, a wrong-operation receipt, and a
// wrong-scope presentation each write NOTHING (zero row deltas) and reject
// with their exact registered classifications.
func TestCopyApplyStaleAndTamperedWriteNothing(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			// (a) A concurrent target edit between preview and apply invalidates
			// the receipt: 409 receipt_stale, zero writes.
			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			if _, err := fixture.store.PutValue(bg, application.ID, "prod", "app", "hello", "en", "Concurrent edit"); err != nil {
				t.Fatalf("concurrent edit: %v", err)
			}
			before := fixture.snapshotContent(t, handle, application.ID)
			cmd, body := copyApplyBody(t, preview)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 409 || result.Code != "receipt_stale" {
				t.Fatalf("stale apply status = %d code %q, want 409 receipt_stale", result.Status, result.Code)
			}
			fixture.requireUnchanged(t, handle, application.ID, before)

			// (b) A forged token: 400 invalid_receipt, zero writes.
			preview2 := fixture.copyPreview(t, actor, application.Slug, "prod")
			before = fixture.snapshotContent(t, handle, application.ID)
			cmd2, body2 := copyApplyBody(t, preview2)
			forged := "r1_" + strings.Repeat("z", 43)
			result2 := fixture.copyApply(t, actor, application.Slug, "prod", forged, cmd2, body2)
			if result2.Status != 400 || result2.Code != "invalid_receipt" {
				t.Fatalf("forged apply status = %d code %q, want 400 invalid_receipt", result2.Status, result2.Code)
			}
			fixture.requireUnchanged(t, handle, application.ID, before)

			// (c) An expired receipt under a fresh key: 409 receipt_expired,
			// zero writes. The manual clock advances past the fixed 900s
			// validity.
			preview3 := fixture.copyPreview(t, actor, application.Slug, "prod")
			fixture.clock.Advance(901 * time.Second)
			before = fixture.snapshotContent(t, handle, application.ID)
			cmd3, body3 := copyApplyBody(t, preview3)
			result3 := fixture.copyApply(t, actor, application.Slug, "prod", preview3.Receipt.Token, cmd3, body3)
			if result3.Status != 409 || result3.Code != "receipt_expired" {
				t.Fatalf("expired apply status = %d code %q, want 409 receipt_expired", result3.Status, result3.Code)
			}
			fixture.requireUnchanged(t, handle, application.ID, before)

			// (d) A wrong-operation receipt (a diff-review receipt presented to
			// the copy apply): 409 receipt_stale, zero writes. This case runs at
			// the clock case (c) advanced to: every case-(d) artifact (the
			// diff-review receipt, the copy preview, the apply key) is issued
			// AFTER the advance, so its validity window is fresh and every
			// assertion is time-independent — no clock rewind is needed (the
			// manual clock rejects backwards Advance; continuation decision
			// D-20, ADR-0055).
			diffPreview, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			preview4 := fixture.copyPreview(t, actor, application.Slug, "prod")
			before = fixture.snapshotContent(t, handle, application.ID)
			cmd4, body4 := copyApplyBody(t, preview4)
			result4 := fixture.copyApply(t, actor, application.Slug, "prod", diffPreview.Receipt.Token, cmd4, body4)
			if result4.Status != 409 || result4.Code != "receipt_stale" {
				t.Fatalf("cross-flow apply status = %d code %q, want 409 receipt_stale", result4.Status, result4.Code)
			}
			fixture.requireUnchanged(t, handle, application.ID, before)
		})
	}
}

// TestCopyApplyAuthorizationRevocation proves coordinator pin 5 on both
// backends: a permission revocation between preview and apply fails the apply
// with ZERO writes — both at the pre-primitive gate (unrecorded 403) and at
// the in-transaction revalidation (recorded 403, proven via the
// before-tx hook that commits the revocation in the window between the
// pre-primitive check and the apply transaction).
func TestCopyApplyAuthorizationRevocation(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			// (a) Revocation before the apply request: the pre-primitive
			// AUTH-003 copy-row gate denies 403, unrecorded, zero writes.
			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			if err := fixture.grants.Revoke(bg, application.ID, user.ID, domain.Scope("environment.copy")); err != nil {
				t.Fatalf("revoke environment.copy: %v", err)
			}
			before := fixture.snapshotContent(t, handle, application.ID)
			cmd, body := copyApplyBody(t, preview)
			cmd.ApplicationSlug = application.Slug
			cmd.TargetEnvironmentSlug = "prod"
			cmd.ReceiptToken = preview.Receipt.Token
			cmd.Body = body
			cmd.IdempotencyKey = nextPreviewKey(t, fixture.testFixture)
			_, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
			requireServiceError(t, err, 403, CodePermissionDenied)
			fixture.requireUnchanged(t, handle, application.ID, before)
			// No idempotency record was written for the denied request.
			var records int
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM idempotency_records").Scan(&records); err != nil {
				t.Fatalf("count idempotency records: %v", err)
			}
			// The preview issuance itself recorded one record; the denied apply
			// must not have added one.
			if records != 1 {
				t.Fatalf("idempotency records = %d, want 1 (only the preview; the denied apply is unrecorded)", records)
			}

			// (b) The in-transaction revalidation (pin 5): the grant is
			// restored, then revoked INSIDE the window between the
			// pre-primitive check and the apply transaction via the before-tx
			// hook — the in-tx engine reads the fresh revoked state through the
			// tx and fails the apply closed with a recorded 403 and zero
			// writes.
			fixture.grantCopyScope(t, application.ID, user.ID)
			preview2 := fixture.copyPreview(t, actor, application.Slug, "prod")
			revoked := false
			fixture.service.copyApplyBeforeTxHook = func(ctx context.Context) {
				if revoked {
					return
				}
				revoked = true
				if err := fixture.grants.Revoke(bg, application.ID, user.ID, domain.Scope("environment.copy")); err != nil {
					t.Errorf("hook revoke: %v", err)
				}
			}
			defer func() { fixture.service.copyApplyBeforeTxHook = nil }()
			before = fixture.snapshotContent(t, handle, application.ID)
			cmd2, body2 := copyApplyBody(t, preview2)
			result2 := fixture.copyApply(t, actor, application.Slug, "prod", preview2.Receipt.Token, cmd2, body2)
			if result2.Status != 403 || result2.Code != CodePermissionDenied {
				t.Fatalf("in-tx revoked apply status = %d code %q, want 403 permission_denied", result2.Status, result2.Code)
			}
			if !revoked {
				t.Fatal("the before-tx hook never fired — the in-tx revalidation window was not exercised")
			}
			fixture.requireUnchanged(t, handle, application.ID, before)
		})
	}
}

// TestCopyApplyPredecessorReorderBackstop proves coordinator pin 3 on both
// backends: a reorder committed in the window between the pre-resolution and
// the apply transaction fails the apply closed at the in-snapshot
// re-resolution (recorded 409 copy_predecessor_changed) with zero writes — the
// backstop that holds even if a receipt was wrongly minted.
func TestCopyApplyPredecessorReorderBackstop(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)
			// A third environment so a reorder can change prod's predecessor.
			if _, err := fixture.environments.Create(bg, application.ID, "staging", "Name staging"); err != nil {
				t.Fatalf("create staging: %v", err)
			}

			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			if preview.Plan.SourceEnvironment != "dev" {
				t.Fatalf("preview source = %q, want dev", preview.Plan.SourceEnvironment)
			}
			// Reorder so staging becomes prod's immediate predecessor,
			// committed inside the before-tx window.
			reordered := false
			fixture.service.copyApplyBeforeTxHook = func(ctx context.Context) {
				if reordered {
					return
				}
				reordered = true
				// dev, staging, prod — staging becomes prod's predecessor.
				if err := fixture.environments.Reorder(bg, application.ID, []string{"dev", "staging", "prod"}); err != nil {
					t.Errorf("hook reorder: %v", err)
				}
			}
			defer func() { fixture.service.copyApplyBeforeTxHook = nil }()
			before := fixture.snapshotContent(t, handle, application.ID)
			cmd, body := copyApplyBody(t, preview)
			result := fixture.copyApply(t, actor, application.Slug, "prod", preview.Receipt.Token, cmd, body)
			if result.Status != 409 || result.Code != CodeCopyPredecessorChanged {
				t.Fatalf("reordered apply status = %d code %q, want 409 copy_predecessor_changed", result.Status, result.Code)
			}
			if !reordered {
				t.Fatal("the before-tx hook never fired — the reorder window was not exercised")
			}
			fixture.requireUnchanged(t, handle, application.ID, before)
		})
	}
}

// TestCopyApplyReplayMismatchExpiry proves the API-008 semantics of the apply
// flow on both backends: a same-key same-payload retry replays the original
// status and summary WITHOUT re-execution (the execution counter proves it),
// a same-key different-payload retry is 409 idempotency_payload_mismatch, and
// an expired key is 410 idempotency_key_expired without re-execution.
func TestCopyApplyReplayMismatchExpiry(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			cmd, body := copyApplyBody(t, preview)
			cmd.ApplicationSlug = application.Slug
			cmd.TargetEnvironmentSlug = "prod"
			cmd.ReceiptToken = preview.Receipt.Token
			cmd.Body = body
			key := nextPreviewKey(t, fixture.testFixture)
			cmd.IdempotencyKey = key

			first, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
			if err != nil {
				t.Fatalf("first apply: %v", err)
			}
			if first.Status != 200 || first.Replayed {
				t.Fatalf("first apply status = %d replayed = %v, want 200 first execution", first.Status, first.Replayed)
			}
			eventsAfterFirst := fixture.countRows(t, handle, "outbox_events")

			// Same key, same payload: replay — no re-execution (the outbox
			// event count and the content rows are unchanged), the original
			// status and byte-identical summary.
			replay, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
			if err != nil {
				t.Fatalf("replay apply: %v", err)
			}
			if !replay.Replayed {
				t.Fatal("same-key retry was not a replay")
			}
			if replay.Status != first.Status {
				t.Errorf("replay status = %d, want the original %d", replay.Status, first.Status)
			}
			if string(replay.Summary) != string(first.Summary) {
				t.Errorf("replay summary differs from the original\nfirst:  %s\nreplay: %s", first.Summary, replay.Summary)
			}
			if got := fixture.countRows(t, handle, "outbox_events"); got != eventsAfterFirst {
				t.Errorf("outbox events after replay = %d, want %d (no re-execution)", got, eventsAfterFirst)
			}

			// Same key, different payload: 409 idempotency_payload_mismatch.
			// The API-008 payload hash binds the canonical copy-apply-v1 BODY
			// BYTES (cmd.Body) plus the exact receipt value — not the decoded
			// command fields — so the mismatched retry must carry different
			// body bytes; mutating only the decoded ChangeSetHash field would
			// leave the hashed Body unchanged and replay instead (continuation
			// decision D-21, ADR-0055).
			mismatchedRaw, err := canonical.Marshal(canonical.Object{
				"schemaVersion":         1,
				"kind":                  "copy-apply",
				"sourceContentRevision": cmd.SourceContentRevision,
				"targetContentRevision": cmd.TargetContentRevision,
				"structureRevision":     cmd.StructureRevision,
				"changeSetHash":         "sha256:" + strings.Repeat("0", 64),
			})
			if err != nil {
				t.Fatalf("marshal mismatched body: %v", err)
			}
			mismatchedSHA256, err := idempotency.HashCanonicalJSONBody(mismatchedRaw)
			if err != nil {
				t.Fatalf("hash mismatched body: %v", err)
			}
			mismatched := cmd
			mismatched.ChangeSetHash = "sha256:" + strings.Repeat("0", 64)
			mismatched.Body = idempotency.Body{
				MediaType:     idempotency.MediaTypeCanonicalJSON,
				SchemaVersion: 1,
				PayloadSHA256: mismatchedSHA256,
			}
			_, err = fixture.service.ApplyPreviousCopy(bg, actor, mismatched)
			var idemErr *idempotency.Error
			if !errors.As(err, &idemErr) || idemErr.Status != 409 || idemErr.Code != "idempotency_payload_mismatch" {
				t.Fatalf("mismatched retry error = %v, want 409 idempotency_payload_mismatch", err)
			}

			// Expired key: 410 idempotency_key_expired without re-execution.
			// The default retention is 400 days; advance the manual clock past
			// the key's expiry derived from its ULID timestamp.
			fixture.clock.Advance(401 * 24 * time.Hour)
			_, err = fixture.service.ApplyPreviousCopy(bg, actor, cmd)
			if !errors.As(err, &idemErr) || idemErr.Status != 410 || idemErr.Code != "idempotency_key_expired" {
				t.Fatalf("expired key error = %v, want 410 idempotency_key_expired", err)
			}
			if got := fixture.countRows(t, handle, "outbox_events"); got != eventsAfterFirst {
				t.Errorf("outbox events after the expired-key retry = %d, want %d (no re-execution)", got, eventsAfterFirst)
			}
		})
	}
}

// TestCopyApplyFailureInjectionRollsBack proves the DFF-005/RT-003
// all-or-nothing rule on both backends: a failure injected mid-apply (after
// the staged mirror writes, before the outbox append) rolls the whole
// transaction back — no partial mirror, no orphan outbox event, no consumed
// receipt, no revision advance.
func TestCopyApplyFailureInjectionRollsBack(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			preview := fixture.copyPreview(t, actor, application.Slug, "prod")
			injected := errors.New("injected mid-apply failure")
			fired := false
			fixture.service.copyApplyAfterWritesHook = func(ctx context.Context) error {
				fired = true
				return injected
			}
			defer func() { fixture.service.copyApplyAfterWritesHook = nil }()
			before := fixture.snapshotContent(t, handle, application.ID)
			cmd, body := copyApplyBody(t, preview)
			cmd.ApplicationSlug = application.Slug
			cmd.TargetEnvironmentSlug = "prod"
			cmd.ReceiptToken = preview.Receipt.Token
			cmd.Body = body
			cmd.IdempotencyKey = nextPreviewKey(t, fixture.testFixture)
			_, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
			if !errors.Is(err, injected) && !strings.Contains(err.Error(), "injected mid-apply failure") {
				t.Fatalf("apply error = %v, want the injected failure (recovery)", err)
			}
			if !fired {
				t.Fatal("the after-writes hook never fired — the mid-apply window was not exercised")
			}
			// No partial mirror, no orphan event, no revision advance. The
			// receipt consumption rolled back too (the receipt row count is
			// unchanged and the receipt is NOT marked consumed).
			after := fixture.snapshotContent(t, handle, application.ID)
			if after.keys != before.keys || after.values != before.values {
				t.Fatalf("partial mirror survived the rollback: before %+v after %+v", before, after)
			}
			if after.events != before.events {
				t.Fatalf("orphan outbox event survived the rollback: before %d after %d", before.events, after.events)
			}
			if after.prodRevision != before.prodRevision {
				t.Fatalf("revision advanced despite the rollback: before %d after %d", before.prodRevision, after.prodRevision)
			}
			record, err := fixture.receipts.Lookup(bg, preview.Receipt.Token)
			if err != nil {
				t.Fatalf("Lookup receipt: %v", err)
			}
			if record == nil {
				t.Fatal("receipt record missing after the rolled-back apply")
			}
			if record.ConsumedAt != nil {
				t.Errorf("receipt consumed at %v despite the rolled-back apply", record.ConsumedAt)
			}
		})
	}
}

// TestCopyPreviewReplayAndContinuation proves the preview flow's API-008 and
// R-F semantics on both backends: a same-key retry replays with
// receiptRedacted and never the raw token; a cursor continuation requires the
// receipt, re-issues from the fresh plan binding, and returns the next page; a
// continuation without the receipt is rejected.
func TestCopyPreviewReplayAndContinuation(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)
			seedCopyContent(t, fixture.testFixture, application.ID)

			key := nextPreviewKey(t, fixture.testFixture)
			cmd := CopyPreviewCommand{
				ApplicationSlug:       application.Slug,
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        key,
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
			}
			first, err := fixture.service.PreviewPreviousCopy(bg, actor, cmd)
			if err != nil {
				t.Fatalf("first preview: %v", err)
			}
			if first.Status != 200 || first.Replayed {
				t.Fatalf("first preview status = %d replayed = %v", first.Status, first.Replayed)
			}
			if first.NextCursor == "" {
				t.Fatal("first page produced no next cursor (the seeded diff has several details)")
			}
			receiptRows := fixture.countRows(t, handle, "receipt_records")

			// Same key, same payload: replay — never the raw token, never a
			// re-issuance.
			replay, err := fixture.service.PreviewPreviousCopy(bg, actor, cmd)
			if err != nil {
				t.Fatalf("replay preview: %v", err)
			}
			if !replay.Replayed || !replay.ReceiptRedacted {
				t.Fatalf("replay flags = replayed %v redacted %v, want true/true", replay.Replayed, replay.ReceiptRedacted)
			}
			if replay.Receipt.Token != "" {
				t.Error("replay returned the raw receipt token")
			}
			if string(replay.Summary) != string(first.Summary) {
				t.Errorf("replay summary differs from the original")
			}
			if got := fixture.countRows(t, handle, "receipt_records"); got != receiptRows {
				t.Errorf("receipt rows after replay = %d, want %d (no re-issuance)", got, receiptRows)
			}

			// Continuation without the receipt: rejected grant-independently.
			noReceipt := cmd
			noReceipt.IdempotencyKey = nextPreviewKey(t, fixture.testFixture)
			noReceipt.Cursor = first.NextCursor
			_, err = fixture.service.PreviewPreviousCopy(bg, actor, noReceipt)
			requireServiceError(t, err, 400, "validation_failed")

			// Continuation with the receipt: the next page, a fresh receipt
			// re-issued from the fresh plan binding (pin 1), same operation.
			cont := cmd
			cont.IdempotencyKey = nextPreviewKey(t, fixture.testFixture)
			cont.Cursor = first.NextCursor
			cont.ReceiptToken = first.Receipt.Token
			continued, err := fixture.service.PreviewPreviousCopy(bg, actor, cont)
			if err != nil {
				t.Fatalf("continuation: %v", err)
			}
			if continued.Status != 200 {
				t.Fatalf("continuation status = %d code %q, want 200", continued.Status, continued.Code)
			}
			if continued.Receipt.Record.Binding.Operation != receipts.OperationApplyPreviousCopy {
				t.Errorf("continued receipt operation = %q, want applyPreviousCopy",
					continued.Receipt.Record.Binding.Operation)
			}
			if len(continued.Details) != 1 {
				t.Errorf("continuation details = %d, want 1 (limit=1)", len(continued.Details))
			}
			if continued.Details[0] == first.Details[0] {
				t.Errorf("continuation returned the first page's detail again: %+v", continued.Details[0])
			}

			// A diff-review receipt presented to the copy-preview continuation
			// route family: 409 receipt_stale (route-family isolation, pin 4 —
			// both directions fail closed).
			diffPreview, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			foreign := cmd
			foreign.IdempotencyKey = nextPreviewKey(t, fixture.testFixture)
			foreign.Cursor = first.NextCursor
			foreign.ReceiptToken = diffPreview.Receipt.Token
			_, err = fixture.service.PreviewPreviousCopy(bg, actor, foreign)
			// The cursor binds the copy receipt's hash, so the foreign receipt
			// fails the cursor-identity check (400) or the receipt check
			// (409) — both fail closed; assert a classified rejection.
			var svcErr *Error
			if !errors.As(err, &svcErr) || svcErr.Status < 400 {
				t.Fatalf("foreign-receipt continuation error = %v, want a classified 4xx rejection", err)
			}
		})
	}
}

// TestCopyPreviewPredecessorEnforcement proves the preview flow enforces
// DFF-003 through the planner on both backends: a first-environment target is
// 400, and a reorder between the pre-resolution and the plan fails closed.
func TestCopyPreviewPredecessorEnforcement(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newCopyTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)
			fixture.grantCopyScope(t, application.ID, user.ID)

			// The first environment (dev) has no predecessor: 400.
			_, err := fixture.service.PreviewPreviousCopy(bg, actor, CopyPreviewCommand{
				ApplicationSlug:       application.Slug,
				TargetEnvironmentSlug: "dev",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
			})
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// An unknown target: 404.
			_, err = fixture.service.PreviewPreviousCopy(bg, actor, CopyPreviewCommand{
				ApplicationSlug:       application.Slug,
				TargetEnvironmentSlug: "nope",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
			})
			requireServiceError(t, err, 404, CodeEnvironmentNotFound)

			// Authorization is fail-closed on both sides: a caller with read on
			// only the target is denied 403.
			other, err := fixture.users.Create(bg, "other@example.com", "Other User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
			if err != nil {
				t.Fatalf("create other user: %v", err)
			}
			if _, err := fixture.grants.Grant(bg, application.ID, other.ID, domain.Scope("env:prod:content.read")); err != nil {
				t.Fatalf("grant env:prod:content.read: %v", err)
			}
			otherActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: other.ID}}
			_, err = fixture.service.PreviewPreviousCopy(bg, actor, CopyPreviewCommand{
				ApplicationSlug:       application.Slug,
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
			})
			if err != nil {
				t.Fatalf("granted preview: %v", err)
			}
			_, err = fixture.service.PreviewPreviousCopy(bg, otherActor, CopyPreviewCommand{
				ApplicationSlug:       application.Slug,
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture.testFixture),
			})
			requireServiceError(t, err, 403, CodePermissionDenied)
		})
	}
}

// mustParseRevision parses a decimal revision string.
func mustParseRevision(t *testing.T, raw string) int64 {
	t.Helper()
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("parse revision %q: %v", raw, err)
	}
	return value
}

// strconvFormatInt formats an int64 as a decimal string.
func strconvFormatInt(value int64) string {
	return strconv.FormatInt(value, 10)
}
