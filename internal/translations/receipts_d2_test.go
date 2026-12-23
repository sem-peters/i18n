package translations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the P4-003 fix round D2 proving tests for the
// internal/translations scope (coordinator rulings D-2 hash side, D-3, m3,
// m5, m11, m12 — recorded in ADR-0053): the exact-string limit payload
// hash, the route-family cursor receipt rule at the service seam, the
// operation-parameterized cursor-continuation receipt check, the
// recorded-failure classification/propagation, and the unified
// recorded-failure resourceId. The dual-backend discipline matches the
// rest of this package (SQLite always, PostgreSQL when
// I18N_CONFORMANCE_POSTGRES_DSN is set).

// TestPreviewPayloadHashExactLimitSpelling proves the m3 payload-hash rule
// as a pure function: the limit is hashed as the EXACT wire string, so
// wire-distinct spellings (?limit=007 vs ?limit=7) produce different
// payload hashes, an explicitly present limit differs from an absent one,
// and direct service callers (LimitRaw empty) fall back to the canonical
// decimal spelling. It also pins the D-2 hash side: no accepted field is
// dropped — a non-empty namespaceSlug filter changes the hash.
func TestPreviewPayloadHashExactLimitSpelling(t *testing.T) {
	base := PreviewDiffCommand{
		ApplicationSlug:               "acme",
		SourceEnvironmentSlug:         "dev",
		TargetEnvironmentSlug:         "prod",
		ExpectedSourceContentRevision: "1",
		ExpectedTargetContentRevision: "2",
		ExpectedStructureRevision:     "3",
	}
	hash := func(cmd PreviewDiffCommand) string {
		t.Helper()
		h, err := previewPayloadHash(cmd, receipts.OperationPreviewDiff, RouteDiffPreview,
			contentSchemaDiffPreviewRequest, map[string]string{"applicationSlug": "acme"}, "application:acme")
		if err != nil {
			t.Fatalf("previewPayloadHash: %v", err)
		}
		return h
	}
	withLimit := func(raw string) PreviewDiffCommand {
		cmd := base
		cmd.Limit = 7
		cmd.LimitSet = true
		cmd.LimitRaw = raw
		return cmd
	}

	// Determinism: identical commands hash identically.
	if hash(base) != hash(base) {
		t.Error("identical commands produced different payload hashes")
	}
	// m3: wire-distinct limit spellings hash differently.
	if hash(withLimit("007")) == hash(withLimit("7")) {
		t.Error("?limit=007 and ?limit=7 produced the same payload hash, want different")
	}
	if hash(withLimit("7")) == hash(base) {
		t.Error("present limit hashed identically to absent limit")
	}
	// An explicit limit=0 (LimitSet) differs from an absent limit.
	explicitZero := base
	explicitZero.LimitSet = true
	explicitZero.LimitRaw = "0"
	if hash(explicitZero) == hash(base) {
		t.Error("explicit limit=0 hashed identically to absent limit")
	}
	// Direct service callers (LimitRaw empty) fall back to the canonical
	// decimal spelling — identical to the wire spelling "7", distinct from
	// the "007" spelling.
	direct := base
	direct.Limit = 7
	direct.LimitSet = true
	if hash(direct) != hash(withLimit("7")) {
		t.Error("canonical decimal fallback differs from the wire spelling \"7\"")
	}
	if hash(direct) == hash(withLimit("007")) {
		t.Error("canonical decimal fallback collides with the \"007\" spelling")
	}
	// D-2 hash side: no accepted field is dropped — the namespaceSlug
	// filter is hashed, so two requests differing only by the filter
	// produce different hashes.
	withNamespace := base
	withNamespace.NamespaceSlug = "app"
	if hash(withNamespace) == hash(base) {
		t.Error("namespaceSlug filter dropped from the payload hash")
	}
}

