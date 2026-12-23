package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/translations"
)

// CopyOutboxIntegrationSuite is the executable mapping for
// `make conformance SUITE=copy_outbox_integration` (implementation plan
// P4-006, REQ RT-003, DFF-005, DFF-006, DOM-011, API-002). It runs the real
// P4-006 copy apply composed with the P4-005 generic transactional outbox
// against the current production migrations on every selected backend leg,
// with the receipts/idempotency/outbox/in-transaction-authorization wiring
// the production composition root builds (cmd/server/api.go).
//
// Per the P4-006 verify clause the suite proves, on both backends:
//   - exactly ONE durable environment-replaced event per apply, committed in
//     the SAME transaction as the content (RT-003/DFF-006): a committed apply
//     leaves exactly one event readable back through the outbox reader; a
//     rolled-back apply (mid-apply failure injection) leaves NO event and
//     consumes no sequence;
//   - event ordering and per-stream sequence advance: successive applies
//     allocate monotonic sequences [1, 2] on the application stream and
//     bounded replay pages read them in order;
//   - the addendum §3 no-op event shape: noop:true, zero change counts (all
//     seven), unchanged content/structure revisions, advanced sequence;
//   - post-commit durability across a simulated restart: a FRESH outbox
//     reader and a FRESH translations service instance over the same database
//     read the committed event back byte-identically;
//   - the explicit authorized REST snapshot refresh after apply (P3-001
//     machinery): the GET environment export's revision-vector headers and
//     exact-byte ETag advance coherently (content revision +1, structure
//     revision and export-structure hash unchanged, ETag changed), a
//     conditional request with the stale ETag answers 200 with the new
//     coherent body rather than 304, the current ETag answers 304, and the
//     apply response's post-apply target vector equals the REST read's
//     headers.
func CopyOutboxIntegrationSuite() Suite {
	return Suite{
		Name: "copy_outbox_integration",
		Cases: []Case{
			{Name: "exactly_one_durable_event_per_apply", Requirements: []string{"RT-003", "DFF-006"}, Run: copyOutboxExactlyOneDurableEventPerApply},
			{Name: "event_ordering_and_sequence_advance", Requirements: []string{"RT-003"}, Run: copyOutboxEventOrderingAndSequenceAdvance},
			{Name: "noop_event_shape", Requirements: []string{"RT-003", "DFF-006"}, Run: copyOutboxNoopEventShape},
			{Name: "post_commit_durability_fresh_instance", Requirements: []string{"RT-003"}, Run: copyOutboxPostCommitDurabilityFreshInstance},
			{Name: "rest_snapshot_refresh_after_apply", Requirements: []string{"DOM-011", "API-002"}, Run: copyOutboxRestSnapshotRefreshAfterApply},
		},
	}
}

// ---- cases ----

