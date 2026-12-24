package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/translations"
)

// AtomicCopySuite is the executable mapping for
// `make conformance SUITE=atomic_copy` (implementation plan P4-006, REQ
// DFF-003, DFF-004, DFF-005, DFF-006, RT-003, API-008, AUTH-003). It runs the
// real P4-006 atomic previous-environment copy — Service.PreviewPreviousCopy
// and Service.ApplyPreviousCopy over the real P2 stack with the receipts,
// idempotency, outbox, and in-transaction authorization wiring the production
// composition root builds (cmd/server/api.go) — against the current
// production migrations on every selected backend leg.
//
// Per the P4-006 verify clause the suite proves, on both backends:
//   - predecessor enforcement at apply (DFF-003): a first-environment target
//     and an unknown target are rejected before any write, and a reorder
//     committed in the window between the pre-resolution and the apply
//     transaction fails the apply closed at the in-snapshot re-resolution
//     (409 copy_predecessor_changed) with zero writes — the pin-3 backstop;
//   - full-mirror equality after apply (DFF-003/DFF-005/DFF-006): REAL writes
//     through the real service make the target byte-exact equal the source
//     including deletions and missing values, proven by INDEPENDENT
//     verification reads plus a zero-delta fresh diff, with the target
//     content revision advanced exactly once;
//   - stale, tampered, and unauthorized applies write NOTHING (zero row
//     deltas across content rows, revisions, outbox events, and receipt
//     rows): a concurrent target edit, tampered body declarations, and a
//     caller lacking the AUTH-003 copy grant;
//   - receipt attacks (DFF-004): forged, expired, wrong-operation, and
//     wrong-scope presentations each reject with their exact registered
//     classification and write nothing;
//   - authorization revocation between preview and apply (AUTH-003, pin 5):
//     both at the pre-primitive gate (unrecorded 403, no idempotency record)
//     and at the in-transaction revalidation through the before-tx hook
//     (recorded 403, zero writes), with a positive control;
//   - concurrent-edit invalidation barrier-synchronized through the before-tx
//     hook (a second goroutine commits a REAL domain edit inside the window;
//     no wall-clock pacing);
//   - API-008 retry semantics with execution counters: same-key same-payload
//     replay (original status + byte-identical summary, outbox event count
//     unchanged), same-key different-payload 409 idempotency_payload_mismatch,
//     expired key 410 idempotency_key_expired without re-execution;
//   - the addendum §3 no-op rule: a no-op apply commits zero content writes,
//     advances no revision, and still emits EXACTLY ONE environment-replaced
//     event with noop:true, zero change counts, and unchanged revisions on an
//     advanced sequence;
//   - failure injection (DFF-005/RT-003): a mid-apply failure after the
//     staged writes rolls the whole transaction back — no partial mirror, no
//     orphan event, no consumed receipt — and a fresh-key retry with the same
//     receipt then succeeds.
func AtomicCopySuite() Suite {
	return Suite{
		Name: "atomic_copy",
		Cases: []Case{
			{Name: "predecessor_enforcement_at_apply", Requirements: []string{"DFF-003", "DOM-006"}, Run: atomicCopyPredecessorEnforcementAtApply},
			{Name: "full_mirror_equality_after_apply", Requirements: []string{"DFF-003", "DFF-005", "DFF-006"}, Run: atomicCopyFullMirrorEqualityAfterApply},
			{Name: "stale_tampered_unauthorized_write_nothing", Requirements: []string{"DFF-004", "DFF-005", "AUTH-003"}, Run: atomicCopyStaleTamperedUnauthorizedWriteNothing},
			{Name: "receipt_attacks_rejected", Requirements: []string{"DFF-004"}, Run: atomicCopyReceiptAttacksRejected},
			{Name: "authorization_revocation_between_preview_and_apply", Requirements: []string{"AUTH-003", "DFF-004"}, Run: atomicCopyAuthorizationRevocationBetweenPreviewAndApply},
			{Name: "concurrent_edit_invalidates_apply", Requirements: []string{"DFF-004", "DOM-011"}, Run: atomicCopyConcurrentEditInvalidatesApply},
			{Name: "same_key_replay_payload_mismatch_expiry", Requirements: []string{"API-008"}, Run: atomicCopySameKeyReplayPayloadMismatchExpiry},
			{Name: "noop_apply_emits_exactly_one_noop_event", Requirements: []string{"RT-003", "DFF-006"}, Run: atomicCopyNoopApplyEmitsExactlyOneNoopEvent},
			{Name: "failure_injection_rolls_back", Requirements: []string{"DFF-005", "RT-003"}, Run: atomicCopyFailureInjectionRollsBack},
			{Name: "copy_routes_http_wire_contract", Requirements: []string{"API-008", "DFF-004"}, Run: atomicCopyRoutesHTTPWireContract},
		},
	}
}

// ---- cases ----