// TestPreviewDiffLimitSpellingPayloadMismatch proves m3 end to end at the
// service seam on both backends: a same-key retry whose only difference is
// the limit's wire spelling is a 409 idempotency_payload_mismatch — never a
// silent replay — while an ordinary retry of the original spelling replays.
func TestPreviewDiffLimitSpellingPayloadMismatch(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			key := nextPreviewKey(t, fixture)
			base := PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        key,
				Limit:                 7,
				LimitSet:              true,
			}
			// First execution with the wire spelling ?limit=007.
			first := base
			first.LimitRaw = "007"
			result, err := fixture.service.PreviewDiff(bg, actor, first)
			if err != nil {
				t.Fatalf("PreviewDiff(007): %v", err)
			}
			if result.Status != 200 || result.Replayed {
				t.Fatalf("first = %+v, want first-execution 200", result)
			}
			// The same key with the wire-distinct spelling ?limit=7 is a
			// 409 payload mismatch (m3), not a silent replay.
			second := base
			second.LimitRaw = "7"
			_, err = fixture.service.PreviewDiff(bg, actor, second)
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
				t.Fatalf("spelling-change error = %v, want 409 idempotency_payload_mismatch", err)
			}
			// An ordinary retry of the ORIGINAL spelling replays.
			retry, err := fixture.service.PreviewDiff(bg, actor, first)
			if err != nil {
				t.Fatalf("PreviewDiff(retry): %v", err)
			}
			if !retry.Replayed || retry.Status != 200 {
				t.Errorf("retry = %+v, want replayed 200", retry)
			}
		})
	}
}

// TestDiffValuesRejectsReceiptBoundCursor proves the D-3 receipt-less side
// at the service seam on both backends: a cursor carrying a receipt binding
// (issued by a preview) is rejected 400 on the P4-002 presentations, while
// the P4-002 routes' own receipt-less cursors keep working unchanged.
func TestDiffValuesRejectsReceiptBoundCursor(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			// The P4-002 receipt-less pagination session keeps working.
			page, err := fixture.service.DiffValues(bg, actor, cmd, "", 1)
			if err != nil {
				t.Fatalf("DiffValues(first): %v", err)
			}
			if page.NextCursor == "" {
				t.Fatal("seed produced too few details for a cursor")
			}
			if _, err := fixture.service.DiffValues(bg, actor, cmd, page.NextCursor, 1); err != nil {
				t.Errorf("P4-002 receipt-less cursor rejected: %v", err)
			}

			// A receipt-bound review cursor (from a preview issuance) is
			// rejected 400 on the P4-002 presentations (D-3) — the R-F
			// bypass is closed at the service seam as defense in depth.
			preview, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			if preview.NextCursor == "" {
				t.Fatal("preview produced no next cursor")
			}
			_, err = fixture.service.DiffValues(bg, actor, cmd, preview.NextCursor, 1)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			_, err = fixture.service.DiffKeys(bg, actor, cmd, preview.NextCursor, 1)
			requireServiceError(t, err, 400, CodeInvalidArgument)
		})
	}
}

// TestPreviewReviewCursorReceiptBinding proves the D-3 receipt-bound side
// at the service seam on both backends: a receipt-bound cursor is accepted
// on the review presentations only together with the MATCHING receipt; a
// different receipt, no receipt, or a receipt-less P4-002 cursor are all
// rejected 400.
func TestPreviewReviewCursorReceiptBinding(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			preview, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			token := preview.Receipt.Token
			cursor := preview.NextCursor
			if cursor == "" {
				t.Fatal("preview produced no next cursor")
			}
			reviewCmd := func(cursor, receiptToken string) PreviewReviewCommand {
				return PreviewReviewCommand{
					ApplicationSlug:       application.Slug,
					SourceEnvironmentSlug: "dev",
					TargetEnvironmentSlug: "prod",
					Limit:                 1,
					Cursor:                cursor,
					ReceiptToken:          receiptToken,
				}
			}

			// Matching receipt-bound cursor + matching receipt → a 200 page.
			page, err := fixture.service.PreviewDiffValues(bg, actor, reviewCmd(cursor, token))
			if err != nil {
				t.Fatalf("PreviewDiffValues(matching): %v", err)
			}
			if len(page.Values) == 0 {
				t.Error("matching review page carried no values")
			}

			// Receipt-bound cursor + a DIFFERENT well-formed receipt → 400.
			other := "r1_" + strings.Repeat("B", 43)
			_, err = fixture.service.PreviewDiffValues(bg, actor, reviewCmd(cursor, other))
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// Receipt-bound cursor + NO receipt → 400.
			_, err = fixture.service.PreviewDiffValues(bg, actor, reviewCmd(cursor, ""))
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// A receipt-less P4-002 cursor + the matching receipt → 400
			// (D-3 both directions).
			diffCmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}
			p4002, err := fixture.service.DiffValues(bg, actor, diffCmd, "", 1)
			if err != nil {
				t.Fatalf("DiffValues: %v", err)
			}
			if p4002.NextCursor == "" {
				t.Fatal("P4-002 page produced no cursor")
			}
			_, err = fixture.service.PreviewDiffValues(bg, actor, reviewCmd(p4002.NextCursor, token))
			requireServiceError(t, err, 400, CodeInvalidArgument)
		})
	}
}