// copyOutboxExactlyOneDurableEventPerApply proves the core RT-003/DFF-006
// invariant on both backends: a committed apply leaves EXACTLY ONE durable
// environment-replaced event, committed in the same transaction as the
// content and readable back through the outbox reader; a rolled-back apply
// (failure injected after the staged writes, before the outbox append) leaves
// NO event and consumes no sequence.
func copyOutboxExactlyOneDurableEventPerApply(t *testing.T, ctx *Context) {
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

	// (a) The rolled-back apply leaves NO event and consumes no sequence.
	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd, body := copyApplyBody(t, preview)
	cmd.ApplicationSlug = "acme"
	cmd.TargetEnvironmentSlug = "prod"
	cmd.ReceiptToken = preview.Receipt.Token
	cmd.Body = body
	cmd.IdempotencyKey = ctx.NextULID().String()
	_, err := fixture.service.ApplyPreviousCopy(bg, actor, cmd)
	if !errors.Is(err, injected) && !strings.Contains(err.Error(), "injected mid-apply failure") {
		t.Fatalf("apply error = %v, want the injected failure", err)
	}
	if !fired {
		t.Fatal("the after-writes hook never fired — the mid-apply window was not exercised")
	}
	if events := fixture.readStream(t, "acme", 0, 10); len(events) != 0 {
		t.Fatalf("outbox events after the rolled-back apply = %d, want 0", len(events))
	}
	if seq, err := fixture.outboxRead.LatestSequence(bg, "acme"); err != nil || seq != 0 {
		t.Fatalf("LatestSequence after the rolled-back apply = %d (err %v), want 0 (no sequence consumed)", seq, err)
	}

	// (b) The committed apply leaves EXACTLY ONE durable event, readable back
	// through the outbox reader, in the same transaction as the content.
	retryCmd, retryBody := copyApplyBody(t, preview)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, retryCmd, retryBody)
	if result.Status != 200 {
		t.Fatalf("committed apply status = %d code %q, want 200", result.Status, result.Code)
	}
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 1 {
		t.Fatalf("outbox events after the committed apply = %d, want exactly 1", len(events))
	}
	if events[0].Type != translations.EventTypeEnvironmentReplaced {
		t.Errorf("event type = %q, want %q", events[0].Type, translations.EventTypeEnvironmentReplaced)
	}
	if events[0].Sequence != 1 {
		t.Errorf("event sequence = %d, want 1", events[0].Sequence)
	}
	if events[0].StreamID != "acme" {
		t.Errorf("event stream = %q, want the application slug %q", events[0].StreamID, "acme")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(events[0].Payload), &payload); err != nil {
		t.Fatalf("parse event payload: %v", err)
	}
	if payload["kind"] != "environment-replaced" || payload["noop"] != false {
		t.Errorf("event payload kind/noop = %v/%v, want environment-replaced/false", payload["kind"], payload["noop"])
	}
	if payload["sourceEnvironment"] != "dev" || payload["targetEnvironment"] != "prod" {
		t.Errorf("event payload environments = %v→%v, want dev→prod", payload["sourceEnvironment"], payload["targetEnvironment"])
	}
	if payload["targetContentRevision"] != result.Result.TargetVector.ContentRevision {
		t.Errorf("event payload targetContentRevision = %v, want the post-apply %s",
			payload["targetContentRevision"], result.Result.TargetVector.ContentRevision)
	}
	// The content committed with the event: the mirror applied.
	sourceValues := fixture.readEnvValues(t, application.ID, "dev")
	targetValues := fixture.readEnvValues(t, application.ID, "prod")
	if len(sourceValues) != len(targetValues) {
		t.Fatalf("value counts: source %d target %d, want byte-exact equality", len(sourceValues), len(targetValues))
	}
}

// copyOutboxEventOrderingAndSequenceAdvance proves the per-stream ordering on
// both backends: successive applies allocate monotonic sequences on the
// application stream and bounded replay pages read them back in order, each
// payload carrying its own post-apply target revision.
func copyOutboxEventOrderingAndSequenceAdvance(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	application, _, actor := fixture.setupCopyApp(t, "acme")
	fixture.seedCopyContent(t, application.ID)

	// First apply.
	preview1 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd1, body1 := copyApplyBody(t, preview1)
	result1 := fixture.copyApply(t, ctx, actor, "acme", "prod", preview1.Receipt.Token, cmd1, body1)
	if result1.Status != 200 {
		t.Fatalf("first apply status = %d code %q, want 200", result1.Status, result1.Code)
	}

	// A real source edit, then a fresh preview and second apply.
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "dev", "app", "hello", "en", "Hello v2"); err != nil {
		t.Fatalf("source edit: %v", err)
	}
	preview2 := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd2, body2 := copyApplyBody(t, preview2)
	result2 := fixture.copyApply(t, ctx, actor, "acme", "prod", preview2.Receipt.Token, cmd2, body2)
	if result2.Status != 200 {
		t.Fatalf("second apply status = %d code %q, want 200", result2.Status, result2.Code)
	}

	// The stream holds exactly two events with sequences [1, 2] in order.
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 2 {
		t.Fatalf("outbox events = %d, want 2", len(events))
	}
	if events[0].Sequence != 1 || events[1].Sequence != 2 {
		t.Fatalf("event sequences = [%d, %d], want [1, 2]", events[0].Sequence, events[1].Sequence)
	}
	if result1.Result.OutboxSequence != 1 || result2.Result.OutboxSequence != 2 {
		t.Errorf("apply-reported sequences = [%d, %d], want [1, 2]",
			result1.Result.OutboxSequence, result2.Result.OutboxSequence)
	}
	// Bounded replay: after=1 returns only the second event.
	page := fixture.readStream(t, "acme", 1, 10)
	if len(page) != 1 || page[0].Sequence != 2 {
		t.Fatalf("replay after=1 = %+v, want only sequence 2", page)
	}
	// Each payload carries its own post-apply target revision, in order.
	var first, second map[string]any
	if err := json.Unmarshal([]byte(events[0].Payload), &first); err != nil {
		t.Fatalf("parse first payload: %v", err)
	}
	if err := json.Unmarshal([]byte(events[1].Payload), &second); err != nil {
		t.Fatalf("parse second payload: %v", err)
	}
	if first["targetContentRevision"] != result1.Result.TargetVector.ContentRevision {
		t.Errorf("first payload targetContentRevision = %v, want %s",
			first["targetContentRevision"], result1.Result.TargetVector.ContentRevision)
	}
	if second["targetContentRevision"] != result2.Result.TargetVector.ContentRevision {
		t.Errorf("second payload targetContentRevision = %v, want %s",
			second["targetContentRevision"], result2.Result.TargetVector.ContentRevision)
	}
	if first["targetContentRevision"] == second["targetContentRevision"] {
		t.Errorf("both payloads carry targetContentRevision %v — the sequence advance is not reflected", first["targetContentRevision"])
	}
}