// atomicCopyPredecessorEnforcementAtApply proves the DFF-003 enforcement at
// APPLY time on both backends: a first-environment target and an unknown
// target are rejected before any write, and a reorder committed inside the
// window between the pre-resolution and the apply transaction fails the apply
// closed at the in-snapshot re-resolution (coordinator pin 3) with zero
// writes — the backstop that holds even if a receipt was wrongly minted.
func atomicCopyPredecessorEnforcementAtApply(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	// (a) A first-environment target has no predecessor: the apply is
	// rejected 400 invalid_argument before any write (no source can ever be
	// permitted).
	forged := "r1_" + strings.Repeat("z", 43)
	cmd := translations.CopyApplyCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "dev",
		SourceContentRevision: "1",
		TargetContentRevision: "1",
		StructureRevision:     "1",
		ChangeSetHash:         "sha256:" + strings.Repeat("0", 64),
		ReceiptToken:          forged,
		IdempotencyKey:        ctx.NextULID().String(),
	}
	before := fixture.snapshotContent(t, ctx, application.ID)
	err := fixture.copyApplyErr(actor, cmd)
	requireServiceError(t, err, 400, translations.CodeInvalidArgument, "first-environment apply")
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (b) An unknown target: 404 environment_not_found, zero writes.
	cmd.TargetEnvironmentSlug = "nope"
	cmd.IdempotencyKey = ctx.NextULID().String()
	err = fixture.copyApplyErr(actor, cmd)
	requireServiceError(t, err, 404, translations.CodeEnvironmentNotFound, "unknown-target apply")
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) The pin-3 backstop: a reorder committed inside the before-tx window
	// makes the proposed source stale; the in-snapshot re-resolution fails
	// the apply closed 409 copy_predecessor_changed with zero writes.
	if _, err := fixture.crud.environments.Create(bg, application.ID, "staging", "Name staging"); err != nil {
		t.Fatalf("create staging: %v", err)
	}
	reordered := false
	hookFixture := newP4_006Fixture(t, ctx, p4_006Hooks{
		beforeTx: func(ctx context.Context) {
			if reordered {
				return
			}
			reordered = true
			// dev, staging, prod — staging becomes prod's predecessor.
			if err := fixture.crud.environments.Reorder(bg, application.ID, []string{"dev", "staging", "prod"}); err != nil {
				t.Errorf("hook reorder: %v", err)
			}
		},
	})
	preview := hookFixture.copyPreview(t, ctx, actor, "acme", "prod")
	if preview.Plan.SourceEnvironment != "dev" {
		t.Fatalf("preview source = %q, want dev", preview.Plan.SourceEnvironment)
	}
	before = hookFixture.snapshotContent(t, ctx, application.ID)
	applyCmd, body := copyApplyBody(t, preview)
	result := hookFixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, applyCmd, body)
	if result.Status != 409 || result.Code != translations.CodeCopyPredecessorChanged {
		t.Fatalf("reordered apply status = %d code %q, want 409 copy_predecessor_changed", result.Status, result.Code)
	}
	if !reordered {
		t.Fatal("the before-tx hook never fired — the reorder window was not exercised")
	}
	hookFixture.requireUnchanged(t, ctx, application.ID, before)
}

// atomicCopyFullMirrorEqualityAfterApply proves the happy path on both
// backends: the preview issues an applyPreviousCopy-bound receipt through
// PlanPreviousCopy (pin 1), the apply commits the full mirror in one
// transaction with REAL writes, and the target byte-exact equals the source
// including deletions and missing values — proven by INDEPENDENT verification
// reads plus a zero-delta fresh diff — with the target content revision
// advanced exactly once and exactly ONE environment-replaced event committed.
func atomicCopyFullMirrorEqualityAfterApply(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	if preview.Receipt.Record.Binding.Operation != receipts.OperationApplyPreviousCopy {
		t.Fatalf("receipt operation = %q, want applyPreviousCopy", preview.Receipt.Record.Binding.Operation)
	}
	if preview.Receipt.Record.Binding.SourceEnvironment != "dev" {
		t.Fatalf("receipt source = %q, want dev (the resolved immediate predecessor)", preview.Receipt.Record.Binding.SourceEnvironment)
	}

	cmd, body := copyApplyBody(t, preview)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, cmd, body)
	if result.Status != 200 {
		t.Fatalf("apply status = %d code %q, want 200 (summary %s)", result.Status, result.Code, result.Summary)
	}
	if result.Result.Noop {
		t.Fatal("apply result noop = true, want a real mirror")
	}
	if result.Result.OutboxSequence != 1 {
		t.Errorf("outbox sequence = %d, want 1 (the first event on the application stream)", result.Result.OutboxSequence)
	}

	// Full-mirror equality through INDEPENDENT verification reads: the
	// target's keys and values byte-exact equal the source's.
	sourceValues := fixture.readEnvValues(t, application.ID, "dev")
	targetValues := fixture.readEnvValues(t, application.ID, "prod")
	if len(sourceValues) != len(targetValues) {
		t.Fatalf("value counts: source %d target %d, want byte-exact equality", len(sourceValues), len(targetValues))
	}
	for cell, text := range sourceValues {
		if targetValues[cell] != text {
			t.Errorf("cell %s: target %q, want source %q", cell, targetValues[cell], text)
		}
	}
	sourceKeys := fixture.readEnvKeys(t, application.ID, "dev")
	targetKeys := fixture.readEnvKeys(t, application.ID, "prod")
	if len(sourceKeys) != len(targetKeys) {
		t.Fatalf("key counts: source %d target %d", len(sourceKeys), len(targetKeys))
	}
	for key := range sourceKeys {
		if !targetKeys[key] {
			t.Errorf("key %s missing from target after apply", key)
		}
	}
	// Deletion propagation: the prod-only key and the prod-only value are
	// gone; creation propagation: the dev-only key exists.
	if targetKeys["admin/legacy"] {
		t.Error("prod-only key admin/legacy survived the mirror (deletion not propagated)")
	}
	if !targetKeys["app/bye"] {
		t.Error("dev-only key app/bye missing from target (creation not propagated)")
	}
	if _, ok := targetValues["admin/shared/de"]; ok {
		t.Error("prod-only value admin/shared/de survived (missing-value propagation failed)")
	}

	// A fresh directional diff over the post-apply state has ZERO deltas.
	diff, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments: %v", err)
	}
	if diff.Result.CreatedKeys != 0 || diff.Result.ModifiedKeys != 0 || diff.Result.DeletedKeys != 0 ||
		diff.Result.CreatedValues != 0 || diff.Result.ModifiedValues != 0 || diff.Result.DeletedValues != 0 {
		t.Errorf("fresh diff after apply = %+v, want zero deltas", diff.Result)
	}

	// The target content revision advanced exactly once; the source's did
	// not move; the apply response carries the post-apply vector.
	devRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, application.ID, "dev")
	if err != nil {
		t.Fatalf("dev revision: %v", err)
	}
	prodRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, application.ID, "prod")
	if err != nil {
		t.Fatalf("prod revision: %v", err)
	}
	wantProd := mustParseConformanceRevision(t, preview.Plan.TargetVector.ContentRevision) + 1
	if prodRevision != wantProd {
		t.Errorf("prod content revision = %d, want %d (pre-apply + 1)", prodRevision, wantProd)
	}
	if want := mustParseConformanceRevision(t, preview.Plan.SourceVector.ContentRevision); devRevision != want {
		t.Errorf("dev content revision = %d, want %d (unchanged)", devRevision, want)
	}
	if result.Result.TargetVector.ContentRevision != formatConformanceRevision(prodRevision) {
		t.Errorf("apply response target vector = %s, want the post-apply revision %d",
			result.Result.TargetVector.ContentRevision, prodRevision)
	}

	// Exactly ONE durable environment-replaced event, readable back through
	// the outbox reader.
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 1 {
		t.Fatalf("outbox events = %d, want exactly 1", len(events))
	}
	if events[0].Type != translations.EventTypeEnvironmentReplaced {
		t.Errorf("event type = %q, want %q", events[0].Type, translations.EventTypeEnvironmentReplaced)
	}
}