// TestPreviewDiffCopyOperationContinuationRejected proves the P4-006
// coordinator pin 2 guard on the continuation path, on both backends: the
// P4-004 fix round F-2(c) guard keyed on first-page (cursor-absent) requests
// only, so a cursor continuation carrying the copy operation could still
// reach the issuance handler. Pin 2 keys the guard on the OPERATION BEING
// ISSUED on every path: a continuation carrying applyPreviousCopy is rejected
// at the command gate with the registered 400 validation_failed and writes
// ZERO receipt rows — copy-review continuations run on the dedicated
// copy-preview route family (P4-006), which issues exclusively through
// PlanPreviousCopy. The copy-review receipt is constructed the way the
// copy-preview flow issues it — directly through the receipts service from
// the PlanPreviousCopy artifact's binding — so the rejection is proven
// against a REAL, valid copy receipt, not a synthetic token.
func TestPreviewDiffCopyOperationContinuationRejected(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			countReceiptRows := func() int {
				var n int
				if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&n); err != nil {
					t.Fatalf("count receipt rows: %v", err)
				}
				return n
			}

			// Issue the copy-review receipt the way the P4-006 copy-preview
			// flow issues it: from the PlanPreviousCopy artifact's binding
			// (DFF-003 enforced in-snapshot), directly through the receipts
			// service.
			plan, err := fixture.service.PlanPreviousCopy(bg, actor, CopyPlanCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("PlanPreviousCopy: %v", err)
			}
			receiptService, err := receipts.NewService(handle.DB, handle.Backend,
				receipts.WithServiceClock(fixture.clock.Now))
			if err != nil {
				t.Fatalf("NewService(receipts): %v", err)
			}
			issued, err := receiptService.Issue(bg, plan.ReceiptBinding())
			if err != nil {
				t.Fatalf("Issue(copy binding): %v", err)
			}
			if issued.Record.Binding.Operation != receipts.OperationApplyPreviousCopy {
				t.Fatalf("binding operation = %q, want %q", issued.Record.Binding.Operation, receipts.OperationApplyPreviousCopy)
			}

			// The continuation cursor is constructed bound to that receipt
			// and to the current snapshot fingerprint, positioned after the
			// first value detail — the same cursor a first page would have
			// produced.
			diff, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}
			if len(diff.Result.Values) < 2 {
				t.Fatalf("seeded diff has %d value details, want at least 2 for a continuation", len(diff.Result.Values))
			}
			first := diff.Result.Values[0]
			cursor, err := encodeDiffCursor(diffCursor{
				Kind:             DiffKindValues,
				Application:      application.Slug,
				Source:           "dev",
				Target:           "prod",
				Snapshot:         diffSnapshotFingerprint(diff),
				Namespace:        first.NamespaceSlug,
				Key:              first.Key,
				Locale:           first.Locale,
				ReceiptHash:      receipts.HashToken(issued.Token),
				ReceiptExpiresAt: issued.Record.ExpiresAt.UTC().Format(time.RFC3339Nano),
			})
			if err != nil {
				t.Fatalf("encodeDiffCursor: %v", err)
			}

			before := countReceiptRows()
			// Pin 2: the continuation carrying the copy operation is
			// rejected at the command gate — cursor presence no longer
			// opens the gate — and mints nothing.
			_, err = fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				Operation:             receipts.OperationApplyPreviousCopy,
				IdempotencyKey:        nextPreviewKey(t, fixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
				Cursor:                cursor,
				ReceiptToken:          issued.Token,
			})
			requireServiceError(t, err, 400, "validation_failed")
			if after := countReceiptRows(); after != before {
				t.Fatalf("receipt rows = %d after the rejected continuation, want %d (zero rows written)", after, before)
			}

			// Pin 2 stale-basis path: the former residual hole was the
			// stale-basis route (PreviewDiff → previewStaleBasisHandler →
			// previewIssueHandler → IssueTx) minting an operation-bound
			// receipt without the first-page check. A stale declared basis
			// plus the copy operation is rejected at the same command gate
			// before any path selection, and mints nothing.
			_, err = fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:               application.Slug,
				SourceEnvironmentSlug:         "dev",
				TargetEnvironmentSlug:         "prod",
				Operation:                     receipts.OperationApplyPreviousCopy,
				IdempotencyKey:                nextPreviewKey(t, fixture),
				ExpectedTargetContentRevision: "999999",
				Cursor:                        cursor,
				ReceiptToken:                  issued.Token,
			})
			requireServiceError(t, err, 400, "validation_failed")
			if after := countReceiptRows(); after != before {
				t.Fatalf("receipt rows = %d after the rejected stale-basis continuation, want %d (zero rows written)", after, before)
			}

			// Positive control: a plain diff-review continuation (operation
			// previewDiff) still works on the same cursor shape — the guard
			// is operation-specific, not cursor-specific.
			diffReceipt, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
			})
			if err != nil {
				t.Fatalf("PreviewDiff(first page): %v", err)
			}
			cont, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
				Limit:                 1,
				LimitSet:              true,
				LimitRaw:              "1",
				Cursor:                diffReceipt.NextCursor,
				ReceiptToken:          diffReceipt.Receipt.Token,
			})
			if err != nil {
				t.Fatalf("PreviewDiff(diff-review continuation): %v", err)
			}
			if cont.Status != 200 {
				t.Fatalf("diff-review continuation status = %d code %q, want 200", cont.Status, cont.Code)
			}
			if cont.Receipt.Record.Binding.Operation != receipts.OperationPreviewDiff {
				t.Errorf("continued receipt binding operation = %q, want %q",
					cont.Receipt.Record.Binding.Operation, receipts.OperationPreviewDiff)
			}
		})
	}
}

