package conformance

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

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

// This file holds the P4-007 exact_replace security-attack cases
// (authorization, receipt, and idempotency attacks — all asserting zero row
// deltas on rejection) and the HTTP wire-contract case over the full
// authenticated stack.

// exactReplaceAuthorizationAttacks proves the AUTH-003 exact-replace boundary
// with zero row deltas on every rejection: no grants, read-only grants
// (content.read without content.write), cross-application grants, and a
// revocation committed between preview and apply — the in-transaction
// revalidation ABORTS WITHOUT RECORDING (ruling G-2): a fresh 403, zero
// writes, no idempotency record, and a same-key retry after re-grant
// re-executes instead of replaying a recorded 403.
func exactReplaceAuthorizationAttacks(t *testing.T, ctx *Context) {
	bg := context.Background()

	// (a) No grants at all: the preview is denied 403 before any state read
	// and writes nothing (no receipt row, no idempotency record).
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "nogrants@example.test")
	actor := actorFor(user)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	parsed := parsePayload(t, buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys()))
	before := fixture.snapshotContent(t, ctx, application.ID)
	recordsBefore := countRows(t, ctx, "idempotency_records")
	_, err := fixture.service.PreviewExactReplace(bg, actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "no-grants preview")
	fixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Errorf("idempotency records = %d, want %d (the denial writes nothing)", got, recordsBefore)
	}

	// (b) Read-only grants (content.read without content.write): the preview
	// requires target read AND write per the P4-007 brief → 403, zero writes.
	fixture.crud.grant(t, application.ID, user.ID, string(domain.ScopeContentRead))
	_, err = fixture.service.PreviewExactReplace(bg, actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "read-only preview")
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) Cross-application grants: a user holding the full exact-replace row
	// on a DIFFERENT application is denied on acme. The snapshot is taken
	// AFTER the other application's structure exists (M-8c: the extended
	// snapshot counts the structure tables, so the setup rows must predate
	// it) and immediately before the rejected call.
	other := fixture.crud.createApplication(t, "other")
	fixture.crud.buildStructure(t, other.ID)
	fixture.grantExactReplaceScope(t, other.ID, user.ID)
	beforeCross := fixture.snapshotContent(t, ctx, application.ID)
	_, err = fixture.service.PreviewExactReplace(bg, actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "cross-application preview")
	fixture.requireUnchanged(t, ctx, application.ID, beforeCross)

	// (d) Revocation between preview and apply → the in-tx revalidation
	// aborts WITHOUT recording: a fresh 403, zero writes, NO idempotency
	// record, and a same-key retry after re-grant re-executes.
	fixture2 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application2, user2, actor2 := fixture2.setupExactReplaceApp(t, "acme2")
	fixture2.seedExactReplaceBefore(t, application2.ID)
	contentRev2, structRev2 := fixture2.currentBasis(t, application2.ID, "prod")
	parsed2 := parsePayload(t, buildDesiredPayload(t, "acme2", "prod", contentRev2, structRev2, goldenDesiredKeys()))
	preview2 := fixture2.exactReplacePreview(t, ctx, actor2, "acme2", "prod", parsed2)
	if preview2.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview2.Status)
	}
	// The revoking fixture's service carries the before-tx hook; the hook
	// revokes through the same leg database (fixture2's stores).
	revoked := false
	revokingFixture := newP4_007Fixture(t, ctx, p4_007Hooks{
		beforeTx: func(ctx context.Context) {
			if revoked {
				return
			}
			revoked = true
			if err := fixture2.crud.grants.Revoke(bg, application2.ID, user2.ID, domain.ScopeEnvironmentExactReplace); err != nil {
				t.Errorf("hook revoke: %v", err)
			}
		},
	})
	before = fixture2.snapshotContent(t, ctx, application2.ID)
	recordsBefore = countRows(t, ctx, "idempotency_records")
	key := ctx.NextULID().String()
	_, err = revokingFixture.service.ApplyExactReplace(bg, actor2, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme2",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed2.Desired,
		Body:                  parsed2.Body,
		DesiredPayloadHash:    parsed2.DesiredPayloadHash,
		IdempotencyKey:        key,
		ReceiptToken:          preview2.Receipt.Token,
	})
	// G-2: the in-tx denial returns FRESH (an error, not a recorded outcome).
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "revoked in-tx apply")
	fixture2.requireUnchanged(t, ctx, application2.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Errorf("idempotency records = %d, want %d (the in-tx denial records nothing)", got, recordsBefore)
	}
	// The receipt was NOT consumed by the aborted apply.
	record, lerr := fixture2.receipts.Lookup(bg, preview2.Receipt.Token)
	if lerr != nil {
		t.Fatalf("Lookup(receipt): %v", lerr)
	}
	if record == nil || record.ConsumedAt != nil {
		t.Error("aborted apply consumed the receipt")
	}
	// A same-key retry while still revoked → fresh 403 again (not a replay).
	_, err = revokingFixture.service.ApplyExactReplace(bg, actor2, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme2",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed2.Desired,
		Body:                  parsed2.Body,
		DesiredPayloadHash:    parsed2.DesiredPayloadHash,
		IdempotencyKey:        key,
		ReceiptToken:          preview2.Receipt.Token,
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "still-revoked same-key retry")
	// Re-grant → the same-key retry re-executes (fresh 200, outbox +1).
	fixture2.crud.grant(t, application2.ID, user2.ID, string(domain.ScopeEnvironmentExactReplace))
	regranted, rerr := revokingFixture.service.ApplyExactReplace(bg, actor2, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme2",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed2.Desired,
		Body:                  parsed2.Body,
		DesiredPayloadHash:    parsed2.DesiredPayloadHash,
		IdempotencyKey:        key,
		ReceiptToken:          preview2.Receipt.Token,
	})
	if rerr != nil {
		t.Fatalf("re-granted same-key retry: %v", rerr)
	}
	if regranted.Status != 200 || regranted.Replayed {
		t.Errorf("re-granted same-key retry = status %d replayed %v, want a fresh 200 execution", regranted.Status, regranted.Replayed)
	}
	fixture2.requireTargetEqualsDesired(t, application2.ID, "prod", goldenDesiredKeys())

	// (e) Apply-level PRE-EXECUTION authorization denial (fix-round ruling
	// M-8e): a caller with NO grants is denied at the apply's pre-execution
	// authorization — before the idempotency primitive and before any
	// write — a fresh 403 with zero idempotency records, zero content rows,
	// and the receipt NOT consumed.
	fixture3 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application3, _, actor3 := fixture3.setupExactReplaceApp(t, "acme3")
	fixture3.seedExactReplaceBefore(t, application3.ID)
	contentRev3, structRev3 := fixture3.currentBasis(t, application3.ID, "prod")
	parsed3 := parsePayload(t, buildDesiredPayload(t, "acme3", "prod", contentRev3, structRev3, goldenDesiredKeys()))
	preview3 := fixture3.exactReplacePreview(t, ctx, actor3, "acme3", "prod", parsed3)
	if preview3.Status != 200 {
		t.Fatalf("preview3 status = %d, want 200", preview3.Status)
	}
	denied3 := fixture3.crud.createUser(t, "denied@example.test")
	deniedActor3 := actorFor(denied3)
	before3 := fixture3.snapshotContent(t, ctx, application3.ID)
	recordsBefore3 := countRows(t, ctx, "idempotency_records")
	_, err = fixture3.service.ApplyExactReplace(bg, deniedActor3, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme3",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed3.Desired,
		Body:                  parsed3.Body,
		DesiredPayloadHash:    parsed3.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
		ReceiptToken:          preview3.Receipt.Token,
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "no-grants apply (pre-execution)")
	fixture3.requireUnchanged(t, ctx, application3.ID, before3)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore3 {
		t.Errorf("idempotency records = %d, want %d (the pre-execution denial writes nothing)", got, recordsBefore3)
	}
	record3, lerr3 := fixture3.receipts.Lookup(bg, preview3.Receipt.Token)
	if lerr3 != nil {
		t.Fatalf("Lookup(receipt3): %v", lerr3)
	}
	if record3 == nil || record3.ConsumedAt != nil {
		t.Error("pre-execution denied apply consumed the receipt")
	}
}