// atomicCopyStaleTamperedUnauthorizedWriteNothing proves the fail-closed
// rejection matrix on both backends: a concurrent target edit between preview
// and apply, tampered body declarations, and a caller lacking the AUTH-003
// copy grant each write NOTHING (zero row deltas across content rows,
// revisions, outbox events, and receipt rows).
func atomicCopyStaleTamperedUnauthorizedWriteNothing(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	// (a) A concurrent target edit between preview and apply invalidates the
	// reviewed basis: recorded 409 receipt_stale, zero writes.
	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "hello", "en", "Concurrent edit"); err != nil {
		t.Fatalf("concurrent edit: %v", err)
	}
	before := fixture.snapshotContent(t, ctx, application.ID)
	cmd, body := copyApplyBody(t, preview)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, cmd, body)
	if result.Status != 409 || result.Code != "receipt_stale" {
		t.Fatalf("stale apply status = %d code %q, want 409 receipt_stale", result.Status, result.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (b) Tampered body declarations under a fresh key: the change-set hash
	// no longer matches the current state — recorded 409
	// receipt_hash_mismatch, zero writes. The tampered body bytes are
	// re-hashed so this is a first execution, not a replay.
	preview2 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	tamperedRaw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": preview2.Plan.SourceVector.ContentRevision,
		"targetContentRevision": preview2.Plan.TargetVector.ContentRevision,
		"structureRevision":     preview2.Plan.TargetVector.StructureRevision,
		"changeSetHash":         "sha256:" + strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatalf("marshal tampered body: %v", err)
	}
	tamperedSHA256, err := idempotency.HashCanonicalJSONBody(tamperedRaw)
	if err != nil {
		t.Fatalf("hash tampered body: %v", err)
	}
	before = fixture.snapshotContent(t, ctx, application.ID)
	tamperedCmd, _ := copyApplyBody(t, preview2)
	tamperedCmd.ChangeSetHash = "sha256:" + strings.Repeat("0", 64)
	tamperedBody := idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: tamperedSHA256,
	}
	result2 := fixture.copyApply(t, ctx, actor, "acme", "prod", preview2.Receipt.Token, tamperedCmd, tamperedBody)
	if result2.Status != 409 || result2.Code != "receipt_hash_mismatch" {
		t.Fatalf("tampered apply status = %d code %q, want 409 receipt_hash_mismatch", result2.Status, result2.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) An unauthorized caller (content.read but no environment.copy):
	// the pre-primitive AUTH-003 copy-row gate denies 403 permission_denied,
	// UNRECORDED (no idempotency record), zero writes.
	other := fixture.crud.createUser(t, "reader@example.test")
	fixture.crud.grant(t, application.ID, other.ID, string(domain.ScopeContentRead))
	otherActor := actorFor(other)
	preview3 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	recordsBefore := countRows(t, ctx, "idempotency_records")
	before = fixture.snapshotContent(t, ctx, application.ID)
	cmd3, body3 := copyApplyBody(t, preview3)
	cmd3.ApplicationSlug = "acme"
	cmd3.TargetEnvironmentSlug = "prod"
	cmd3.ReceiptToken = preview3.Receipt.Token
	cmd3.Body = body3
	cmd3.IdempotencyKey = ctx.NextULID().String()
	err = fixture.copyApplyErr(otherActor, cmd3)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "unauthorized apply")
	fixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records = %d, want %d (the denied apply is unrecorded)", got, recordsBefore)
	}
}

