package conformance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/idempotency"
)

// cli_diff_copy_idempotency_suite.go implements the P4-009 CLI
// diff/copy/replace idempotency verification (implementation plan P4-009,
// REQ API-008, CLT-004, DFF-004): the public client package runs the
// receipt-bound apply flows against the real production HTTP surface over
// real HTTP with real API-key credentials on both backend legs, proving the
// API-008 four-case rendering through the review family — same-key replay of
// the original result (marked), same-key different-payload 409, expired-key
// 410 without re-execution, receipt-expiry 409 handling, concurrent
// same-key single-flight, and the never-bypass-review refusal of an apply
// without a receipt.
//
// The case names match the registered e2e policy for
// "cli_diff_copy_idempotency" (scripts/build/summary/policy.go) exactly.

// CLIDiffCopyIdempotencySuite is the executable mapping for `make e2e
// SUITE=cli_diff_copy_idempotency`.
func CLIDiffCopyIdempotencySuite() Suite {
	return Suite{
		Name: "cli_diff_copy_idempotency",
		Cases: []Case{
			{Name: "apply_replay_original_result", Requirements: []string{"API-008", "CLT-004", "DFF-004"}, Run: cliApplyReplayOriginalResult},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008", "CLT-004"}, Run: cliApplyPayloadMismatch409},
			{Name: "expired_key_410", Requirements: []string{"API-008", "CLT-004"}, Run: cliApplyExpiredKey410},
			{Name: "receipt_expiry_409", Requirements: []string{"DFF-004", "API-008"}, Run: cliApplyReceiptExpiry409},
			{Name: "concurrent_same_key_single_flight", Requirements: []string{"API-008"}, Run: cliApplyConcurrentSingleFlight},
			{Name: "apply_without_receipt_refused", Requirements: []string{"DFF-004", "CLT-004"}, Run: cliApplyWithoutReceiptRefused},
		},
	}
}

// copyApplyFixture bundles one idempotency case's seeded copy session: the
// preview document (receipt + bound body fields) and the apply request.
type copyApplyFixture struct {
	env       *cliReviewCaseEnv
	document  *client.PreviewDocument
	applyBody client.CopyApplyRequest
}

// setupCopyApplySession seeds dev/prod, issues one copy preview through the
// public client, and returns the session's apply request — the exact body
// the preview output carries.
func setupCopyApplySession(t *testing.T, ctx *Context) *copyApplyFixture {
	t.Helper()
	env := setupCLIReviewCase(t, ctx)
	bg := context.Background()
	app := env.application.Slug
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")
	env.putValue(t, ctx, "prod", "app", "greeting", "en", "Hi")

	sourceRevision, targetRevision, structureRevision := env.copyBasis(t, "prod")
	preview, err := env.apiClient.PreviewPreviousCopy(bg, app, "prod", client.CopyPreviewRequest{
		SourceContentRevision: sourceRevision,
		TargetContentRevision: targetRevision,
		StructureRevision:     structureRevision,
	}, client.PreviewQuery{}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy: %v", err)
	}
	if preview.Replayed || preview.Document == nil {
		t.Fatalf("preview = %+v, want a first-execution document", preview)
	}
	document := preview.Document
	return &copyApplyFixture{
		env:      env,
		document: document,
		applyBody: client.CopyApplyRequest{
			SourceContentRevision: *document.SourceContentRevision,
			TargetContentRevision: document.TargetContentRevision,
			StructureRevision:     document.StructureRevision,
			ChangeSetHash:         document.ChangeSetHash,
		},
	}
}