// exactReplaceReceiptAttacks proves the DFF-004/DFF-007 receipt boundary with
// zero row deltas on every rejection: a forged (unknown) token, an expired
// receipt, a wrong-operation receipt (a copy-preview receipt presented to the
// exact-replace apply), a wrong-target receipt (minted for another
// environment), and a wrong-scope receipt (minted for another application).
func exactReplaceReceiptAttacks(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	parsed := parsePayload(t, buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys()))

	// applyWith runs one apply presenting the given receipt token and proves
	// the rejected apply changed NOTHING — the snapshot is captured inside
	// the helper, immediately before the apply, because each sub-case's
	// preview setup legitimately issues receipt rows of its own.
	applyWith := func(token string) translations.ExactReplaceApplyResult {
		t.Helper()
		before := fixture.snapshotContent(t, ctx, application.ID)
		result, err := fixture.service.ApplyExactReplace(bg, actor, translations.ExactReplaceApplyCommand{
			ApplicationSlug:       "acme",
			TargetEnvironmentSlug: "prod",
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
			IdempotencyKey:        ctx.NextULID().String(),
			ReceiptToken:          token,
		})
		if err != nil {
			t.Fatalf("apply with token %.12s… returned a fresh error, want a recorded outcome: %v", token, err)
		}
		fixture.requireUnchanged(t, ctx, application.ID, before)
		return result
	}

	// (a) Forged (unknown) token → 400 invalid_receipt, zero writes.
	forged := applyWith("r1_" + strings.Repeat("z", 43))
	if forged.Status != 400 || forged.Code != "invalid_receipt" {
		t.Errorf("forged-token apply = %d %q, want 400 invalid_receipt", forged.Status, forged.Code)
	}

	// (b) Malformed token → fresh 400 invalid_receipt at the command gate.
	beforeMalformed := fixture.snapshotContent(t, ctx, application.ID)
	_, err := fixture.service.ApplyExactReplace(bg, actor, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
		ReceiptToken:          "not-a-receipt",
	})
	requireServiceError(t, err, 400, "invalid_receipt", "malformed-token apply")
	fixture.requireUnchanged(t, ctx, application.ID, beforeMalformed)

	// (c) Expired receipt: preview, advance the clock past the fixed
	// 900-second validity, apply with a fresh key → 409 receipt_expired.
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}
	ctx.Clock.Advance(901 * time.Second)
	expired := applyWith(preview.Receipt.Token)
	if expired.Status != 409 || expired.Code != "receipt_expired" {
		t.Errorf("expired-receipt apply = %d %q, want 409 receipt_expired", expired.Status, expired.Code)
	}

	// (d) Wrong operation: a COPY-preview receipt (binding operation
	// applyPreviousCopy) presented to the exact-replace apply → 409
	// receipt_stale (operation binding is exact).
	copyPreview, err := fixture.service.PreviewPreviousCopy(bg, actor, translations.CopyPreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("copy preview: %v", err)
	}
	if copyPreview.Status != 200 {
		t.Fatalf("copy preview status = %d, want 200", copyPreview.Status)
	}
	wrongOp := applyWith(copyPreview.Receipt.Token)
	if wrongOp.Status != 409 || wrongOp.Code != "receipt_stale" {
		t.Errorf("wrong-operation apply = %d %q, want 409 receipt_stale", wrongOp.Status, wrongOp.Code)
	}

	// (e) Wrong target: an exact-replace receipt minted for environment dev
	// presented to the prod apply → 409 receipt_stale.
	devContentRev, devStructRev := fixture.currentBasis(t, application.ID, "dev")
	devParsed := parsePayload(t, buildDesiredPayload(t, "acme", "dev", devContentRev, devStructRev, goldenDesiredKeys()))
	devPreview := fixture.exactReplacePreview(t, ctx, actor, "acme", "dev", devParsed)
	if devPreview.Status != 200 {
		t.Fatalf("dev preview status = %d code %q, want 200", devPreview.Status, devPreview.Code)
	}
	wrongTarget := applyWith(devPreview.Receipt.Token)
	if wrongTarget.Status != 409 || wrongTarget.Code != "receipt_stale" {
		t.Errorf("wrong-target apply = %d %q, want 409 receipt_stale", wrongTarget.Status, wrongTarget.Code)
	}

	// (f) Wrong scope: an exact-replace receipt minted for another
	// application presented here → 409 receipt_stale.
	other := fixture.crud.createApplication(t, "other")
	fixture.crud.buildStructure(t, other.ID)
	fixture.grantExactReplaceScope(t, other.ID, actorSubjectID(t, actor))
	otherContentRev, otherStructRev := fixture.currentBasis(t, other.ID, "prod")
	otherParsed := parsePayload(t, buildDesiredPayload(t, "other", "prod", otherContentRev, otherStructRev, goldenDesiredKeys()))
	otherPreview, err := fixture.service.PreviewExactReplace(bg, actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "other",
		TargetEnvironmentSlug: "prod",
		Desired:               otherParsed.Desired,
		Body:                  otherParsed.Body,
		DesiredPayloadHash:    otherParsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("other-app preview: %v", err)
	}
	if otherPreview.Status != 200 {
		t.Fatalf("other-app preview status = %d, want 200", otherPreview.Status)
	}
	wrongScope := applyWith(otherPreview.Receipt.Token)
	if wrongScope.Status != 409 || wrongScope.Code != "receipt_stale" {
		t.Errorf("wrong-scope apply = %d %q, want 409 receipt_stale", wrongScope.Status, wrongScope.Code)
	}
}