// atomicCopyReceiptAttacksRejected proves the receipt-attack matrix on both
// backends: a forged token, an expired receipt, a wrong-operation receipt,
// and a wrong-scope (cross-application) receipt each reject with their exact
// registered classification and write NOTHING.
func atomicCopyReceiptAttacksRejected(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	// (a) A forged token: 400 invalid_receipt, zero writes.
	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	before := fixture.snapshotContent(t, ctx, application.ID)
	cmd, body := copyApplyBody(t, preview)
	forged := "r1_" + strings.Repeat("z", 43)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", forged, cmd, body)
	if result.Status != 400 || result.Code != "invalid_receipt" {
		t.Fatalf("forged apply status = %d code %q, want 400 invalid_receipt", result.Status, result.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (b) An expired receipt under a fresh key: 409 receipt_expired, zero
	// writes. The manual clock advances past the fixed 900-second validity.
	preview2 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	ctx.Clock.Advance(901 * time.Second)
	before = fixture.snapshotContent(t, ctx, application.ID)
	cmd2, body2 := copyApplyBody(t, preview2)
	result2 := fixture.copyApply(t, ctx, actor, "acme", "prod", preview2.Receipt.Token, cmd2, body2)
	if result2.Status != 409 || result2.Code != "receipt_expired" {
		t.Fatalf("expired apply status = %d code %q, want 409 receipt_expired", result2.Status, result2.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) A wrong-operation receipt (a diff-review receipt presented to the
	// copy apply): 409 receipt_stale, zero writes. The body declarations come
	// from a fresh copy preview so the declaration gate passes and the
	// receipt binding check itself rejects.
	diffPreview, err := fixture.service.PreviewDiff(bg, actor, translations.PreviewDiffCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("PreviewDiff: %v", err)
	}
	preview3 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	before = fixture.snapshotContent(t, ctx, application.ID)
	cmd3, body3 := copyApplyBody(t, preview3)
	result3 := fixture.copyApply(t, ctx, actor, "acme", "prod", diffPreview.Receipt.Token, cmd3, body3)
	if result3.Status != 409 || result3.Code != "receipt_stale" {
		t.Fatalf("cross-flow apply status = %d code %q, want 409 receipt_stale", result3.Status, result3.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (d) A wrong-scope receipt (bound to another application) presented to
	// this application's apply: 409 receipt_stale, zero writes. The body
	// declarations come from THIS application's fresh preview so the
	// receipt's application binding is what rejects.
	otherApp := fixture.crud.createApplication(t, "other")
	fixture.crud.buildStructure(t, otherApp.ID)
	fixture.grantCopyScope(t, otherApp.ID, actorSubjectID(t, actor))
	fixture.seedCopyContent(t, otherApp.ID)
	otherPreview := fixture.copyPreview(t, ctx, actor, "other", "prod")
	preview4 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	before = fixture.snapshotContent(t, ctx, application.ID)
	cmd4, body4 := copyApplyBody(t, preview4)
	result4 := fixture.copyApply(t, ctx, actor, "acme", "prod", otherPreview.Receipt.Token, cmd4, body4)
	if result4.Status != 409 || result4.Code != "receipt_stale" {
		t.Fatalf("wrong-scope apply status = %d code %q, want 409 receipt_stale", result4.Status, result4.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)
}

// atomicCopyAuthorizationRevocationBetweenPreviewAndApply proves coordinator
// pin 5 on both backends: a permission revocation between preview and apply
// fails the apply with ZERO writes — both at the pre-primitive gate
// (unrecorded 403, no idempotency record) and at the in-transaction
// revalidation (recorded 403, proven via the before-tx hook that commits the
// revocation in the window between the pre-primitive check and the apply
// transaction) — with a positive control that the same apply succeeds while
// the grant holds.
func atomicCopyAuthorizationRevocationBetweenPreviewAndApply(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, user, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	// (a) Revocation before the apply request: the pre-primitive AUTH-003
	// copy-row gate denies 403, unrecorded, zero writes.
	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	fixture.revokeCopyScope(t, application.ID, user.ID)
	recordsBefore := countRows(t, ctx, "idempotency_records")
	before := fixture.snapshotContent(t, ctx, application.ID)
	cmd, body := copyApplyBody(t, preview)
	cmd.ApplicationSlug = "acme"
	cmd.TargetEnvironmentSlug = "prod"
	cmd.ReceiptToken = preview.Receipt.Token
	cmd.Body = body
	cmd.IdempotencyKey = ctx.NextULID().String()
	err := fixture.copyApplyErr(actor, cmd)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "revoked apply")
	fixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records = %d, want %d (the denied apply is unrecorded)", got, recordsBefore)
	}

	// (b) The in-transaction revalidation (pin 5): the grant is restored,
	// then revoked INSIDE the window between the pre-primitive check and the
	// apply transaction via the before-tx hook — the in-tx cache-less engine
	// reads the fresh revoked state through the tx and the apply ABORTS
	// WITHOUT RECORDING (fix round ruling G-2, ADR-0055): a FRESH 403 error,
	// zero writes, and NO durable idempotency record — the registered replay
	// contract forbids recording 403 (recordableStatuses excludes it;
	// freshStructuredErrorOnlyCodes includes permission_denied).
	fixture.grantEnvironmentCopyScope(t, application.ID, user.ID)
	revoked := false
	hookFixture := newP4_006Fixture(t, ctx, p4_006Hooks{
		beforeTx: func(ctx context.Context) {
			if revoked {
				return
			}
			revoked = true
			if err := fixture.crud.grants.Revoke(bg, application.ID, user.ID, domain.ScopeEnvironmentCopy); err != nil {
				t.Errorf("hook revoke: %v", err)
			}
		},
	})
	preview2 := hookFixture.copyPreview(t, ctx, actor, "acme", "prod")
	before = hookFixture.snapshotContent(t, ctx, application.ID)
	recordsBefore = countRows(t, ctx, "idempotency_records")
	cmd2, body2 := copyApplyBody(t, preview2)
	cmd2.ApplicationSlug = "acme"
	cmd2.TargetEnvironmentSlug = "prod"
	cmd2.ReceiptToken = preview2.Receipt.Token
	cmd2.Body = body2
	cmd2.IdempotencyKey = ctx.NextULID().String()
	// The in-tx revoked apply: a FRESH 403 error — not a recorded outcome —
	// with zero writes and no durable record.
	err = hookFixture.copyApplyErr(actor, cmd2)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "in-tx revoked apply")
	if !revoked {
		t.Fatal("the before-tx hook never fired — the in-tx revalidation window was not exercised")
	}
	hookFixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records = %d, want %d (the aborted in-tx denial left no durable record)", got, recordsBefore)
	}

	// Same-key retry while still revoked: a FRESH 403 again — the
	// pre-primitive gate denies before the primitive, nothing is recorded,
	// and nothing replays.
	err = hookFixture.copyApplyErr(actor, cmd2)
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "revoked same-key retry")
	hookFixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records after the revoked retry = %d, want %d (still unrecorded)", got, recordsBefore)
	}

	// Same-key retry after re-grant: a FRESH EXECUTION — not a replayed 403.
	// The aborted attempt left no durable record, so the retry re-elects and
	// executes; the outbox event count is the execution counter.
	fixture.grantEnvironmentCopyScope(t, application.ID, user.ID)
	eventsBefore := countRows(t, ctx, "outbox_events")
	result2, err := hookFixture.service.ApplyPreviousCopy(bg, actor, cmd2)
	if err != nil {
		t.Fatalf("re-granted same-key retry: %v", err)
	}
	if result2.Status != 200 || result2.Replayed {
		t.Fatalf("re-granted same-key retry status = %d replayed = %v, want a fresh 200 execution (not a replayed 403)", result2.Status, result2.Replayed)
	}
	if got := countRows(t, ctx, "outbox_events"); got != eventsBefore+1 {
		t.Fatalf("outbox events after the re-granted retry = %d, want %d (exactly one fresh execution)", got, eventsBefore+1)
	}

	// (c) Positive control: with the grant in place (restored by case (b)'s
	// re-grant), a fresh apply succeeds.
	preview3 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd3, body3 := copyApplyBody(t, preview3)
	result3 := fixture.copyApply(t, ctx, actor, "acme", "prod", preview3.Receipt.Token, cmd3, body3)
	if result3.Status != 200 {
		t.Fatalf("positive-control apply status = %d code %q, want 200", result3.Status, result3.Code)
	}
}

// atomicCopyConcurrentEditInvalidatesApply proves the concurrent-edit
// invalidation on both backends, barrier-synchronized with no wall-clock
// pacing: a second goroutine commits a REAL domain edit inside the apply's
// phase-B COMPUTE window (released by the after-snapshot-read hook, which
// fires after the snapshot read transaction commits and before the O(K×L)
// computation, and awaited by it), and the phase-C bound-revision
// revalidation fails the apply closed with zero writes — the G-1 soundness
// homework case: NEVER a torn or lost write.
func atomicCopyConcurrentEditInvalidatesApply(t *testing.T, ctx *Context) {
	bg := context.Background()
	proceed := make(chan struct{})
	done := make(chan struct{})
	var editErr error
	hookFired := false

	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{
		afterSnapshotRead: func(ctx context.Context) {
			hookFired = true
			close(proceed) // release the editor goroutine
			<-done         // barrier: wait until the edit committed
		},
	})
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	receiptsBefore := countRows(t, ctx, "receipt_records")

	// The editor goroutine commits a real concurrent target edit the moment
	// the apply enters its compute window (the phase-B snapshot has already
	// committed, so the edit lands AFTER the plan's snapshot — exactly the
	// window the phase-C revalidation exists for).
	go func() {
		<-proceed
		_, editErr = fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "hello", "en", "Barrier edit")
		close(done)
	}()

	cmd, body := copyApplyBody(t, preview)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, cmd, body)
	if editErr != nil {
		t.Fatalf("concurrent edit: %v", editErr)
	}
	if !hookFired {
		t.Fatal("the after-snapshot-read hook never fired — the compute window was not exercised")
	}
	// The phase-C revalidation sees the edit (the target content revision
	// advanced past the plan's bound revision): a recorded 409
	// receipt_stale. The ONLY state change across the whole apply is the
	// editor's own commit: the prod revision advanced exactly once (the
	// edit's), the target still holds the editor's text rather than the
	// mirrored source text, and no outbox event or receipt consumption
	// appeared.
	if result.Status != 409 || result.Code != "receipt_stale" {
		t.Fatalf("concurrent-edit apply status = %d code %q, want 409 receipt_stale", result.Status, result.Code)
	}
	prodRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, application.ID, "prod")
	if err != nil {
		t.Fatalf("prod revision: %v", err)
	}
	if want := mustParseConformanceRevision(t, preview.Plan.TargetVector.ContentRevision) + 1; prodRevision != want {
		t.Errorf("prod revision = %d, want %d (only the concurrent edit advanced it)", prodRevision, want)
	}
	devRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, application.ID, "dev")
	if err != nil {
		t.Fatalf("dev revision: %v", err)
	}
	if want := mustParseConformanceRevision(t, preview.Plan.SourceVector.ContentRevision); devRevision != want {
		t.Errorf("dev revision = %d, want %d (unchanged)", devRevision, want)
	}
	targetValues := fixture.readEnvValues(t, application.ID, "prod")
	if got := targetValues["app/hello/en"]; got != "Barrier edit" {
		t.Errorf("prod cell app/hello/en = %q, want the concurrent edit %q (the rejected apply wrote nothing)", got, "Barrier edit")
	}
	if got := countRows(t, ctx, "outbox_events"); got != 0 {
		t.Errorf("outbox events = %d, want 0 (no orphan event from the rejected apply)", got)
	}
	if got := countRows(t, ctx, "receipt_records"); got != receiptsBefore {
		t.Errorf("receipt rows = %d, want %d (the rejected apply consumed nothing)", got, receiptsBefore)
	}
}