// cliApplyReplayOriginalResult proves API-008 replay through the copy apply:
// the same ULID key with the same payload (body + receipt) replays the
// original result marked as a replay, and the stored state reflects exactly
// one execution.
func cliApplyReplayOriginalResult(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug
	key := ctx.NextULID().String()

	first, replayed, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if replayed {
		t.Fatal("first apply replayed = true, want false")
	}
	if _, ok := first.(*client.MutationResultEnvelope); !ok {
		t.Fatalf("first result type = %T, want *MutationResultEnvelope", first)
	}

	// The same key with the same payload replays the original result,
	// marked as a replay.
	second, replayed, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("replay apply: %v", err)
	}
	if !replayed {
		t.Fatal("same-key same-payload replayed = false, want true")
	}
	replayEnvelope, ok := second.(*client.IdempotentReplayEnvelope)
	if !ok {
		t.Fatalf("replay result type = %T, want *IdempotentReplayEnvelope", second)
	}
	if replayEnvelope.Operation != "applyPreviousCopy" || replayEnvelope.OriginalStatus != 200 {
		t.Errorf("replay envelope = %+v, want operation applyPreviousCopy originalStatus 200", replayEnvelope)
	}

	// H-4 execution counter: the durable outbox environment-replaced event
	// count proves the mirror landed EXACTLY ONCE — a second execution would
	// append a second event (a value equality cannot show this).
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after first apply + replay = %d, want exactly 1 (the replay re-executed nothing)", count)
	}

	// No re-execution: the mirror landed exactly once (the target content
	// revision advanced exactly once by the apply).
	if value, found := session.env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello (one execution)", value, found)
	}
	environments, err := session.env.apiClient.ListEnvironments(bg, app)
	if err != nil {
		t.Fatalf("ListEnvironments: %v", err)
	}
	prod := client.FindEnvironment(environments, "prod")
	if prod == nil {
		t.Fatal("prod environment not found after the apply")
	}
	// The apply advanced the target content revision exactly once from the
	// preview's bound target revision; a re-execution would have advanced it
	// again (or failed on the consumed receipt). The revision after the
	// replay must equal the revision the first apply produced — captured by
	// re-reading after a SECOND same-key replay below.
	revisionAfterReplay := prod.ContentRevision
	if revisionAfterReplay == session.document.TargetContentRevision {
		t.Errorf("post-apply target content revision = %q, want it advanced past the bound %q (the apply landed)", revisionAfterReplay, session.document.TargetContentRevision)
	}
	// One more same-key replay changes neither the event count nor the
	// revision — the counter and the revision are both execution counters.
	if _, replayed, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	}); err != nil || !replayed {
		t.Errorf("third apply: replayed = %t err = %v, want a clean replay", replayed, err)
	}
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after a second replay = %d, want still exactly 1", count)
	}
	environments, err = session.env.apiClient.ListEnvironments(bg, app)
	if err != nil {
		t.Fatalf("ListEnvironments after second replay: %v", err)
	}
	if prod := client.FindEnvironment(environments, "prod"); prod == nil || prod.ContentRevision != revisionAfterReplay {
		t.Errorf("target content revision after a second replay = %+v, want unchanged %q", prod, revisionAfterReplay)
	}
}

// cliApplyPayloadMismatch409 proves the API-008 payload-mismatch rule through
// the copy apply: the same key with a different payload body is rejected 409
// idempotency_payload_mismatch and never executes.
func cliApplyPayloadMismatch409(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug
	key := ctx.NextULID().String()

	if _, _, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	}); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// The same key with a DIFFERENT payload (a different declared target
	// revision changes the canonical body bytes and therefore the payload
	// hash) is a 409 idempotency_payload_mismatch.
	mismatched := session.applyBody
	mismatched.TargetContentRevision = "999"
	_, _, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", mismatched, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("payload-mismatch err = %v, want a classified *client.Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != client.CodeIdempotencyPayloadMismatch {
		t.Errorf("payload mismatch = status %d code %q, want 409 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyPayloadMismatch)
	}
	if clientErr.ExitCode() != client.ExitConflict {
		t.Errorf("payload-mismatch exit code = %d, want %d", clientErr.ExitCode(), client.ExitConflict)
	}
	// H-4 execution counter: the mismatched apply never executed — the
	// durable event count stays at the one the first apply appended.
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after the payload-mismatch 409 = %d, want still exactly 1 (the rejected apply executed nothing)", count)
	}
}