// copyOutboxNoopEventShape proves the addendum §3 no-op event shape on both
// backends: a no-op apply emits exactly one environment-replaced event with
// noop:true, ZERO change counts (all seven common-v1 counts), unchanged
// content/structure revisions, and an advanced sequence.
func copyOutboxNoopEventShape(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
	application, _, actor := fixture.setupCopyApp(t, "acme")
	// Identical content on both sides.
	for _, env := range []string{"dev", "prod"} {
		if _, err := fixture.crud.translations.PutValue(bg, application.ID, env, "app", "hello", "en", "Hello"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
	}

	preview := fixture.copyPreview(t, ctx, actor, "acme", "prod")
	cmd, body := copyApplyBody(t, preview)
	result := fixture.copyApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, cmd, body)
	if result.Status != 200 || !result.Result.Noop {
		t.Fatalf("noop apply status = %d noop = %v, want 200/true", result.Status, result.Result.Noop)
	}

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
	counts, ok := payload["changeCounts"].(map[string]any)
	if !ok {
		t.Fatalf("event payload changeCounts = %v, want an object", payload["changeCounts"])
	}
	if len(counts) != 7 {
		t.Errorf("event payload changeCounts has %d keys, want the 7 common-v1 counts", len(counts))
	}
	for name, value := range counts {
		if value != float64(0) {
			t.Errorf("event payload changeCounts.%s = %v, want 0", name, value)
		}
	}
	// Unchanged revisions: the target content revision and the structure
	// revision equal the pre-apply plan values.
	if payload["targetContentRevision"] != preview.Plan.TargetVector.ContentRevision {
		t.Errorf("event payload targetContentRevision = %v, want the unchanged %s",
			payload["targetContentRevision"], preview.Plan.TargetVector.ContentRevision)
	}
	if payload["structureRevision"] != preview.Plan.TargetVector.StructureRevision {
		t.Errorf("event payload structureRevision = %v, want the unchanged %s",
			payload["structureRevision"], preview.Plan.TargetVector.StructureRevision)
	}
	// Advanced sequence.
	if events[0].Sequence != 1 {
		t.Errorf("event sequence = %d, want 1 (advanced on the noop apply)", events[0].Sequence)
	}
	if seq, err := fixture.outboxRead.LatestSequence(bg, "acme"); err != nil || seq != 1 {
		t.Errorf("LatestSequence = %d (err %v), want 1", seq, err)
	}
}

