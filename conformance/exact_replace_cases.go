package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/translations"
)

// errInjectedMidApply is the inner cause of the M-8b failure injection.
var errInjectedMidApply = errors.New("injected mid-apply failure")

// This file holds the remaining P4-007 exact_replace golden-matrix cases:
// stale revision and hash mismatch rollbacks, the API-008 replay/mismatch/
// expiry semantics with execution counters, the addendum §3 no-op event,
// mid-apply failure injection, barrier-synchronized concurrent-edit
// invalidation, and the bounded-memory large-payload evidence.

// exactReplaceStaleAndHashRollBack proves the DFF-004/DFF-007 staleness and
// hash rejections roll back with zero writes: a stale declared target content
// revision, a stale declared structure revision, a desired-payload hash
// mismatch (the apply presents a body that differs from the previewed one),
// and a change-set hash mismatch (the target moved between preview and
// apply) each reject with their exact registered classification and zero row
// deltas.
func exactReplaceStaleAndHashRollBack(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")

	// (a) Stale declared target content revision at PREVIEW: the payload
	// declares a revision that no longer matches → 409
	// exact_replace_snapshot_changed (wire revision_conflict), zero writes.
	staleContent := buildDesiredPayload(t, "acme", "prod", "999", structRev, goldenDesiredKeys())
	parsedStale := parsePayload(t, staleContent)
	before := fixture.snapshotContent(t, ctx, application.ID)
	previewResult, err := fixture.service.PreviewExactReplace(context.Background(), actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsedStale.Desired,
		Body:                  parsedStale.Body,
		DesiredPayloadHash:    parsedStale.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("stale-basis preview returned a fresh error, want a recorded outcome: %v", err)
	}
	if previewResult.Status != 409 || previewResult.Code != translations.CodeExactReplaceSnapshotChanged {
		t.Errorf("stale-basis preview = %d %q, want 409 %s", previewResult.Status, previewResult.Code, translations.CodeExactReplaceSnapshotChanged)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (b) Stale declared structure revision at apply (the registered golden
	// matrix case 6): an environment REORDER advanced the structure revision
	// after the payload was built — the locale and namespace sets are
	// unchanged, so the DFF-007 completeness re-verification still passes and
	// the structure staleness is what rejects (a namespace add would instead
	// make the payload incomplete, and completeness takes precedence per the
	// contract model — proven in the omitted-validation case).
	valid := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsedValid := parsePayload(t, valid)
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsedValid)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}
	if err := fixture.crud.environments.Reorder(context.Background(), application.ID, []string{"prod", "dev"}); err != nil {
		t.Fatalf("reorder environments: %v", err)
	}
	before = fixture.snapshotContent(t, ctx, application.ID)
	applyResult, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, ctx.NextULID().String(), parsedValid)
	if err != nil {
		t.Fatalf("stale-structure apply returned a fresh error, want a recorded outcome: %v", err)
	}
	// The structure revision moved, so the apply rejects with the registered
	// golden-matrix classification for a STRUCTURE revision mismatch:
	// recorded 409 receipt_stale with zero writes.
	if applyResult.Status != 409 || applyResult.Code != "receipt_stale" {
		t.Errorf("stale-structure apply = %d %q, want 409 receipt_stale", applyResult.Status, applyResult.Code)
	}
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) Desired-payload hash mismatch: preview body A, apply body B (a
	// different desired state) under body A's receipt → 409
	// receipt_hash_mismatch, zero writes.
	fixture2 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application2, _, actor2 := fixture2.setupExactReplaceApp(t, "acme2")
	fixture2.seedExactReplaceBefore(t, application2.ID)
	contentRev2, structRev2 := fixture2.currentBasis(t, application2.ID, "prod")
	bodyA := buildDesiredPayload(t, "acme2", "prod", contentRev2, structRev2, goldenDesiredKeys())
	parsedA := parsePayload(t, bodyA)
	previewA := fixture2.exactReplacePreview(t, ctx, actor2, "acme2", "prod", parsedA)
	if previewA.Status != 200 {
		t.Fatalf("preview A status = %d, want 200", previewA.Status)
	}
	// Body B: a different desired state (new-key carries different text).
	keysB := goldenDesiredKeys()
	keysB[3].vals["de"] = str("Anders")
	bodyB := buildDesiredPayload(t, "acme2", "prod", contentRev2, structRev2, keysB)
	parsedB := parsePayload(t, bodyB)
	before = fixture2.snapshotContent(t, ctx, application2.ID)
	applyB, err := fixture2.exactReplaceApplyWithKey(t, actor2, "acme2", "prod", previewA.Receipt.Token, ctx.NextULID().String(), parsedB)
	if err != nil {
		t.Fatalf("hash-mismatch apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if applyB.Status != 409 || applyB.Code != "receipt_hash_mismatch" {
		t.Errorf("payload-hash-mismatch apply = %d %q, want 409 receipt_hash_mismatch", applyB.Status, applyB.Code)
	}
	fixture2.requireUnchanged(t, ctx, application2.ID, before)

	// (d) Moved target between preview and apply (the registered golden
	// matrix stale_target_content_revision case): preview, then a concurrent
	// content edit advances the target content revision, then apply → the
	// declared basis is stale and the apply rejects with the registered
	// classification for a TARGET CONTENT revision mismatch — recorded 409
	// revision_conflict on the wire (the exact_replace_snapshot_changed
	// service code) — with zero writes. (This is NOT the change_set_hash_mismatch
	// matrix case — that case is made real in sub-case (e) below; the
	// pre-fix comment here overclaimed it.)
	fixture3 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application3, _, actor3 := fixture3.setupExactReplaceApp(t, "acme3")
	fixture3.seedExactReplaceBefore(t, application3.ID)
	contentRev3, structRev3 := fixture3.currentBasis(t, application3.ID, "prod")
	bodyC := buildDesiredPayload(t, "acme3", "prod", contentRev3, structRev3, goldenDesiredKeys())
	parsedC := parsePayload(t, bodyC)
	previewC := fixture3.exactReplacePreview(t, ctx, actor3, "acme3", "prod", parsedC)
	if previewC.Status != 200 {
		t.Fatalf("preview C status = %d, want 200", previewC.Status)
	}
	// A real concurrent edit on the target between preview and apply.
	if _, err := fixture3.crud.translations.PutValue(context.Background(), application3.ID, "prod", "app", "a.literal", "en", "Concurrent"); err != nil {
		t.Fatalf("concurrent PutValue: %v", err)
	}
	before = fixture3.snapshotContent(t, ctx, application3.ID)
	applyC, err := fixture3.exactReplaceApplyWithKey(t, actor3, "acme3", "prod", previewC.Receipt.Token, ctx.NextULID().String(), parsedC)
	if err != nil {
		t.Fatalf("moved-target apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if applyC.Status != 409 || applyC.Code != translations.CodeExactReplaceSnapshotChanged {
		t.Errorf("moved-target apply = %d %q, want 409 %s (wire revision_conflict)", applyC.Status, applyC.Code, translations.CodeExactReplaceSnapshotChanged)
	}
	fixture3.requireUnchanged(t, ctx, application3.ID, before)
	// The concurrent editor's text is intact (no torn or lost write).
	cells, _ := fixture3.readEnvCells(t, application3.ID, "prod")
	if cells["app/a.literal/en"] != "Concurrent" {
		t.Errorf("concurrent editor text = %q, want %q (intact)", cells["app/a.literal/en"], "Concurrent")
	}

	// (e) THE REAL change_set_hash_mismatch flow case (the registered golden
	// matrix case, fixed per ruling M-8a): preview a valid payload, then
	// TAMPER the stored receipt row's bound change-set hash (simulating a
	// forged/tampered receipt store row — the desired payload and every
	// revision are untouched, so neither the payload-hash check nor the
	// staleness checks can fire), then apply the SAME payload under the SAME
	// receipt → the recomputed change-set hash no longer matches the bound
	// one → recorded 409 receipt_hash_mismatch with zero writes and the
	// receipt NOT consumed.
	fixture4 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application4, _, actor4 := fixture4.setupExactReplaceApp(t, "acme4")
	fixture4.seedExactReplaceBefore(t, application4.ID)
	contentRev4, structRev4 := fixture4.currentBasis(t, application4.ID, "prod")
	bodyD := buildDesiredPayload(t, "acme4", "prod", contentRev4, structRev4, goldenDesiredKeys())
	parsedD := parsePayload(t, bodyD)
	previewD := fixture4.exactReplacePreview(t, ctx, actor4, "acme4", "prod", parsedD)
	if previewD.Status != 200 {
		t.Fatalf("preview D status = %d, want 200", previewD.Status)
	}
	// Tamper the stored binding: the change-set hash column of the receipt
	// row minted for this application (the token itself is stored hashed, so
	// the row is matched on its binding fields).
	if _, err := ctx.DB.ExecContext(context.Background(), ctx.Backend.Rebind(
		"UPDATE receipt_records SET change_set_hash = ? WHERE application_slug = ? AND operation = ?"),
		"sha256:"+strings.Repeat("0", 64), "acme4", "applyExactReplace"); err != nil {
		t.Fatalf("tamper receipt change-set hash: %v", err)
	}
	before = fixture4.snapshotContent(t, ctx, application4.ID)
	applyD, err := fixture4.exactReplaceApplyWithKey(t, actor4, "acme4", "prod", previewD.Receipt.Token, ctx.NextULID().String(), parsedD)
	if err != nil {
		t.Fatalf("tampered-change-set apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if applyD.Status != 409 || applyD.Code != "receipt_hash_mismatch" {
		t.Errorf("tampered-change-set apply = %d %q, want 409 receipt_hash_mismatch", applyD.Status, applyD.Code)
	}
	fixture4.requireUnchanged(t, ctx, application4.ID, before)
	// The tampered receipt was NOT consumed by the rejected apply.
	recordD, lerrD := fixture4.receipts.Lookup(context.Background(), previewD.Receipt.Token)
	if lerrD != nil {
		t.Fatalf("Lookup(receipt D): %v", lerrD)
	}
	if recordD == nil || recordD.ConsumedAt != nil {
		t.Error("tampered-change-set apply consumed the receipt")
	}
}

// exactReplaceReplayMismatchExpiry proves the API-008 retry semantics with
// execution counters, mirroring the registered golden matrix cases 12-14 and
// the atomic_copy assertion pattern: a completed same-key/same-payload retry
// replays the original status and byte-identical summary WITHOUT re-execution
// (outbox event count unchanged); a same-key different-payload retry is a
// fresh 409 idempotency_payload_mismatch error (errors.As on the idempotency
// error — never a recorded outcome, the handler never runs); a same-key retry
// presenting a DIFFERENT valid receipt token is the same 409 (receipt-token
// variation is bound into the payload hash); a completed-record retry still
// replays after the receipt expired and the state moved (completed-record
// lookup BEFORE stale checks); and an expired key is a fresh 410
// idempotency_key_expired error without re-execution even while the completed
// record exists (ULID-timestamp expiry is checked before the record lookup).
func exactReplaceReplayMismatchExpiry(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsed := parsePayload(t, raw)

	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}
	key := ctx.NextULID().String()
	first, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if first.Status != 200 {
		t.Fatalf("first apply status = %d, want 200", first.Status)
	}
	afterFirst := fixture.snapshotContent(t, ctx, application.ID)

	// (a) Same key + same payload + same receipt → replay of the original
	// result: status 200, byte-identical summary, Replayed, and NO
	// re-execution (outbox events unchanged, content unchanged).
	replay, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if err != nil {
		t.Fatalf("replay apply: %v", err)
	}
	if !replay.Replayed {
		t.Error("same-key retry did not replay")
	}
	if replay.Status != first.Status {
		t.Errorf("replay status = %d, want the original %d", replay.Status, first.Status)
	}
	if string(replay.Summary) != string(first.Summary) {
		t.Errorf("replay summary differs from the original:\nfirst  %s\nreplay %s", first.Summary, replay.Summary)
	}
	afterReplay := fixture.snapshotContent(t, ctx, application.ID)
	if afterReplay.events != afterFirst.events {
		t.Errorf("replay re-executed: outbox events %d → %d", afterFirst.events, afterReplay.events)
	}
	if afterReplay.prodRevision != afterFirst.prodRevision {
		t.Errorf("replay re-executed: prod revision %d → %d", afterFirst.prodRevision, afterReplay.prodRevision)
	}

	// (b) Same key + DIFFERENT payload → 409 idempotency_payload_mismatch
	// WITHOUT re-execution. The API-008 primitive returns this as a mapped
	// error (the established atomic_copy assertion pattern: errors.As on the
	// idempotency error), never a recorded outcome — idempotency_payload_mismatch
	// is a freshStructuredErrorOnlyCodes rejection checked against the record
	// before its state, so the handler never runs (the registered golden
	// matrix case 13: executionStarts=0).
	keysB := goldenDesiredKeys()
	keysB[3].vals["de"] = str("Anders")
	parsedB := parsePayload(t, buildDesiredPayload(t, "acme", "prod", contentRev, structRev, keysB))
	beforeMismatch := fixture.snapshotContent(t, ctx, application.ID)
	_, err = fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsedB)
	var idemErr *idempotency.Error
	if !errors.As(err, &idemErr) || idemErr.Status != 409 || idemErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("different-payload retry error = %v, want 409 idempotency_payload_mismatch", err)
	}
	afterMismatch := fixture.snapshotContent(t, ctx, application.ID)
	if afterMismatch.events != beforeMismatch.events || afterMismatch.prodRevision != beforeMismatch.prodRevision {
		t.Errorf("payload-mismatch retry re-executed: events %d→%d prod revision %d→%d",
			beforeMismatch.events, afterMismatch.events, beforeMismatch.prodRevision, afterMismatch.prodRevision)
	}

	// (c) Same key + same payload + a DIFFERENT valid receipt token → 409
	// idempotency_payload_mismatch (the exact receipt value is bound into
	// the payload hash — ruling G-5 pattern). The second token comes from a
	// real preview of a FRESH-basis payload: the original payload's declared
	// basis is stale after the first apply (a stale-basis preview is a
	// recorded 409 by design), so the second preview declares the current
	// basis — after the first apply the target equals the desired state, so
	// this preview is a no-op diff that still issues a valid receipt (proven
	// by the no-op case).
	freshContentRev, freshStructRev := fixture.currentBasis(t, application.ID, "prod")
	parsedFresh := parsePayload(t, buildDesiredPayload(t, "acme", "prod", freshContentRev, freshStructRev, goldenDesiredKeys()))
	preview2 := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsedFresh)
	if preview2.Status != 200 || preview2.Receipt.Token == preview.Receipt.Token {
		t.Fatalf("second preview status = %d token-equal %v, want 200 with a fresh token", preview2.Status, preview2.Receipt.Token == preview.Receipt.Token)
	}
	beforeVariation := fixture.snapshotContent(t, ctx, application.ID)
	_, err = fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview2.Receipt.Token, key, parsed)
	if !errors.As(err, &idemErr) || idemErr.Status != 409 || idemErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("receipt-token-variation retry error = %v, want 409 idempotency_payload_mismatch (the exact receipt value is in the payload hash)", err)
	}
	afterVariation := fixture.snapshotContent(t, ctx, application.ID)
	if afterVariation.events != beforeVariation.events || afterVariation.prodRevision != beforeVariation.prodRevision {
		t.Errorf("receipt-token-variation retry re-executed: events %d→%d prod revision %d→%d",
			beforeVariation.events, afterVariation.events, beforeVariation.prodRevision, afterVariation.prodRevision)
	}

	// (d) Completed-record replay BEFORE stale checks: advance the clock past
	// the receipt's 900-second validity AND move the target state, then retry
	// the same key → still the original replay (the completed record is
	// looked up before any stale check — the registered golden matrix case
	// 12: receiptExpired with a completed record still replays).
	ctx.Clock.Advance(901 * time.Second)
	if _, err := fixture.crud.translations.PutValue(context.Background(), application.ID, "prod", "app", "post.replay", "en", "moved"); err != nil {
		t.Fatalf("post-replay PutValue: %v", err)
	}
	replayStale, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if err != nil {
		t.Fatalf("stale-window replay: %v", err)
	}
	if !replayStale.Replayed || replayStale.Status != 200 {
		t.Errorf("completed-record replay after expiry+move = replayed %v status %d, want replayed 200", replayStale.Replayed, replayStale.Status)
	}

	// (e) Expired key → 410 idempotency_key_expired WITHOUT re-execution,
	// even though the completed record still exists: the primitive checks the
	// ULID-timestamp expiry BEFORE the record lookup (ADR-0011 step 3), so
	// the retention boundary takes precedence over the replay (the
	// registered golden matrix case 14). The default retention is 400 days
	// and the key was minted at the case start, so advance the manual clock
	// past it (mirroring the atomic_copy expiry proof).
	ctx.Clock.Advance(401 * 24 * time.Hour)
	beforeExpired := fixture.snapshotContent(t, ctx, application.ID)
	_, err = fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if !errors.As(err, &idemErr) || idemErr.Status != 410 || idemErr.Code != "idempotency_key_expired" {
		t.Fatalf("expired-key retry error = %v, want 410 idempotency_key_expired", err)
	}
	afterExpired := fixture.snapshotContent(t, ctx, application.ID)
	if afterExpired.events != beforeExpired.events || afterExpired.prodRevision != beforeExpired.prodRevision {
		t.Errorf("expired-key retry re-executed: events %d→%d prod revision %d→%d",
			beforeExpired.events, afterExpired.events, beforeExpired.prodRevision, afterExpired.prodRevision)
	}
}