// atomicCopySameKeyReplayPayloadMismatchExpiry proves the API-008 semantics
// of the apply flow on both backends with execution counters: a same-key
// same-payload retry replays the original status and byte-identical summary
// WITHOUT re-execution (the outbox event count proves it), a same-key
// different-payload retry is 409 idempotency_payload_mismatch, and an expired
// key is 410 idempotency_key_expired without re-execution.
func atomicCopySameKeyReplayPayloadMismatchExpiry(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd, body := copyApplyBody(t, preview)
	cmd.ApplicationSlug = "acme"
	cmd.TargetEnvironmentSlug = "prod"
	cmd.ReceiptToken = preview.Receipt.Token
	cmd.Body = body
	key := ctx.NextULID().String()
	cmd.IdempotencyKey = key

	first, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if first.Status != 200 || first.Replayed {
		t.Fatalf("first apply status = %d replayed = %v, want 200 first execution", first.Status, first.Replayed)
	}
	eventsAfterFirst := countRows(t, ctx, "outbox_events")

	// Same key, same payload: replay — no re-execution (the outbox event
	// count is the execution counter), the original status and byte-identical
	// summary.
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
	if got := countRows(t, ctx, "outbox_events"); got != eventsAfterFirst {
		t.Errorf("outbox events after replay = %d, want %d (no re-execution)", got, eventsAfterFirst)
	}

	// Same key, same body bytes, DIFFERENT valid receipt token: 409
	// idempotency_payload_mismatch (fix round ruling G-5, lesson 9 hash
	// fidelity). The API-008 payload hash binds the EXACT X-I18N-Receipt wire
	// value, so a different token under a constant key and constant body must
	// NOT replay the original 200 — it is a different payload. The second
	// token comes from a real second preview (a valid capability, not a
	// forged string), and the outbox event count is the execution counter.
	preview2 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	if preview2.Receipt.Token == preview.Receipt.Token {
		t.Fatal("second preview issued the same receipt token — the token-variation case would be vacuous")
	}
	tokenVaried := cmd
	tokenVaried.ReceiptToken = preview2.Receipt.Token
	_, err = fixture.service.ApplyPreviousCopy(bg, actor, tokenVaried)
	var idemErr *idempotency.Error
	if !errors.As(err, &idemErr) || idemErr.Status != 409 || idemErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("token-varied retry error = %v, want 409 idempotency_payload_mismatch (the exact receipt value is in the payload hash)", err)
	}
	if got := countRows(t, ctx, "outbox_events"); got != eventsAfterFirst {
		t.Errorf("outbox events after the token-varied retry = %d, want %d (no re-execution)", got, eventsAfterFirst)
	}

	// Same key, different payload: 409 idempotency_payload_mismatch. The
	// payload hash binds the canonical body BYTES plus the exact receipt
	// value, so the mismatched retry carries different body bytes.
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
	mismatched.Body = idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: mismatchedSHA256,
	}
	_, err = fixture.service.ApplyPreviousCopy(bg, actor, mismatched)
	if !errors.As(err, &idemErr) || idemErr.Status != 409 || idemErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("mismatched retry error = %v, want 409 idempotency_payload_mismatch", err)
	}

	// Expired key: 410 idempotency_key_expired without re-execution. The
	// default retention is 400 days; advance the manual clock past the key's
	// expiry derived from its ULID timestamp.
	ctx.Clock.Advance(401 * 24 * time.Hour)
	_, err = fixture.service.ApplyPreviousCopy(bg, actor, cmd)
	if !errors.As(err, &idemErr) || idemErr.Status != 410 || idemErr.Code != "idempotency_key_expired" {
		t.Fatalf("expired key error = %v, want 410 idempotency_key_expired", err)
	}
	if got := countRows(t, ctx, "outbox_events"); got != eventsAfterFirst {
		t.Errorf("outbox events after the expired-key retry = %d, want %d (no re-execution)", got, eventsAfterFirst)
	}
}