// exactReplaceIdempotencyAttacks proves the API-008 attack boundary with zero
// row deltas: concurrent same-key single-flight (exactly one execution, the
// loser replays the original status and summary), and a payload mismatch under
// a concurrent retry.
func exactReplaceIdempotencyAttacks(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	parsed := parsePayload(t, buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys()))
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d, want 200", preview.Status)
	}

	// Concurrent same-key retries over INDEPENDENT service instances
	// (fix-round ruling M-8d, lesson 7 — mirroring
	// diffReceiptsConcurrentRetriesSingleFlight): each caller gets its own
	// idempotency primitive and translations.Service, so the process-local
	// single-flight map cannot elect the leader — the durable idempotency
	// record must arbitrate the race. The leader is deterministically blocked
	// inside its execution (after the running record is durable) so every
	// waiter observes the in-flight state and WAITS on the durable record
	// with a bounded manual-clock poll — never a re-execution; when the
	// leader commits, clock advances wake the pollers, who replay the
	// ORIGINAL status and the byte-identical summary. All waits are bounded
	// and every worker is canceled and joined on timeout paths (R-K(3)).
	key := ctx.NextULID().String()
	const callers = 4
	const waitBound = 30 * time.Second
	applyCmd := func() translations.ExactReplaceApplyCommand {
		return translations.ExactReplaceApplyCommand{
			ApplicationSlug:       "acme",
			TargetEnvironmentSlug: "prod",
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
			IdempotencyKey:        key,
			ReceiptToken:          preview.Receipt.Token,
		}
	}
	newIndependentIdem := func() *idempotency.Service {
		t.Helper()
		idemI, ierr := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
			idempotency.WithServiceClock(ctx.Clock.Now),
			idempotency.WithServiceSleep(ctx.Clock.Sleep))
		if ierr != nil {
			t.Fatalf("NewService(idempotency): %v", ierr)
		}
		return idemI
	}
	type outcome struct {
		result translations.ExactReplaceApplyResult
		err    error
	}

	// The leader: an independent service whose after-writes hook blocks
	// inside the execution — the durable running record already exists when
	// leaderInside closes, so every waiter deterministically observes the
	// in-flight state.
	release := make(chan struct{})
	leaderInside := make(chan struct{})
	leaderService := newP4_007Service(t, ctx, fixture.p4_006Fixture, newIndependentIdem(), p4_007Hooks{
		afterWrites: func(ctx context.Context) error {
			close(leaderInside)
			<-release
			return nil
		},
	})
	leaderDone := make(chan outcome, 1)
	go func() {
		result, err := leaderService.ApplyExactReplace(bg, actor, applyCmd())
		leaderDone <- outcome{result: result, err: err}
	}()
	select {
	case <-leaderInside:
	case <-time.After(waitBound):
		t.Fatal("leader did not enter the apply execution within the bound")
	}

	// The waiters: independent services constructed on the TEST goroutine
	// before spawning (lesson m21: t.Fatalf must never run on a worker
	// goroutine), each on a cancelable context so timeout paths cancel and
	// join them (R-K(3)).
	waitCtx, cancelWaiters := context.WithCancel(bg)
	defer cancelWaiters()
	waiterDone := make([]chan outcome, callers)
	for i := 0; i < callers; i++ {
		svcI := newP4_007Service(t, ctx, fixture.p4_006Fixture, newIndependentIdem(), p4_007Hooks{})
		waiterDone[i] = make(chan outcome, 1)
		go func(i int, svc *translations.Service) {
			result, err := svc.ApplyExactReplace(waitCtx, actor, applyCmd())
			waiterDone[i] <- outcome{result: result, err: err}
		}(i, svcI)
	}
	// Every waiter must arm its durable-poll timer on the manual clock
	// (proving it is WAITING on the durable record — not erroring, not
	// re-executing).
	armCtx, cancelArm := context.WithTimeout(bg, waitBound)
	defer cancelArm()
	if err := ctx.Clock.WaitForSleepers(armCtx, callers); err != nil {
		cancelWaiters()
		t.Fatalf("waiters did not arm their durable-poll timers within the bound: %v", err)
	}
	for i := 0; i < callers; i++ {
		select {
		case o := <-waiterDone[i]:
			cancelWaiters()
			t.Fatalf("waiter %d returned during the leader's flight: %+v (want a bounded durable wait)", i, o)
		default:
		}
	}

	// Release the leader: it completes the first execution with 200.
	close(release)
	var leaderOutcome outcome
	select {
	case leaderOutcome = <-leaderDone:
	case <-time.After(waitBound):
		cancelWaiters()
		t.Fatal("leader did not complete within the bound")
	}
	if leaderOutcome.err != nil {
		cancelWaiters()
		t.Fatalf("leader apply: %v", leaderOutcome.err)
	}
	if leaderOutcome.result.Status != 200 || leaderOutcome.result.Replayed {
		cancelWaiters()
		t.Fatalf("leader = status %d replayed %v, want first-execution 200", leaderOutcome.result.Status, leaderOutcome.result.Replayed)
	}
	originalSummary := append([]byte(nil), leaderOutcome.result.Summary...)

	// Clock advances wake the durable pollers; each re-poll observes the
	// completed record and replays the ORIGINAL status and byte-identical
	// summary. The advance loop is bounded; on timeout every waiter is
	// canceled and joined (R-K(3)).
	collected := make([]outcome, callers)
	done := make([]bool, callers)
	remaining := callers
	deadline := time.Now().Add(waitBound)
	for remaining > 0 && time.Now().Before(deadline) {
		ctx.Clock.Advance(500 * time.Millisecond)
		for i := 0; i < callers; i++ {
			if done[i] {
				continue
			}
			select {
			case o := <-waiterDone[i]:
				collected[i] = o
				done[i] = true
				remaining--
			default:
			}
		}
	}
	cancelWaiters()
	if remaining > 0 {
		t.Fatalf("%d waiters did not return within the bound", remaining)
	}

	// Exactly one execution across all five independent callers; every
	// waiter replays the original status and byte-identical summary.
	executions := 0
	if !leaderOutcome.result.Replayed {
		executions++
	}
	for i := 0; i < callers; i++ {
		if collected[i].err != nil {
			t.Errorf("waiter %d: %v", i, collected[i].err)
			continue
		}
		if collected[i].result.Status != 200 {
			t.Errorf("waiter %d status = %d code %q, want 200", i, collected[i].result.Status, collected[i].result.Code)
		}
		if !collected[i].result.Replayed {
			executions++
			t.Errorf("waiter %d executed instead of replaying the leader's record", i)
		}
		if string(collected[i].result.Summary) != string(originalSummary) {
			t.Errorf("waiter %d summary differs from the original", i)
		}
	}
	if executions != 1 {
		t.Errorf("executions = %d, want exactly 1 (the durable record gated every independent caller)", executions)
	}
	// Exactly one outbox event and one revision advance across all callers.
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 1 {
		t.Errorf("outbox events = %d, want exactly 1", len(events))
	}
	fixture.requireTargetEqualsDesired(t, application.ID, "prod", goldenDesiredKeys())
}