// exactReplaceNoopApplyEvent proves the addendum §3 no-op rule: an apply
// whose desired state already equals the target commits zero content writes,
// advances no revision, and still emits EXACTLY ONE environment-replaced
// event with noop:true, zero change counts, and unchanged revisions on an
// advanced sequence.
func exactReplaceNoopApplyEvent(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")

	// Build the desired payload that exactly equals the CURRENT target state
	// (read independently), so the apply is a no-op.
	cells, keySet := fixture.readEnvCells(t, application.ID, "prod")
	// byKey: namespace → key → locale → *string (nil = explicit null).
	byKey := map[string]map[string]map[string]*string{}
	for identity := range keySet {
		parts := strings.SplitN(identity, "/", 2)
		if byKey[parts[0]] == nil {
			byKey[parts[0]] = map[string]map[string]*string{}
		}
		if byKey[parts[0]][parts[1]] == nil {
			byKey[parts[0]][parts[1]] = map[string]*string{"en": nil, "de": nil}
		}
	}
	for identity, value := range cells {
		parts := strings.SplitN(identity, "/", 3)
		byKey[parts[0]][parts[1]][parts[2]] = str(value)
	}
	var keys []desiredKeySpec
	for ns, keyMap := range byKey {
		for key, vals := range keyMap {
			keys = append(keys, desiredKeySpec{ns: ns, key: key, vals: vals})
		}
	}
	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, keys)
	parsed := parsePayload(t, raw)

	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d code %q, want 200", preview.Status, preview.Code)
	}
	if preview.Plan.Diff.Result.CreatedKeys+preview.Plan.Diff.Result.ModifiedKeys+preview.Plan.Diff.Result.DeletedKeys != 0 {
		t.Fatalf("noop preview has changes: %+v", preview.Plan.Diff.Result)
	}
	before := fixture.snapshotContent(t, ctx, application.ID)
	apply := fixture.exactReplaceApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, parsed)
	if apply.Status != 200 {
		t.Fatalf("noop apply status = %d code %q, want 200", apply.Status, apply.Code)
	}
	if !apply.Result.Noop {
		t.Error("apply did not report noop")
	}
	if apply.Result.ChangeCounts != (translations.ChangeCounts{}) {
		t.Errorf("noop apply change counts = %+v, want all zero", apply.Result.ChangeCounts)
	}
	after := fixture.snapshotContent(t, ctx, application.ID)
	// Zero content writes, unchanged revisions, exactly one MORE event.
	if after.keys != before.keys || after.values != before.values {
		t.Errorf("noop apply wrote content: keys %d→%d values %d→%d", before.keys, after.keys, before.values, after.values)
	}
	if after.prodRevision != before.prodRevision {
		t.Errorf("noop apply advanced the content revision: %d → %d", before.prodRevision, after.prodRevision)
	}
	if after.events != before.events+1 {
		t.Fatalf("noop apply events = %d, want %d (exactly one noop event)", after.events, before.events+1)
	}
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 1 {
		t.Fatalf("stream acme has %d events, want 1", len(events))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(events[0].Payload), &payload); err != nil {
		t.Fatalf("parse noop event payload: %v", err)
	}
	if payload["noop"] != true {
		t.Errorf("noop event noop = %v, want true", payload["noop"])
	}
	counts, ok := payload["changeCounts"].(map[string]any)
	if !ok {
		t.Fatalf("noop event changeCounts missing: %s", events[0].Payload)
	}
	for name, value := range counts {
		if value != float64(0) {
			t.Errorf("noop event changeCounts.%s = %v, want 0", name, value)
		}
	}
	if payload["targetContentRevision"] != strconv.FormatInt(before.prodRevision, 10) {
		t.Errorf("noop event targetContentRevision = %v, want the unchanged %d", payload["targetContentRevision"], before.prodRevision)
	}
	// The sequence advanced (the event exists on an advanced sequence).
	if events[0].Sequence <= 0 {
		t.Errorf("noop event sequence = %d, want an advanced sequence", events[0].Sequence)
	}
}