// TestPreviewIssueHandlerChokePointRejectsForeignOperation proves the pin 2
// defense-in-depth backstop directly, on both backends: previewIssueHandler
// is the single IssueTx choke point of the PreviewDiff flow, and it re-asserts
// the guard on the OPERATION BEING ISSUED — a handler handed a foreign
// (copy-operation) binding records a 400 validation_failed outcome and mints
// NOTHING, even when called directly with an otherwise valid binding. This is
// the test with teeth for the stale-basis residual gap (ADR-0054): the former
// hole reached IssueTx through exactly this handler with a binding built
// in-transaction.
func TestPreviewIssueHandlerChokePointRejectsForeignOperation(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			plan, err := fixture.service.PlanPreviousCopy(bg, actor, CopyPlanCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("PlanPreviousCopy: %v", err)
			}
			foreignBinding := plan.ReceiptBinding()
			if foreignBinding.Operation != receipts.OperationApplyPreviousCopy {
				t.Fatalf("binding operation = %q, want %q", foreignBinding.Operation, receipts.OperationApplyPreviousCopy)
			}

			countReceiptRows := func() int {
				var n int
				if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&n); err != nil {
					t.Fatalf("count receipt rows: %v", err)
				}
				return n
			}
			before := countReceiptRows()

			// Drive the choke point directly inside a real transaction with
			// the foreign binding — the exact call the former stale-basis
			// hole made.
			handler := fixture.service.previewIssueHandler(application, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			}, DiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			}, receipts.OperationApplyPreviousCopy, previewResourceID(PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			}), foreignBinding, &previewIssuance{})
			tx, err := handle.DB.BeginTx(bg, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			outcome, err := handler(bg, tx)
			if err != nil {
				t.Fatalf("handler error: %v", err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if outcome.Status != 400 {
				t.Fatalf("outcome status = %d, want 400 (summary %s)", outcome.Status, outcome.Summary)
			}
			if outcome.Failure == nil || outcome.Failure.Code != "validation_failed" {
				t.Fatalf("outcome failure = %+v, want code validation_failed", outcome.Failure)
			}
			if after := countReceiptRows(); after != before {
				t.Fatalf("receipt rows = %d after the choke-point rejection, want %d (zero rows written)", after, before)
			}
		})
	}
}