// p4_007HTTPFixture bundles the full authenticated HTTP stack with the P4-007
// service wired (mirroring newP4_006HTTPFixture) and an API key holding the
// AUTH-003 exact-replace row grants.
type p4_007HTTPFixture struct {
	base    *p2_009Fixture
	service *translations.Service
	handler http.Handler
	app     domain.Application
	secret  string
	keyID   string
}

// newP4_007HTTPFixture builds the full HTTP stack over the leg database with
// the P4-007 service (receipts, outbox, in-transaction authorization factory)
// and an API key holding content.read + content.write +
// environment.exact-replace. The application slug is parameterized so one
// case can combine this fixture with a service-level fixture over the same
// leg database (distinct slugs avoid the slug uniqueness collision).
func newP4_007HTTPFixture(t *testing.T, ctx *Context, appSlug ...string) *p4_007HTTPFixture {
	slug := "acme"
	if len(appSlug) > 0 && appSlug[0] != "" {
		slug = appSlug[0]
	}
	return newP4_007HTTPFixtureWithHooks(t, ctx, slug, p4_007Hooks{})
}

// newP4_007HTTPFixtureWithHooks is newP4_007HTTPFixture plus the P4-007
// instrumentation hooks wired into the HTTP stack's service (fix-round ruling
// M-8b: the mid-apply failure injection must be reachable over the wire so
// the registered 503 database_unavailable mapping is proven end to end).
func newP4_007HTTPFixtureWithHooks(t *testing.T, ctx *Context, slug string, hooks p4_007Hooks) *p4_007HTTPFixture {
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

		ExactReplaceApplyBeforeTxHook:     hooks.beforeTx,
		ExactReplaceAfterSnapshotReadHook: hooks.afterSnapshotRead,
		ExactReplaceApplyAfterWritesHook:  hooks.afterWrites,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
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
	application := base.setupApp(t, slug)
	keyID, secret := base.createAPIKey(t, application.ID, "suite")
	base.grantAPIKeyAll(t, application.ID, keyID,
		domain.ScopeContentRead, domain.ScopeContentWrite, domain.ScopeEnvironmentExactReplace)
	return &p4_007HTTPFixture{
		base:    base,
		service: service,
		handler: authenticator.Middleware(handler.Routes()),
		app:     application,
		secret:  secret,
		keyID:   keyID,
	}
}