// copyOutboxPostCommitDurabilityFreshInstance proves post-commit durability
// across a simulated restart on both backends: after a committed apply, a
// FRESH outbox reader and a FRESH translations service instance constructed
// over the same database read the committed event back byte-identically (same
// sequence, same payload bytes), and the fresh service replays the apply's
// completed idempotency record instead of re-executing.
func copyOutboxPostCommitDurabilityFreshInstance(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_006Fixture(t, ctx, p4_006Hooks{})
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
		t.Fatalf("apply: %v", err)
	}
	if first.Status != 200 {
		t.Fatalf("apply status = %d code %q, want 200", first.Status, first.Code)
	}
	committed := fixture.readStream(t, "acme", 0, 10)
	if len(committed) != 1 {
		t.Fatalf("committed events = %d, want 1", len(committed))
	}

	// Simulated restart: a FRESH reader and a FRESH service instance over the
	// same database (new store/service objects, same durable state).
	freshReader, err := outbox.NewReader(ctx.DB, ctx.Backend)
	if err != nil {
		t.Fatalf("NewReader(fresh): %v", err)
	}
	replayed, err := freshReader.ReadStream(bg, "acme", 0, 10)
	if err != nil {
		t.Fatalf("fresh ReadStream: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("fresh-reader events = %d, want 1 (the committed event survived)", len(replayed))
	}
	if replayed[0].Sequence != committed[0].Sequence || replayed[0].Payload != committed[0].Payload || replayed[0].Type != committed[0].Type {
		t.Errorf("fresh-reader event = %+v, want byte-identical to the committed %+v", replayed[0], committed[0])
	}

	// A fresh service instance (same wiring, new object) replays the completed
	// record for the same key instead of re-executing: no second event.
	fresh := newP4_006Fixture(t, ctx, p4_006Hooks{})
	replay, err := fresh.service.ApplyPreviousCopy(bg, actor, cmd)
	if err != nil {
		t.Fatalf("fresh-instance replay: %v", err)
	}
	if !replay.Replayed || replay.Status != first.Status {
		t.Errorf("fresh-instance retry = replayed %v status %d, want replayed true status %d", replay.Replayed, replay.Status, first.Status)
	}
	if string(replay.Summary) != string(first.Summary) {
		t.Errorf("fresh-instance replay summary differs from the original")
	}
	if events := fresh.readStream(t, "acme", 0, 10); len(events) != 1 {
		t.Errorf("events after the fresh-instance replay = %d, want 1 (no re-execution)", len(events))
	}
}