// atomicCopyNoopApplyEmitsExactlyOneNoopEvent proves the addendum §3 no-op
// rule on both backends: when the target already equals the source, the apply
// commits zero content writes, advances no content revision, and still emits
// EXACTLY ONE environment-replaced event with noop:true, ZERO change counts
// (all seven, including the missingValues state count), and unchanged
// revisions on an advanced sequence.
func atomicCopyNoopApplyEmitsExactlyOneNoopEvent(t *testing.T, ctx *Context) {
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	bg := context.Background()
	application, _, actor := fixture.setupCopyApp(t, "acme")
	// Identical content on both sides.
	for _, env := range []string{"dev", "prod"} {
		if _, err := fixture.crud.translations.PutValue(bg, application.ID, env, "app", "hello", "en", "Hello"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
	}

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd, body := copyApplyBody(t, preview)
	before := fixture.snapshotContent(t, ctx, application.ID)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, cmd, body)
	if result.Status != 200 {
		t.Fatalf("apply status = %d code %q, want 200", result.Status, result.Code)
	}
	if !result.Result.Noop {
		t.Fatal("apply result noop = false, want true for an identical mirror")
	}
	// Zero content writes and no revision advance.
	after := fixture.snapshotContent(t, ctx, application.ID)
	if after.keys != before.keys || after.values != before.values {
		t.Fatalf("noop apply changed content rows: before %+v after %+v", before, after)
	}
	if after.prodRevision != before.prodRevision || after.devRevision != before.devRevision {
		t.Fatalf("noop apply advanced a content revision: before %+v after %+v", before, after)
	}
	// The outcome carries zero change counts (addendum §3, decision D-19).
	counts := result.Result.ChangeCounts
	if counts.CreatedKeys != 0 || counts.ModifiedKeys != 0 || counts.DeletedKeys != 0 ||
		counts.CreatedValues != 0 || counts.ModifiedValues != 0 || counts.DeletedValues != 0 || counts.MissingValues != 0 {
		t.Errorf("noop outcome change counts = %+v, want all zero", counts)
	}
	// Exactly ONE event, noop:true, zero counts, unchanged revisions,
	// advanced sequence.
	events := fixture.readStream(t, "acme", 0, 10)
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
	changeCounts, ok := payload["changeCounts"].(map[string]any)
	if !ok {
		t.Fatalf("event payload changeCounts = %v, want an object", payload["changeCounts"])
	}
	for name, value := range changeCounts {
		if value != float64(0) {
			t.Errorf("event payload changeCounts.%s = %v, want 0", name, value)
		}
	}
	if len(changeCounts) != 7 {
		t.Errorf("event payload changeCounts has %d keys, want the 7 common-v1 counts", len(changeCounts))
	}
	if payload["targetContentRevision"] != preview.Plan.TargetVector.ContentRevision {
		t.Errorf("event payload targetContentRevision = %v, want the unchanged %s",
			payload["targetContentRevision"], preview.Plan.TargetVector.ContentRevision)
	}
	if events[0].Sequence != 1 {
		t.Errorf("event sequence = %d, want 1 (advanced on the noop apply)", events[0].Sequence)
	}
}