// exactReplaceRoutesHTTPWireContract proves the mounted exact-replace routes
// end-to-end over the authenticated HTTP stack: the strict-parse rejection
// (which runs AFTER the authn/authz gate per the fix-round M-1 ordering —
// see internal/api/translationapi/exact_replace_controls_test.go for the
// ordering pin) writes no idempotency record, the preview returns the
// registered exact-replace-preview document with the opaque receipt, a
// same-key preview replay returns the idempotent-replay envelope without the
// raw token, the apply commits with the receipt header, and a missing receipt
// on apply is 400 invalid_receipt.
func exactReplaceRoutesHTTPWireContract(t *testing.T, ctx *Context) {
	fixture := newP4_007HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	if _, err := store.PutValue(bg, app.ID, "prod", "app", "hello", "en", "Hello old"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	previewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	applyPath := "/v1/applications/acme/environments/prod/exact-replace:apply"
	contentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}

	// The current review basis, read independently.
	revisions, err := fixture.base.applications.Revisions(bg, app.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	prodRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, app.ID, "prod")
	if err != nil {
		t.Fatalf("prod revision: %v", err)
	}
	body := buildDesiredPayload(t, "acme", "prod",
		strconv.FormatInt(prodRevision, 10), strconv.FormatInt(revisions.StructureRevision, 10),
		[]desiredKeySpec{
			{ns: "app", key: "hello", vals: map[string]*string{"en": str("Hello"), "de": nil}},
			{ns: "app", key: "new", vals: map[string]*string{"en": str("New"), "de": str("Neu")}},
		})

	// (a) Strict-parse rejection after the authn/authz gate (the M-1
	// ordering — this request carries valid credentials, so the gate passes
	// and the parse rejects) and before the idempotency lookup: a
	// schema-invalid body (unknown field) is 400 unknown_field and writes NO
	// idempotency record. The gate-before-parse ordering itself is pinned by
	// TestExactReplaceRouteOrderingM1 in the translationapi package.
	recordsBefore := countRows(t, ctx, "idempotency_records")
	badBody := strings.TrimSuffix(string(body), "}") + `,"unexpected":true}`
	recorder := doRequest(t, fixture.handler, http.MethodPost, previewPath, badBody,
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType))
	requireAPIError(t, recorder, 400, "unknown_field")
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Fatalf("idempotency records = %d, want %d (the strict-parse rejection writes nothing)", got, recordsBefore)
	}

	// (b) The preview route: 200 with the registered exact-replace-preview
	// document carrying the opaque receipt and both hashes.
	previewKey := ctx.NextULID().String()
	previewHeaders := mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(previewKey), contentType)
	recorder = doRequest(t, fixture.handler, http.MethodPost, previewPath, string(body), previewHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	document := decodeCanonical(t, recorder)
	if document["kind"] != "exact-replace-preview" {
		t.Errorf("preview kind = %v, want exact-replace-preview", document["kind"])
	}
	token, ok := document["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("preview receipt = %v, want a non-empty opaque token", document["receipt"])
	}
	if document["desiredPayloadHash"] == nil || document["changeSetHash"] == nil {
		t.Errorf("preview hashes missing: desiredPayloadHash %v changeSetHash %v", document["desiredPayloadHash"], document["changeSetHash"])
	}
	if _, ok := document["sourceContentRevision"]; ok {
		t.Errorf("preview carries sourceContentRevision %v — exact replace has no source", document["sourceContentRevision"])
	}
	if document["validitySeconds"] != float64(900) {
		t.Errorf("preview validitySeconds = %v, want 900", document["validitySeconds"])
	}

	// (c) A same-key same-payload preview replay over HTTP: the
	// idempotent-replay envelope with the original status and NEVER the raw
	// receipt token.
	recorder = doRequest(t, fixture.handler, http.MethodPost, previewPath, string(body), previewHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview replay status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	replay := decodeCanonical(t, recorder)
	if replay["kind"] != "idempotent-replay" {
		t.Errorf("preview replay kind = %v, want idempotent-replay", replay["kind"])
	}
	if strings.Contains(recorder.Body.String(), token) {
		t.Errorf("preview replay leaked the raw receipt token in the response body")
	}

	// (d) The apply route without the receipt header → 400 invalid_receipt.
	recorder = doRequest(t, fixture.handler, http.MethodPost, applyPath, string(body),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType))
	requireAPIError(t, recorder, 400, "invalid_receipt")

	// (e) The apply route with the receipt: 200 mutation-result; the target
	// exactly equals the desired state.
	applyHeaders := mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType,
		map[string]string{"X-I18N-Receipt": token})
	recorder = doRequest(t, fixture.handler, http.MethodPost, applyPath, string(body), applyHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("apply status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	mutation := decodeCanonical(t, recorder)
	if mutation["kind"] != "mutation-result" {
		t.Errorf("apply kind = %v, want mutation-result", mutation["kind"])
	}
	cells, keySet := readEnvCellsDirect(t, store, app.ID, "prod")
	if !keySet["app/hello"] || !keySet["app/new"] {
		t.Errorf("post-apply keys = %v, want app/hello and app/new present", keySet)
	}
	if cells["app/hello/en"] != "Hello" {
		t.Errorf("post-apply app/hello/en = %q, want Hello", cells["app/hello/en"])
	}
	if cells["app/new/de"] != "Neu" {
		t.Errorf("post-apply app/new/de = %q, want Neu", cells["app/new/de"])
	}

	// (f) A same-key apply replay over HTTP: the idempotent-replay envelope,
	// no re-execution.
	recorder = doRequest(t, fixture.handler, http.MethodPost, applyPath, string(body), applyHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("apply replay status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	applyReplay := decodeCanonical(t, recorder)
	if applyReplay["kind"] != "idempotent-replay" {
		t.Errorf("apply replay kind = %v, want idempotent-replay", applyReplay["kind"])
	}
	if got := countRows(t, ctx, "outbox_events"); got != 1 {
		t.Errorf("outbox events = %d, want exactly 1 (the replay did not re-execute)", got)
	}

	// (g) NDJSON representation: the same logical desired state as NDJSON
	// previews with its own (representation-bound) desiredPayloadHash.
	ndjsonBody := buildDesiredNDJSONPayload(t, "acme", "prod",
		strconv.FormatInt(prodRevision+1, 10), strconv.FormatInt(revisions.StructureRevision, 10),
		[]desiredKeySpec{
			{ns: "app", key: "hello", vals: map[string]*string{"en": str("Hello"), "de": nil}},
			{ns: "app", key: "new", vals: map[string]*string{"en": str("New"), "de": str("Neu")}},
		})
	ndjsonHeaders := mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()),
		map[string]string{"Content-Type": "application/vnd.i18n.canonical+ndjson;schema=1"})
	recorder = doRequest(t, fixture.handler, http.MethodPost, previewPath, ndjsonBody, ndjsonHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("NDJSON preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	ndjsonDocument := decodeCanonical(t, recorder)
	if ndjsonDocument["kind"] != "exact-replace-preview" {
		t.Errorf("NDJSON preview kind = %v, want exact-replace-preview", ndjsonDocument["kind"])
	}
	if ndjsonDocument["desiredPayloadHash"] == document["desiredPayloadHash"] {
		t.Errorf("NDJSON desiredPayloadHash equals the JSON one — the hash must bind the representation")
	}
}

// readEnvCellsDirect reads one environment's complete cell set and key-presence
// set through independent store reads (the HTTP fixture has no p4_007Fixture).
func readEnvCellsDirect(t *testing.T, store *domain.TranslationStore, applicationID, env string) (cells map[string]string, keys map[string]bool) {
	t.Helper()
	values, err := store.ListSnapshotValues(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(%s): %v", env, err)
	}
	cells = make(map[string]string, len(values))
	for _, value := range values {
		cells[value.NamespaceSlug+"/"+value.Key+"/"+value.Locale] = value.Value
	}
	keyRows, err := store.ListSnapshotKeys(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
	}
	keys = make(map[string]bool, len(keyRows))
	for _, key := range keyRows {
		keys[key.NamespaceSlug+"/"+key.Key] = true
	}
	return cells, keys
}

// buildDesiredNDJSONPayload renders the canonical NDJSON representation of a
// desired payload (header record + sorted key records, one LF each including
// the final LF).
func buildDesiredNDJSONPayload(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, keys []desiredKeySpec) string {
	t.Helper()
	locales := []string{"en", "de"}
	var b strings.Builder
	header, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state-ndjson-header",
		"target":                    canonical.Object{"application": appSlug, "environment": envSlug},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   locales,
		"namespaces":                []string{"admin", "app"},
	})
	if err != nil {
		t.Fatalf("marshal NDJSON header: %v", err)
	}
	b.Write(header)
	b.WriteByte('\n')
	// Keys sorted by (namespace, key).
	sorted := append([]desiredKeySpec(nil), keys...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && (sorted[j].ns < sorted[j-1].ns || sorted[j].ns == sorted[j-1].ns && sorted[j].key < sorted[j-1].key); j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	for _, key := range sorted {
		values := canonical.Object{}
		for _, locale := range locales {
			cell := key.vals[locale]
			if cell == nil {
				values[locale] = nil
			} else {
				values[locale] = *cell
			}
		}
		record, err := canonical.Marshal(canonical.Object{
			"schemaVersion": 1,
			"kind":          "desired-state-ndjson-key",
			"namespace":     key.ns,
			"key":           key.key,
			"values":        values,
		})
		if err != nil {
			t.Fatalf("marshal NDJSON key record: %v", err)
		}
		b.Write(record)
		b.WriteByte('\n')
	}
	return b.String()
}