// exactReplaceFailureInjectionRollsBack proves the DFF-005/RT-003 failure
// injection and the coordinator follow-up ruling on the M-8b window analysis
// (decision D-42). WINDOW ANALYSIS: the after-writes hook fires INSIDE the
// DoTx handler, so the injected error returns from the contract.WithTx
// callback — a KNOWN-rollback window ("Callback, begin, and before-commit
// failures roll back", internal/storage/contract/tx.go; commit errors are
// classified separately by the primitive as CommitOutcomeUnknown /
// PostCommitError). The transaction verifiably committed nothing, so per the
// ruling the failure maps to a fresh retryable 503 database_unavailable with
// the key NOT poisoned: zero writes, no orphan event, no consumed receipt,
// and a SAME-KEY retry re-elects and re-executes. Only the ambiguous
// post-commit window keeps idempotency_recovery_required (pinned by
// internal/idempotency/cancellation_test.go), and plain non-storage handler
// errors keep the designed recovery_required semantics — pinned at flow level
// by internal/translations TestCopyApplyFailureInjectionRollsBack
// (classification + poisoned-key no-reexecution through the D-42 wrapper,
// the round-2 D-44 mutation pin) and at primitive level by the registered
// write_idempotency recovery_required_no_reexecution case — both re-verified
// by the full battery.
func exactReplaceFailureInjectionRollsBack(t *testing.T, ctx *Context) {
	injected := false
	hooks := p4_007Hooks{
		afterWrites: func(ctx context.Context) error {
			if injected {
				return nil
			}
			injected = true
			// The injected failure wraps the domain.ErrStorageUnavailable
			// sentinel (the markStorageFailure pattern,
			// internal/translations/receipts.go) so the failure classifies
			// 503 and maps to the REGISTERED 503 database_unavailable on the
			// wire — never a misclassified 500.
			return fmt.Errorf("%w: exact-replace apply writes: %w", domain.ErrStorageUnavailable, errInjectedMidApply)
		},
	}
	fixture := newP4_007Fixture(t, ctx, hooks)
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsed := parsePayload(t, raw)
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}

	before := fixture.snapshotContent(t, ctx, application.ID)
	// The injected failure returns from inside the DoTx callback — a
	// KNOWN-rollback window — so the apply aborts WITHOUT recording: the
	// durable running record is removed (the key is NOT poisoned) and the
	// storage cause returns fresh (D-42).
	key := ctx.NextULID().String()
	_, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if err == nil {
		t.Fatal("injected-failure apply succeeded, want an error")
	}
	// D-42: the error chain carries the storage sentinel (the wire mapping to
	// the registered 503 database_unavailable is proven by the HTTP leg
	// below)...
	if !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Errorf("injected-failure error chain lacks domain.ErrStorageUnavailable: %v", err)
	}
	// ...and is NOT an idempotency recovery_required error: a known-rollback
	// storage failure must not poison the key.
	var idemErr *idempotency.Error
	if errors.As(err, &idemErr) && idemErr.Code == "idempotency_recovery_required" {
		t.Errorf("known-rollback storage failure surfaced as idempotency_recovery_required (the key would be poisoned): %v", err)
	}
	after := fixture.snapshotContent(t, ctx, application.ID)
	if after.keys != before.keys || after.values != before.values {
		t.Errorf("rolled-back apply left partial content: keys %d→%d values %d→%d", before.keys, after.keys, before.values, after.values)
	}
	if after.prodRevision != before.prodRevision {
		t.Errorf("rolled-back apply advanced the revision: %d → %d", before.prodRevision, after.prodRevision)
	}
	if after.events != before.events {
		t.Errorf("rolled-back apply left an orphan event: %d → %d", before.events, after.events)
	}
	// The receipt was NOT consumed by the rolled-back apply.
	record, lerr := fixture.receipts.Lookup(context.Background(), preview.Receipt.Token)
	if lerr != nil {
		t.Fatalf("Lookup(receipt): %v", lerr)
	}
	if record == nil || record.ConsumedAt != nil {
		t.Error("rolled-back apply consumed the receipt")
	}
	// D-42 proving test: a SAME-KEY retry re-elects and re-executes (the key
	// was not poisoned — a poisoned key would answer 503
	// idempotency_recovery_required without executing). The hook fires only
	// once, so the retry succeeds and applies the desired state.
	retry, rerr := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, key, parsed)
	if rerr != nil {
		t.Fatalf("same-key retry after the known-rollback storage failure returned an error (key poisoned?): %v", rerr)
	}
	if retry.Status != 200 {
		t.Fatalf("same-key retry status = %d code %q, want 200", retry.Status, retry.Code)
	}
	fixture.requireTargetEqualsDesired(t, application.ID, "prod", goldenDesiredKeys())

	// HTTP leg (D-42): the same sentinel-wrapped known-rollback failure over
	// the wire answers the REGISTERED retryable 503 database_unavailable
	// envelope with Retry-After (mapError's storage-sentinel branch) — never
	// recovery_required and never a 500 internal_error — and writes nothing;
	// the SAME-key retry then re-executes fresh.
	httpInjected := false
	httpFixture := newP4_007HTTPFixtureWithHooks(t, ctx, "acmehttp", p4_007Hooks{
		afterWrites: func(ctx context.Context) error {
			if httpInjected {
				return nil
			}
			httpInjected = true
			return fmt.Errorf("%w: exact-replace apply writes: %w", domain.ErrStorageUnavailable, errInjectedMidApply)
		},
	})
	happ := httpFixture.app
	hstore := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(httpFixture.base.newID),
	)
	if _, err := hstore.PutValue(context.Background(), happ.ID, "prod", "app", "a.literal", "en", "Old"); err != nil {
		t.Fatalf("seed HTTP leg: %v", err)
	}
	hRevisions, err := httpFixture.base.applications.Revisions(context.Background(), happ.ID)
	if err != nil {
		t.Fatalf("HTTP leg revisions: %v", err)
	}
	hContentRev, err := domain.EnvironmentContentRevisionOn(context.Background(), ctx.DB, ctx.Backend, happ.ID, "prod")
	if err != nil {
		t.Fatalf("HTTP leg content revision: %v", err)
	}
	hBody := buildDesiredPayload(t, "acmehttp", "prod", strconv.FormatInt(hContentRev, 10), strconv.FormatInt(hRevisions.StructureRevision, 10), goldenDesiredKeys())
	hPreviewPath := "/v1/applications/acmehttp/environments/prod/exact-replace:preview"
	hApplyPath := "/v1/applications/acmehttp/environments/prod/exact-replace:apply"
	hContentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}
	hPreview := doRequest(t, httpFixture.handler, http.MethodPost, hPreviewPath, string(hBody),
		mergeHeaders(bearerAuth(httpFixture.secret), withIdempotencyKey(ctx.NextULID().String()), hContentType))
	if hPreview.Code != http.StatusOK {
		t.Fatalf("HTTP leg preview status = %d, want 200 (body %s)", hPreview.Code, hPreview.Body.String())
	}
	hToken, _ := decodeCanonical(t, hPreview)["receipt"].(string)
	if hToken == "" {
		t.Fatalf("HTTP leg preview missing receipt: %v", decodeCanonical(t, hPreview))
	}
	hEventsBefore := countRows(t, ctx, "outbox_events")
	hKey := ctx.NextULID().String()
	hApply := doRequest(t, httpFixture.handler, http.MethodPost, hApplyPath, string(hBody),
		mergeHeaders(bearerAuth(httpFixture.secret), withIdempotencyKey(hKey), hContentType,
			map[string]string{"X-I18N-Receipt": hToken}))
	// D-42: the injection fires inside the DoTx callback — a KNOWN-rollback
	// window — so the wire answers the REGISTERED retryable 503
	// database_unavailable with Retry-After (the registered contract:
	// retryable=true, retryAfterRequired=true), never recovery_required.
	envelope := requireAPIError(t, hApply, http.StatusServiceUnavailable, "database_unavailable")
	if !envelope.Error.Retryable {
		t.Errorf("HTTP leg database_unavailable retryable = false, want true")
	}
	if hApply.Header().Get("Retry-After") == "" {
		t.Errorf("HTTP leg database_unavailable missing the Retry-After header (retryAfterRequired=true)")
	}
	if !httpInjected {
		t.Fatal("HTTP leg: the after-writes hook never fired — the injection window was not exercised")
	}
	if got := countRows(t, ctx, "outbox_events"); got != hEventsBefore {
		t.Errorf("HTTP leg outbox events = %d, want unchanged %d (the rolled-back apply left no orphan event)", got, hEventsBefore)
	}
	cells, _ := readEnvCellsDirect(t, hstore, happ.ID, "prod")
	if cells["app/a.literal/en"] != "Old" {
		t.Errorf("HTTP leg target value = %q, want the untouched Old (rollback)", cells["app/a.literal/en"])
	}
	// D-42 proving test: the SAME-key retry re-executes fresh (the key was
	// not poisoned) — the hook fires only once, so the retry applies.
	hRetry := doRequest(t, httpFixture.handler, http.MethodPost, hApplyPath, string(hBody),
		mergeHeaders(bearerAuth(httpFixture.secret), withIdempotencyKey(hKey), hContentType,
			map[string]string{"X-I18N-Receipt": hToken}))
	if hRetry.Code != http.StatusOK {
		t.Fatalf("HTTP leg same-key retry status = %d, want 200 (key poisoned? body %s)", hRetry.Code, hRetry.Body.String())
	}

	// Pre-execution storage-failure leg (the P4-006
	// copyPlanStorageFailureMaps503 pattern): DDL drift on the per-namespace
	// revision table makes the phase-B plan read fail; the read path marks
	// the driver error with the domain.ErrStorageUnavailable sentinel
	// (markStorageFailure), the failure surfaces BEFORE the idempotency
	// execution, and the wire answers the REGISTERED 503 database_unavailable
	// with Retry-After — never a 500 internal_error.
	if _, err := ctx.DB.ExecContext(context.Background(), "DROP TABLE translation_namespace_revisions"); err != nil {
		t.Fatalf("drop revision table: %v", err)
	}
	hContentRev2, err := domain.EnvironmentContentRevisionOn(context.Background(), ctx.DB, ctx.Backend, happ.ID, "prod")
	if err != nil {
		t.Fatalf("HTTP leg content revision 2: %v", err)
	}
	hBody2 := buildDesiredPayload(t, "acmehttp", "prod", strconv.FormatInt(hContentRev2, 10), strconv.FormatInt(hRevisions.StructureRevision, 10), goldenDesiredKeys())
	hPreview2 := doRequest(t, httpFixture.handler, http.MethodPost, hPreviewPath, string(hBody2),
		mergeHeaders(bearerAuth(httpFixture.secret), withIdempotencyKey(ctx.NextULID().String()), hContentType))
	// The preview's own plan read hits the dropped table first — it answers
	// the same registered 503 database_unavailable (the sentinel-first
	// mapping), proving the classification on the read path.
	dbEnvelope := requireAPIError(t, hPreview2, http.StatusServiceUnavailable, "database_unavailable")
	if !dbEnvelope.Error.Retryable {
		t.Errorf("pre-execution leg database_unavailable retryable = false, want true")
	}
	if hPreview2.Header().Get("Retry-After") == "" {
		t.Errorf("pre-execution leg database_unavailable missing the Retry-After header (retryAfterRequired=true)")
	}
}