// cliApplyExpiredKey410 proves the API-008 expiry boundary through the copy
// apply: at the key's retention expiry the same key is rejected 410
// idempotency_key_expired as a fresh structured error (not a replay) and the
// stored state is untouched — the expired key is never silently re-executed.
func cliApplyExpiredKey410(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug

	// The caller supplies one canonical ULID generated at the leg's manual
	// clock instant, so the server computes its retention expiry from a
	// timestamp the test controls.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	if _, _, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := session.env.fixture.idem.Policy().ExpiryAt(keyULID)

	// Just before expiry the same key replays the original result.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	_, replayed, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("just-before-expiry apply: %v", err)
	}
	if !replayed {
		t.Error("just before expiry: replayed = false, want a replay")
	}

	// At expiry the same key is a fresh 410 structured error, never a
	// replay and never a re-execution.
	ctx.Clock.Set(expiry)
	_, _, err = session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: key,
	})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("at-expiry apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.Status != 410 || clientErr.Code != client.CodeIdempotencyKeyExpired {
		t.Errorf("at-expiry = status %d code %q, want 410 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyKeyExpired)
	}
	if clientErr.Replayed {
		t.Error("at-expiry error must not be marked as a replay")
	}
	if clientErr.ExitCode() != client.ExitGone {
		t.Errorf("at-expiry exit code = %d, want %d", clientErr.ExitCode(), client.ExitGone)
	}

	// H-4 execution counter: exactly one execution across the whole expiry
	// boundary — the first apply appended one event, the just-before-expiry
	// replay and the at-expiry 410 appended none.
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events across the expiry boundary = %d, want exactly 1 (no re-execution at any leg)", count)
	}

	// No re-execution: the stored value is untouched.
	if value, found := session.env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello" {
		t.Errorf("prod greeting/en after expiry = %q (found %t), want Hello (no re-execution)", value, found)
	}
}

// cliApplyReceiptExpiry409 proves the DFF-004 fixed receipt validity through
// the copy apply: a receipt presented after its fixed 900-second window is
// rejected 409 receipt_expired even though its audit record remains
// retained, and a fresh key does not rescue it — the only recovery is a
// fresh preview.
func cliApplyReceiptExpiry409(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug

	// Advance the manual clock past the receipt's fixed 900-second validity
	// (issuedAt + 901s). The idempotency key is generated AFTER the advance
	// (a fresh key at the current time), so the rejection under test is the
	// receipt's expiry, not the key's.
	ctx.Clock.Set(ctx.Clock.Now().Add(901 * time.Second))
	freshKey := ctx.NextULID().String()
	_, _, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: session.document.Receipt, IdempotencyKey: freshKey,
	})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("expired-receipt apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != client.CodeReceiptExpired {
		t.Errorf("expired receipt = status %d code %q, want 409 %q", clientErr.Status, clientErr.Code, client.CodeReceiptExpired)
	}
	if clientErr.ExitCode() != client.ExitConflict {
		t.Errorf("expired-receipt exit code = %d, want %d", clientErr.ExitCode(), client.ExitConflict)
	}
	// H-4 execution counter: the expired-receipt apply executed nothing — no
	// environment-replaced event was ever appended on this stream.
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 0 {
		t.Errorf("environment-replaced events after the expired-receipt 409 = %d, want 0 (nothing was applied)", count)
	}
	// Nothing was applied: prod still holds its pre-apply value.
	if value, found := session.env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hi" {
		t.Errorf("prod greeting/en = %q (found %t), want Hi (the expired receipt applied nothing)", value, found)
	}
}