// atomicCopyFailureInjectionRollsBack proves the DFF-005/RT-003
// all-or-nothing rule on both backends: a failure injected mid-apply (after
// the staged mirror writes, before the outbox append) rolls the whole
// transaction back — no partial mirror, no orphan outbox event, no consumed
// receipt, no revision advance — and a fresh-key retry with the same receipt
// then succeeds, proving the consumption mark rolled back with everything
// else.
func atomicCopyFailureInjectionRollsBack(t *testing.T, ctx *Context) {
	bg := context.Background()
	injected := errors.New("injected mid-apply failure")
	fired := false
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{
		afterWrites: func(ctx context.Context) error {
			if fired {
				return nil
			}
			fired = true
			return injected
		},
	})
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	before := fixture.snapshotContent(t, ctx, application.ID)
	cmd, body := copyApplyBody(t, preview)
	cmd.ApplicationSlug = "acme"
	cmd.TargetEnvironmentSlug = "prod"
	cmd.ReceiptToken = preview.Receipt.Token
	cmd.Body = body
	cmd.IdempotencyKey = ctx.NextULID().String()
	_, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
	if !errors.Is(err, injected) && !strings.Contains(err.Error(), "injected mid-apply failure") {
		t.Fatalf("apply error = %v, want the injected failure (recovery)", err)
	}
	if !fired {
		t.Fatal("the after-writes hook never fired — the mid-apply window was not exercised")
	}
	// No partial mirror, no orphan event, no revision advance. The receipt
	// consumption rolled back too.
	after := fixture.snapshotContent(t, ctx, application.ID)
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

	// A fresh-key retry with the same receipt now succeeds (the hook is
	// one-shot), proving the consumption mark rolled back with the rest.
	retryCmd, retryBody := copyApplyBody(t, preview)
	retry := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, retryCmd, retryBody)
	if retry.Status != 200 {
		t.Fatalf("fresh-key retry status = %d code %q, want 200 (the rolled-back receipt was not burned)", retry.Status, retry.Code)
	}
	sourceValues := fixture.readEnvValues(t, application.ID, "dev")
	targetValues := fixture.readEnvValues(t, application.ID, "prod")
	if len(sourceValues) != len(targetValues) {
		t.Fatalf("post-retry value counts: source %d target %d, want byte-exact equality", len(sourceValues), len(targetValues))
	}
	for cell, text := range sourceValues {
		if targetValues[cell] != text {
			t.Errorf("post-retry cell %s: target %q, want source %q", cell, targetValues[cell], text)
		}
	}
}