// exactReplaceConcurrentEditInvalidatesApply proves the R-A phase-C
// revalidation barrier-synchronized: a concurrent edit committed inside the
// compute window (after the phase-B snapshot read commits, before the
// computation) is caught by the in-tx bound-revision revalidation → recorded
// 409 with the registered golden-matrix classification for a target content
// revision mismatch (revision_conflict on the wire via the
// exact_replace_snapshot_changed service code) with zero writes, the editor's
// text intact, no orphan event, and the receipt NOT consumed — never a torn
// or lost write. The after-snapshot-read hook fires on the APPLY path only
// (the P4-006 precedent), so the preview above never trips the barrier.
func exactReplaceConcurrentEditInvalidatesApply(t *testing.T, ctx *Context) {
	bg := context.Background()
	proceed := make(chan struct{})
	done := make(chan struct{})
	var editErr error
	hookFired := false

	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{
		afterSnapshotRead: func(ctx context.Context) {
			hookFired = true
			close(proceed) // release the editor goroutine
			<-done         // barrier: wait until the edit committed
		},
	})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsed := parsePayload(t, raw)
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}

	// The editor goroutine commits a real concurrent target edit the moment
	// the apply enters its compute window (the phase-B snapshot has already
	// committed, so the edit lands AFTER the plan's snapshot — exactly the
	// window the phase-C revalidation exists for).
	go func() {
		<-proceed
		_, editErr = fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "a.literal", "en", "Concurrent")
		close(done)
	}()

	before := fixture.snapshotContent(t, ctx, application.ID)
	apply, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", preview.Receipt.Token, ctx.NextULID().String(), parsed)
	if editErr != nil {
		t.Fatalf("concurrent edit: %v", editErr)
	}
	if !hookFired {
		t.Fatal("the after-snapshot-read hook never fired — the compute window was not exercised")
	}
	if err != nil {
		t.Fatalf("compute-window apply returned a fresh error, want a recorded outcome: %v", err)
	}
	// The phase-C revalidation sees the edit (the target content revision
	// advanced past the plan's bound revision): a recorded 409 with the
	// registered golden-matrix classification for a TARGET CONTENT revision
	// mismatch — revision_conflict on the wire (the
	// exact_replace_snapshot_changed service code). The ONLY content change
	// across the whole apply is the editor's own commit.
	if apply.Status != 409 || apply.Code != translations.CodeExactReplaceSnapshotChanged {
		t.Errorf("compute-window apply = %d %q, want 409 %s (wire revision_conflict)", apply.Status, apply.Code, translations.CodeExactReplaceSnapshotChanged)
	}
	after := fixture.snapshotContent(t, ctx, application.ID)
	if after.events != before.events {
		t.Errorf("rejected apply left an orphan event: %d → %d", before.events, after.events)
	}
	// The editor's commit is the only revision advance and its text is
	// intact (no torn or lost write).
	if after.prodRevision != before.prodRevision+1 {
		t.Errorf("prod revision = %d, want %d (only the concurrent edit advanced it)", after.prodRevision, before.prodRevision+1)
	}
	cells, _ := fixture.readEnvCells(t, application.ID, "prod")
	if cells["app/a.literal/en"] != "Concurrent" {
		t.Errorf("editor text = %q, want Concurrent (intact)", cells["app/a.literal/en"])
	}
	// The receipt was not consumed by the rejected apply.
	record, lerr := fixture.receipts.Lookup(bg, preview.Receipt.Token)
	if lerr != nil {
		t.Fatalf("Lookup(receipt): %v", lerr)
	}
	if record == nil || record.ConsumedAt != nil {
		t.Error("rejected apply consumed the receipt")
	}
}