// TestRecordedCursorFailureClassification proves the m11 classification
// contract of the cursor-decode failure path: a classified rejection
// becomes the recorded failure outcome routed into DoTx (ok=false, nil
// error — a retry replays it), while an UNCLASSIFIED error is propagated as
// the error return so a zero Outcome can never be routed into DoTx (which
// would poison the record with recovery_required).
func TestRecordedCursorFailureClassification(t *testing.T) {
	resourceID := boundResourceID("diff", "acme/dev/prod")

	// Classified rejection → recorded outcome, ok=false, nil error.
	classified := newError(400, CodeInvalidArgument, fmt.Errorf("cursor: bad"))
	outcome, ok, err := recordedCursorFailure(classified, resourceID)
	if err != nil {
		t.Fatalf("classified error propagated: %v", err)
	}
	if ok {
		t.Error("ok = true, want false")
	}
	if outcome.Status != 400 {
		t.Errorf("outcome status = %d, want 400", outcome.Status)
	}
	if outcome.Failure == nil || outcome.Failure.Code != CodeInvalidArgument {
		t.Errorf("outcome failure = %+v, want code %q", outcome.Failure, CodeInvalidArgument)
	}
	// m12: the recorded summary carries the real resourceId.
	var summary map[string]any
	if err := json.Unmarshal(outcome.Summary, &summary); err != nil {
		t.Fatalf("parse recorded summary: %v", err)
	}
	if summary["resourceId"] != resourceID {
		t.Errorf("summary resourceId = %v, want %q", summary["resourceId"], resourceID)
	}

	// Unclassified error → propagated; the zero Outcome is never routed.
	unclassified := fmt.Errorf("storage: connection reset")
	outcome, ok, err = recordedCursorFailure(unclassified, resourceID)
	if err == nil {
		t.Fatal("unclassified error swallowed, want propagation")
	}
	if !errors.Is(err, unclassified) {
		t.Errorf("propagated error = %v, want the original error", err)
	}
	if ok {
		t.Error("ok = true, want false")
	}
	if outcome.Status != 0 || outcome.Summary != nil || outcome.Failure != nil {
		t.Errorf("unclassified outcome = %+v, want the zero Outcome", outcome)
	}
}

// TestRecordedFailureBuildersConsistentResourceID proves the m12
// unification: the same logical failure recorded through either
// recorded-failure builder produces byte-identical summaries on the real
// resourceId, so byte-identical replays are consistent (API-008).
func TestRecordedFailureBuildersConsistentResourceID(t *testing.T) {
	resourceID := boundResourceID("diff", "acme/dev/prod")

	classified := newError(409, CodeDiffSnapshotChanged, fmt.Errorf("stale basis"))
	fromClassifier, err := previewRecordedFailure(classified, resourceID)
	if err != nil {
		t.Fatalf("previewRecordedFailure: %v", err)
	}
	fromBuilder := recordedFailureOutcome(409, CodeDiffSnapshotChanged, resourceID)
	if fromClassifier.Status != fromBuilder.Status {
		t.Errorf("status = %d vs %d", fromClassifier.Status, fromBuilder.Status)
	}
	if !bytes.Equal(fromClassifier.Summary, fromBuilder.Summary) {
		t.Errorf("summaries differ:\n classifier: %s\n builder:    %s", fromClassifier.Summary, fromBuilder.Summary)
	}
	var summary map[string]any
	if err := json.Unmarshal(fromClassifier.Summary, &summary); err != nil {
		t.Fatalf("parse summary: %v", err)
	}
	if summary["resourceId"] != resourceID {
		t.Errorf("resourceId = %v, want %q (never the empty resourceId)", summary["resourceId"], resourceID)
	}

	// An unclassified error still propagates unchanged — nothing is
	// recorded for infrastructure failures.
	if _, err := previewRecordedFailure(fmt.Errorf("io failure"), resourceID); err == nil {
		t.Error("unclassified error recorded, want propagation")
	}
}