// atomicCopyRoutesHTTPWireContract drives the two mounted copy routes through
// the full authenticated HTTP stack on both backends (lesson 6: production
// wiring is part of the task — a service that 500s in the real server is a
// failed task even when service-level tests pass): the strict-decode
// rejection before any gate writes no idempotency record, the preview route
// answers the registered copy-preview document with the opaque receipt, the
// apply route answers the mutation-result envelope and commits the mirror,
// a same-key preview retry answers the idempotent-replay envelope WITHOUT the
// raw receipt token, and a wrong media type on apply is 415.
func atomicCopyRoutesHTTPWireContract(t *testing.T, ctx *Context) {
	fixture := newP4_006HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := store.PutValue(bg, app.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	put("dev", "app", "hello", "en", "Hello")
	put("prod", "app", "hello", "en", "Hello old")

	// The current review basis via the read-only planner.
	plan, err := fixture.service.PlanPreviousCopy(bg, fixture.actor, translations.CopyPlanCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("PlanPreviousCopy: %v", err)
	}

	previewPath := "/v1/applications/acme/environments/prod/copy-previous:preview"
	applyPath := "/v1/applications/acme/environments/prod/copy-previous:apply"

	// (a) Strict-decode rejection BEFORE any gate and before the idempotency
	// lookup: a schema-invalid preview body (a required field missing) is
	// 400 validation_failed and writes NO idempotency record.
	recordsBefore := countRows(t, ctx, "idempotency_records")
	badBody, err := canonical.Marshal(canonical.Object{
		"sourceContentRevision": plan.SourceVector.ContentRevision,
	})
	if err != nil {
		t.Fatalf("marshal bad body: %v", err)
	}
	recorder := doRequest(t, fixture.handler, http.MethodPost, previewPath, string(badBody),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String())))
	requireAPIError(t, recorder, 400, "validation_failed")
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records = %d, want %d (the strict-decode rejection writes nothing)", got, recordsBefore)
	}

	// (b) The preview route: 200 with the registered copy-preview document
	// carrying the opaque receipt.
	previewBody, err := canonical.Marshal(canonical.Object{
		"sourceContentRevision": plan.SourceVector.ContentRevision,
		"targetContentRevision": plan.TargetVector.ContentRevision,
		"structureRevision":     plan.TargetVector.StructureRevision,
	})
	if err != nil {
		t.Fatalf("marshal preview body: %v", err)
	}
	previewKey := ctx.NextULID().String()
	previewHeaders := mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(previewKey))
	recorder = doRequest(t, fixture.handler, http.MethodPost, previewPath, string(previewBody), previewHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	document := decodeCanonical(t, recorder)
	if document["kind"] != "copy-preview" {
		t.Errorf("preview kind = %v, want copy-preview", document["kind"])
	}
	token, ok := document["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("preview receipt = %v, want a non-empty opaque token", document["receipt"])
	}
	if document["changeSetHash"] != plan.ChangeSetHash {
		t.Errorf("preview changeSetHash = %v, want %s", document["changeSetHash"], plan.ChangeSetHash)
	}

	// (c) A same-key same-payload preview retry over HTTP: the
	// idempotent-replay envelope with the original status and NEVER the raw
	// receipt token (API-008 redaction at the wire).
	recorder = doRequest(t, fixture.handler, http.MethodPost, previewPath, string(previewBody), previewHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview replay status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	replay := decodeCanonical(t, recorder)
	if replay["kind"] != "idempotent-replay" {
		t.Errorf("preview replay kind = %v, want idempotent-replay", replay["kind"])
	}
	if replay["originalStatus"] != float64(200) {
		t.Errorf("preview replay originalStatus = %v, want 200", replay["originalStatus"])
	}
	if strings.Contains(recorder.Body.String(), token) {
		t.Errorf("preview replay leaked the raw receipt token in the response body")
	}

	// (d) The apply route: 200 mutation-result envelope; the mirror commits.
	applyRaw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": plan.SourceVector.ContentRevision,
		"targetContentRevision": plan.TargetVector.ContentRevision,
		"structureRevision":     plan.TargetVector.StructureRevision,
		"changeSetHash":         plan.ChangeSetHash,
	})
	if err != nil {
		t.Fatalf("marshal apply body: %v", err)
	}
	applyHeaders := mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), map[string]string{
		"Content-Type":   "application/vnd.i18n.canonical+json;schema=1",
		"X-I18N-Receipt": token,
	})
	recorder = doRequest(t, fixture.handler, http.MethodPost, applyPath, string(applyRaw), applyHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("apply status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	applied := decodeCanonical(t, recorder)
	if applied["kind"] != "mutation-result" {
		t.Errorf("apply kind = %v, want mutation-result", applied["kind"])
	}
	if applied["operation"] != "applyPreviousCopy" {
		t.Errorf("apply operation = %v, want applyPreviousCopy", applied["operation"])
	}
	// The mirror committed: an independent read shows the source text won.
	values, err := store.ListSnapshotValues(bg, app.ID, "prod", nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(prod): %v", err)
	}
	found := false
	for _, value := range values {
		if value.NamespaceSlug == "app" && value.Key == "hello" && value.Locale == "en" {
			found = true
			if value.Value != "Hello" {
				t.Errorf("prod app/hello/en = %q, want the mirrored %q", value.Value, "Hello")
			}
		}
	}
	if !found {
		t.Errorf("prod app/hello/en missing after the HTTP apply")
	}

	// (e) A wrong media type on apply: 415 unsupported_media_type.
	recorder = doRequest(t, fixture.handler, http.MethodPost, applyPath, string(applyRaw),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), map[string]string{
			"Content-Type":   "application/json",
			"X-I18N-Receipt": token,
		}))
	requireAPIError(t, recorder, 415, "unsupported_media_type")
}

// ---- small helpers ----

// mustParseConformanceRevision parses a decimal revision string.
func mustParseConformanceRevision(t *testing.T, raw string) int64 {
	t.Helper()
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("parse revision %q: %v", raw, err)
	}
	return value
}

// formatConformanceRevision formats an int64 as a decimal string.
func formatConformanceRevision(value int64) string {
	return strconv.FormatInt(value, 10)
}

// actorSubjectID returns the user ID of one service actor.
func actorSubjectID(t *testing.T, actor translations.Actor) string {
	t.Helper()
	if actor.Subject.Kind != authz.SubjectUser {
		t.Fatalf("actor subject kind = %q, want user", actor.Subject.Kind)
	}
	return actor.Subject.ID
}