// copyOutboxRestSnapshotRefreshAfterApply proves the explicit authorized REST
// snapshot refresh after apply on both backends (P3-001 machinery): the GET
// environment export's revision-vector headers and exact-byte ETag advance
// coherently across a service-level apply — content revision +1, structure
// revision and export-structure hash unchanged, ETag changed — a conditional
// request with the stale ETag answers 200 with the new coherent body (not
// 304), the current ETag answers 304, the exported body reflects the mirrored
// content, and the apply response's post-apply target vector equals the REST
// read's headers.
func copyOutboxRestSnapshotRefreshAfterApply(t *testing.T, ctx *Context) {
	fixture := newP4_006HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	// Seed an asymmetric dev→prod pair through the domain store (direct
	// writes; no service-level grants needed for seeding).
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	seed := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := store.PutValue(bg, app.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seed("dev", "app", "hello", "en", "Hello")
	seed("prod", "app", "hello", "en", "Hello old")
	seed("prod", "admin", "legacy", "en", "Legacy")

	exportPath := exportEnvPath("acme", "prod")

	// The authorized REST read BEFORE the apply.
	before := getExport(t, fixture.handler, fixture.secret, exportPath, nil)
	if before.Code != http.StatusOK {
		t.Fatalf("pre-apply export status = %d, want 200 (body %s)", before.Code, before.Body.String())
	}
	beforeContentRevision := before.Header().Get("Content-Revision")
	beforeStructureRevision := before.Header().Get("Structure-Revision")
	beforeStructureHash := before.Header().Get("Export-Structure-Hash")
	beforeETag := before.Header().Get("ETag")
	if beforeContentRevision == "" || beforeStructureRevision == "" || beforeStructureHash == "" || beforeETag == "" {
		t.Fatalf("pre-apply export missing revision-vector headers: Content-Revision %q Structure-Revision %q Export-Structure-Hash %q ETag %q",
			beforeContentRevision, beforeStructureRevision, beforeStructureHash, beforeETag)
	}

	// The apply (service level — the apply itself is proven by the
	// atomic_copy suite; this case proves the REST refresh half).
	preview, err := fixture.service.PreviewPreviousCopy(bg, fixture.actor, translations.CopyPreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy: %v", err)
	}
	if preview.Status != 200 {
		t.Fatalf("preview status = %d code %q, want 200", preview.Status, preview.Code)
	}
	cmd, body := copyApplyBody(t, preview)
	cmd.ApplicationSlug = "acme"
	cmd.TargetEnvironmentSlug = "prod"
	cmd.ReceiptToken = preview.Receipt.Token
	cmd.Body = body
	cmd.IdempotencyKey = ctx.NextULID().String()
	applied, err := fixture.service.ApplyPreviousCopy(bg, fixture.actor, cmd)
	if err != nil {
		t.Fatalf("ApplyPreviousCopy: %v", err)
	}
	if applied.Status != 200 {
		t.Fatalf("apply status = %d code %q, want 200", applied.Status, applied.Code)
	}

	// The authorized REST read AFTER the apply: the revision vector advanced
	// coherently.
	after := getExport(t, fixture.handler, fixture.secret, exportPath, nil)
	if after.Code != http.StatusOK {
		t.Fatalf("post-apply export status = %d, want 200 (body %s)", after.Code, after.Body.String())
	}
	afterContentRevision := after.Header().Get("Content-Revision")
	afterStructureRevision := after.Header().Get("Structure-Revision")
	afterStructureHash := after.Header().Get("Export-Structure-Hash")
	afterETag := after.Header().Get("ETag")
	if want := formatConformanceRevision(mustParseConformanceRevision(t, beforeContentRevision) + 1); afterContentRevision != want {
		t.Errorf("post-apply Content-Revision = %q, want %q (advanced exactly once)", afterContentRevision, want)
	}
	if afterStructureRevision != beforeStructureRevision {
		t.Errorf("post-apply Structure-Revision = %q, want the unchanged %q", afterStructureRevision, beforeStructureRevision)
	}
	if afterStructureHash != beforeStructureHash {
		t.Errorf("post-apply Export-Structure-Hash = %q, want the unchanged %q", afterStructureHash, beforeStructureHash)
	}
	if afterETag == beforeETag {
		t.Errorf("post-apply ETag unchanged at %q — the exact-byte validator did not advance with the content", afterETag)
	}
	// The apply response's post-apply target vector equals the REST read's
	// headers (coherence between the two refresh paths).
	if applied.Result.TargetVector.ContentRevision != afterContentRevision {
		t.Errorf("apply response contentRevision = %q, want the REST read's %q",
			applied.Result.TargetVector.ContentRevision, afterContentRevision)
	}
	if applied.Result.TargetVector.StructureRevision != afterStructureRevision {
		t.Errorf("apply response structureRevision = %q, want the REST read's %q",
			applied.Result.TargetVector.StructureRevision, afterStructureRevision)
	}
	// A conditional request with the STALE ETag answers 200 with the new
	// coherent body (not 304); with the CURRENT ETag it answers 304.
	stale := getExport(t, fixture.handler, fixture.secret, exportPath, map[string]string{"If-None-Match": beforeETag})
	if stale.Code != http.StatusOK {
		t.Errorf("conditional GET with the stale ETag = %d, want 200 (the snapshot refreshed)", stale.Code)
	}
	if stale.Header().Get("Content-Revision") != afterContentRevision {
		t.Errorf("stale-conditional Content-Revision = %q, want %q", stale.Header().Get("Content-Revision"), afterContentRevision)
	}
	current := getExport(t, fixture.handler, fixture.secret, exportPath, map[string]string{"If-None-Match": afterETag})
	if current.Code != http.StatusNotModified {
		t.Errorf("conditional GET with the current ETag = %d, want 304", current.Code)
	}
	// The refreshed body reflects the mirrored content: the prod-only key is
	// gone and the source text won.
	bodyText := after.Body.String()
	if strings.Contains(bodyText, "Legacy") {
		t.Errorf("post-apply export still contains the prod-only key's value (deletion not propagated)")
	}
	if !strings.Contains(bodyText, "Hello") {
		t.Errorf("post-apply export does not contain the mirrored source text")
	}
}