// exactReplaceBoundedMemoryLargePayload proves the bounded-memory evidence on
// a large payload: a payload well beyond the DOM-013 small-upsert scale
// (2,000 keys × 2 locales = 4,000 cells — 40% of the DOM-013 10,000-value
// bulk ceiling in ONE exact-replace body, which DOM-013 does not limit)
// previews and applies correctly, and an over-ceiling body is rejected 413
// payload_too_large before any state read.
func exactReplaceBoundedMemoryLargePayload(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")

	const keyCount = 2000
	keys := make([]desiredKeySpec, 0, keyCount)
	for i := 0; i < keyCount; i++ {
		keys = append(keys, desiredKeySpec{
			ns:  "app",
			key: fmt.Sprintf("bulk.key.%04d", i),
			vals: map[string]*string{
				"en": str(fmt.Sprintf("value-%d", i)),
				"de": nil, // half the cells missing — missing-value handling at scale
			},
		})
	}
	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, keys)
	parsed := parsePayload(t, raw)
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("large preview status = %d code %q, want 200", preview.Status, preview.Code)
	}
	if preview.Plan.Diff.Result.CreatedKeys != keyCount {
		t.Errorf("large preview createdKeys = %d, want %d", preview.Plan.Diff.Result.CreatedKeys, keyCount)
	}
	if preview.Plan.Diff.Result.CreatedValues != keyCount {
		t.Errorf("large preview createdValues = %d, want %d (half the cells null)", preview.Plan.Diff.Result.CreatedValues, keyCount)
	}
	if preview.Plan.Diff.Result.MissingValues != keyCount {
		t.Errorf("large preview missingValues = %d, want %d", preview.Plan.Diff.Result.MissingValues, keyCount)
	}
	apply := fixture.exactReplaceApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, parsed)
	if apply.Status != 200 {
		t.Fatalf("large apply status = %d code %q, want 200", apply.Status, apply.Code)
	}
	fixture.requireTargetEqualsDesired(t, application.ID, "prod", keys)

	// Over-ceiling body → 413 payload_too_large from the parser's normative
	// ceiling enforcement, before any state read.
	overCeiling := make([]byte, translations.MaxExactReplaceBodyBytes+1)
	_, err := translations.ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, overCeiling, "")
	requireServiceError(t, err, 413, "payload_too_large", "over-ceiling body")
}