// cliApplyConcurrentSingleFlight proves API-008 single-flight coordination
// through the copy apply: N concurrent applies carrying one ULID key, one
// payload, and one receipt execute exactly once and every other caller
// replays the original result. The outcome is timing-independent — whether
// the callers truly overlap (single-flight: one leader, the rest wait and
// replay) or arrive sequentially (the first records, the rest replay the
// recorded result) — so exactly one first-execution and N-1 replays is
// deterministic.
func cliApplyConcurrentSingleFlight(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug
	key := ctx.NextULID().String()

	const callers = 6
	start := make(chan struct{})
	type outcome struct {
		replayed bool
		err      error
	}
	results := make(chan outcome, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, replayed, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
				Receipt: session.document.Receipt, IdempotencyKey: key,
			})
			results <- outcome{replayed: replayed, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	executions, replays := 0, 0
	for result := range results {
		if result.err != nil {
			t.Errorf("concurrent apply: %v", result.err)
			continue
		}
		if result.replayed {
			replays++
		} else {
			executions++
		}
	}
	if executions != 1 {
		t.Errorf("first-executions = %d, want exactly 1 (single-flight)", executions)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}

	// H-4 execution counter: N concurrent applies carrying one key appended
	// EXACTLY ONE durable environment-replaced event — the single-flight
	// execution counter a second mirror execution would increment.
	if count := session.env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after %d concurrent applies = %d, want exactly 1 (single-flight)", callers, count)
	}

	// No re-execution: the mirror landed exactly once.
	if value, found := session.env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello (one execution)", value, found)
	}
}

// cliApplyWithoutReceiptRefused proves the never-bypass-review rule through
// the public client: an apply without a receipt (or with a malformed one) is
// refused CLIENT-SIDE as a usage error before any network call — the CLI
// never offers an apply path without the preview's capability (DFF-004).
func cliApplyWithoutReceiptRefused(t *testing.T, ctx *Context) {
	session := setupCopyApplySession(t, ctx)
	bg := context.Background()
	app := session.env.application.Slug

	// An apply with no receipt at all is a local usage error (exit 2), not a
	// network round trip the server would answer.
	_, _, err := session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		IdempotencyKey: ctx.NextULID().String(),
	})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("receipt-less apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.Status != 0 {
		t.Errorf("receipt-less apply status = %d, want 0 (a local refusal, no HTTP response)", clientErr.Status)
	}
	if clientErr.ExitCode() != client.ExitUsage {
		t.Errorf("receipt-less apply exit code = %d, want %d", clientErr.ExitCode(), client.ExitUsage)
	}

	// A malformed receipt token is refused the same way.
	_, _, err = session.env.apiClient.ApplyPreviousCopy(bg, app, "prod", session.applyBody, client.ApplyOptions{
		Receipt: "r1_notavalidtoken", IdempotencyKey: ctx.NextULID().String(),
	})
	if !errors.As(err, &clientErr) {
		t.Fatalf("malformed-receipt apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.ExitCode() != client.ExitUsage {
		t.Errorf("malformed-receipt apply exit code = %d, want %d", clientErr.ExitCode(), client.ExitUsage)
	}

	// The exact-replace apply enforces the same rule.
	_, _, err = session.env.apiClient.ApplyExactReplace(bg, app, "prod", []byte(`{"schemaVersion":1}`), client.CanonicalJSONMediaType, client.ApplyOptions{
		IdempotencyKey: ctx.NextULID().String(),
	})
	if !errors.As(err, &clientErr) {
		t.Fatalf("receipt-less exact-replace apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.ExitCode() != client.ExitUsage {
		t.Errorf("receipt-less exact-replace apply exit code = %d, want %d", clientErr.ExitCode(), client.ExitUsage)
	}

	// Nothing was applied by any of the refused calls.
	if value, found := session.env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hi" {
		t.Errorf("prod greeting/en = %q (found %t), want Hi (no refused call reached the server)", value, found)
	}
}
