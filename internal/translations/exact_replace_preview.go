package translations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file implements the P4-007 exact-replace PREVIEW flow (DFF-007,
// DFF-004, API-008, AUTH-003): Service.PreviewExactReplace, mounted on the
// registered exact-replace:preview route (OpenAPI operationId
// previewExactReplace). It mirrors the P4-006 copy preview
// (internal/translations/copy_apply.go): grant-independent validation →
// application resolution → target authorization (content.read + content.write
// at whole-environment scope per the P4-007 brief; the HTTP edge gate
// authorizes the caller-named target read only, preserving the
// anti-enumeration ordering) → phase A cheap metadata read with the early
// declared-basis classification (R-Q) → phase B one-snapshot plan compute
// outside any lock (R-A) → the API-008 idempotent execution (ONE short DoTx
// write transaction that revalidates every bound revision through the tx,
// re-verifies the declared basis and cursor fingerprint, read-only Checks the
// presented receipt for continuations, and inserts the receipt from the plan
// binding through the same transaction — receipt and completed outcome commit
// atomically, R-C).
//
// The issued receipt binds operation applyExactReplace (the apply operation
// the preview authorizes — ADR-0016 wording), the target and scope, the target
// content revision, the application structure revision, the per-namespace
// content revisions, the canonical desired-payload SHA-256, the change-set
// hash, and the bounded change counts — with NO source environment or source
// content revision (DFF-007). Cursor continuations re-plan from the presented
// body and re-issue under the review-session receipt (R-F route-family rules);
// the cursor's source label is the TARGET environment slug (exact replace has
// no source; diff cursors never carry source == target, so the label is
// collision-free by construction — recorded in ADR-0056).

// validateExactReplacePreviewCommand runs the grant-independent input
// validation of one exact-replace preview request: actor shape, the target
// slug, the parsed desired structure, the order value, the page limit, and the
// receipt rules for cursor continuations (R-F).
func validateExactReplacePreviewCommand(actor Actor, cmd ExactReplacePreviewCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	if err := validateDesiredStateStructure(cmd.Desired); err != nil {
		return err
	}
	switch cmd.Order {
	case "", "asc", "desc":
	default:
		return newError(400, CodeInvalidArgument, fmt.Errorf("order %q: want \"asc\" or \"desc\"", cmd.Order))
	}
	if _, err := validateDiffPageLimit(cmd.Limit); err != nil {
		return err
	}
	if cmd.Cursor != "" {
		// R-F: a cursor continues the review session the preview receipt
		// authorized, so the receipt capability is REQUIRED and must carry
		// the opaque token grammar.
		if cmd.ReceiptToken == "" {
			return newError(400, CodeValidationFailed, fmt.Errorf(
				"cursor continuation requires the X-I18N-Receipt capability of the review session"))
		}
		if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
			return newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
		}
	} else if cmd.ReceiptToken != "" {
		return newError(400, CodeValidationFailed, fmt.Errorf(
			"X-I18N-Receipt is only accepted together with a pagination cursor on the exact-replace preview route; first pages need no receipt"))
	}
	return nil
}

// exactReplacePreviewPayloadHash builds the canonical API-008 payload hash of
// one exact-replace preview request (R-D): the ADR-0011 envelope over the
// registered previewExactReplace operationId, the application scope, the
// registered exact-replace:preview route template with its path parameters and
// the pagination query values as EXACT wire spellings, and the desired-payload
// body representation (the registered media type with its payload hash and,
// for NDJSON, the record count). A presented receipt (continuations) is hashed
// into the envelope under "receipt" (ADR-0016).
func exactReplacePreviewPayloadHash(cmd ExactReplacePreviewCommand, applicationScope string) (string, error) {
	query := map[string][]string{}
	if cmd.LimitSet || cmd.Limit != 0 {
		limitValue := cmd.LimitRaw
		if limitValue == "" {
			limitValue = strconv.Itoa(cmd.Limit)
		}
		query["limit"] = []string{limitValue}
	}
	if cmd.Cursor != "" {
		query["cursor"] = []string{cmd.Cursor}
	}
	if cmd.Order != "" {
		query["order"] = []string{cmd.Order}
	}
	return idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        receipts.OperationPreviewExactReplace,
		ApplicationScope: applicationScope,
		Target: idempotency.Target{
			Method: "POST",
			Route:  RouteExactReplacePreview,
			Path:   map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug},
			Query:  query,
		},
		Body:    cmd.Body,
		Receipt: cmd.ReceiptToken,
	})
}

// buildExactReplacePreviewSummary renders the bounded non-secret canonical
// result summary of one successful exact-replace preview issuance (the closed
// idempotent-replay-v1 summary set; never the raw token, never value content).
func buildExactReplacePreviewSummary(plan ExactReplacePlan, issued receipts.IssuedReceipt) []byte {
	document := canonical.Object{
		"resourceType":       "environment",
		"resourceId":         exactReplaceResourceID(plan.Diff.Application, plan.Diff.TargetEnvironment),
		"state":              "previewed",
		"changeSetHash":      plan.Diff.ChangeSetHash,
		"desiredPayloadHash": plan.DesiredPayloadHash,
		"receiptRedacted":    true,
		"receiptExpiresAt":   formatSummaryTimestamp(issued.Record.ExpiresAt),
	}
	counts := plan.Diff.Result
	if counts.CreatedKeys != 0 || counts.ModifiedKeys != 0 || counts.DeletedKeys != 0 ||
		counts.CreatedValues != 0 || counts.ModifiedValues != 0 || counts.DeletedValues != 0 ||
		counts.MissingValues != 0 {
		document["changeCounts"] = canonical.Object{
			"createdKeys":    counts.CreatedKeys,
			"modifiedKeys":   counts.ModifiedKeys,
			"deletedKeys":    counts.DeletedKeys,
			"createdValues":  counts.CreatedValues,
			"modifiedValues": counts.ModifiedValues,
			"deletedValues":  counts.DeletedValues,
			"missingValues":  counts.MissingValues,
		}
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		// The document is a fixed flat structure, so a marshal failure is a
		// programmer error; fall back to a hardcoded minimal VALID canonical
		// summary rather than ignoring a second error.
		return []byte(`{"receiptRedacted":true,"resourceType":"environment","state":"summary_error"}`)
	}
	return raw
}

// exactReplaceRecordedFailure converts one known service rejection into a
// recorded failure outcome (nil error), or returns the error unchanged when it
// is not a classified rejection (infrastructure failures follow recovery
// instead of being recorded).
func exactReplaceRecordedFailure(err error, resourceID string) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return idempotency.Outcome{
			Status:  svcErr.Status,
			Summary: buildSummary("environment", resourceID, svcErr.Code, nil),
			Failure: &idempotency.Failure{Code: svcErr.Code},
		}, nil
	}
	var receiptErr *receipts.Error
	if errors.As(err, &receiptErr) {
		return recordedCopyFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), nil
	}
	return idempotency.Outcome{}, err
}

// PreviewExactReplace diffs the complete canonical desired-state payload
// against the current target environment (DFF-007 over the DFF-002 semantics)
// and issues an opaque receipt binding the plan (DFF-004, DFF-007, API-008) —
// operation applyExactReplace, NO source binding, the canonical desired-payload
// SHA-256, and the change-set hash.
//
// A completed same-key retry replays the original status and bounded summary
// with receiptRedacted:true and NEVER the raw token; a same-key
// different-payload retry is 409; an expired key is 410 without re-execution.
func (s *Service) PreviewExactReplace(ctx context.Context, actor Actor, cmd ExactReplacePreviewCommand) (ExactReplacePreviewResult, error) {
	if s.receipts == nil {
		return ExactReplacePreviewResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	if err := validateExactReplacePreviewCommand(actor, cmd); err != nil {
		return ExactReplacePreviewResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return ExactReplacePreviewResult{}, err
	}
	// Target authorization (content.read + content.write at whole-environment
	// scope per the P4-007 brief) runs BEFORE the phase-A read, preserving the
	// anti-enumeration ordering: an ungranted caller is denied 403 before any
	// existence classification.
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return ExactReplacePreviewResult{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentWrite, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return ExactReplacePreviewResult{}, err
	}
	diffCmd := ExactReplaceDiffCommand(cmd.ApplicationSlug, cmd.TargetEnvironmentSlug, cmd.Order)
	if cmd.Cursor != "" {
		if err := ValidateDiffCursor(cmd.Cursor, DiffKindValues, diffCmd, cmd.ReceiptToken); err != nil {
			return ExactReplacePreviewResult{}, err
		}
	}

	// Phase A (R-Q cheap-metadata-first): ONE short read-only transaction
	// reads only the review-basis metadata and classifies a stale declared
	// basis EARLY — before the O(K×L) phase-B content reads are paid. A stale
	// basis skips phase B entirely; the phase-C handler re-verifies the
	// declaration against its own fresh in-tx state.
	meta, err := s.readExactReplaceMetadata(ctx, application, cmd.TargetEnvironmentSlug)
	if err != nil {
		return ExactReplacePreviewResult{}, err
	}
	basisStale := cmd.Desired.ExpectedContentRevision != meta.targetContentRevision ||
		cmd.Desired.ExpectedStructureRevision != meta.structureRevision

	var plan ExactReplacePlan
	if !basisStale {
		plan, err = s.computeExactReplacePlanOutsideTx(ctx, application, cmd.TargetEnvironmentSlug, cmd.Desired, cmd.DesiredPayloadHash, true, false)
		if err != nil {
			return ExactReplacePreviewResult{}, err
		}
	}

	applicationScope := "application:" + application.Slug
	payloadHash, err := exactReplacePreviewPayloadHash(cmd, applicationScope)
	if err != nil {
		return ExactReplacePreviewResult{}, newError(500, CodeInternalError, fmt.Errorf("build exact-replace preview payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        receipts.OperationPreviewExactReplace,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return ExactReplacePreviewResult{}, mapIdempotencyError(err)
	}

	resourceID := exactReplaceResourceID(cmd.ApplicationSlug, cmd.TargetEnvironmentSlug)
	var handler idempotency.TxHandler
	var captured struct {
		issued receipts.IssuedReceipt
		plan   ExactReplacePlan
	}

	if basisStale {
		// The declared basis mismatched the phase-A metadata — the recorded
		// 409 comes from the cheap read WITHOUT paying the plan (R-Q;
		// DFF-004: stale state requires a fresh preview). The handler
		// re-verifies against its own fresh snapshot first; the rare
		// monotonic edge computes the plan inside the transaction and falls
		// through to the issuance handler, whose binding revalidation still
		// fails closed if the state moved.
		handler = s.exactReplacePreviewStaleBasisHandler(application, cmd, resourceID, &captured.issued, &captured.plan)
	} else {
		captured.plan = plan
		if cmd.Cursor != "" {
			// R-F: the continuation presents the review-session receipt. It is
			// validated READ-ONLY here (before the idempotency primitive; a
			// completed record still replays first inside DoTx) against the
			// fresh plan binding (operation applyExactReplace), and the cursor
			// must bind that exact receipt identity and expiry.
			outcome, ok, rerr := s.checkExactReplaceReviewReceiptForCursor(ctx, cmd, plan, resourceID)
			if rerr != nil {
				return ExactReplacePreviewResult{}, rerr
			}
			if !ok {
				handler = fixedOutcomeHandler(outcome)
			} else {
				handler = s.exactReplacePreviewIssueHandler(application, cmd, plan, resourceID, &captured.issued)
			}
		} else {
			handler = s.exactReplacePreviewIssueHandler(application, cmd, plan, resourceID, &captured.issued)
		}
	}

	result, err := s.idem.DoTx(ctx, request, handler)
	if err != nil {
		return ExactReplacePreviewResult{}, mapIdempotencyError(err)
	}

	recordMeta := MutationRecordMeta{
		IdempotencyKey:    result.Record.KeyText,
		PayloadHash:       result.PayloadHash,
		CompletedAt:       result.Record.CompletedAt,
		ExpiresAt:         result.Record.ExpiresAt,
		FailureRetryable:  result.Record.FailureRetryable,
		FailureRetryAfter: result.Record.FailureRetryAfter,
	}
	if result.Replayed {
		// A completed-record replay returns ONLY the original status and the
		// byte-identical bounded summary: never the raw receipt token and
		// never a re-computed plan (API-008, ADR-0016).
		return ExactReplacePreviewResult{
			Operation:       receipts.OperationPreviewExactReplace,
			Status:          result.Status,
			Code:            result.Record.FailureCode,
			Summary:         result.Summary,
			Replayed:        true,
			ReceiptRedacted: result.Record.ReceiptRedacted,
			Record:          recordMeta,
		}, nil
	}
	if result.Status >= 400 {
		return ExactReplacePreviewResult{
			Operation: receipts.OperationPreviewExactReplace,
			Status:    result.Status,
			Code:      result.Record.FailureCode,
			Summary:   result.Summary,
			Record:    recordMeta,
		}, nil
	}

	// Committed first execution: derive the details page from the planned
	// change set (pure slicing over the same sorted details the P4-002
	// presentation pages), in the requested direction, with the next cursor
	// bound to the issued receipt (R-F).
	pageSize, err := validateDiffPageLimit(cmd.Limit)
	if err != nil {
		return ExactReplacePreviewResult{}, err // unreachable: validated upfront
	}
	var position *diffCursor
	if cmd.Cursor != "" {
		decoded, derr := decodeDiffCursor(cmd.Cursor)
		if derr != nil {
			return ExactReplacePreviewResult{}, derr // unreachable: validated upfront and checked pre-DoTx
		}
		position = &decoded
	}
	diff := captured.plan.EnvironmentDiff()
	pageOpts := diffPageOptions{
		Order:            cmd.Order,
		ReceiptHash:      captured.issued.Record.TokenHash,
		ReceiptExpiresAt: captured.issued.Record.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	details, nextCursor, err := paginateDiffValues(diff, position, pageSize, pageOpts)
	if err != nil {
		return ExactReplacePreviewResult{}, err
	}
	return ExactReplacePreviewResult{
		Operation:  receipts.OperationPreviewExactReplace,
		Plan:       captured.plan,
		Receipt:    captured.issued,
		Details:    details,
		NextCursor: nextCursor,
		Status:     result.Status,
		Summary:    result.Summary,
		Record:     recordMeta,
	}, nil
}

// exactReplacePreviewStaleBasisHandler builds the handler for a declared basis
// that mismatched the phase-A metadata (R-Q cheap-metadata-first). It
// re-verifies the declaration against its own fresh snapshot through the DoTx
// transaction: still stale → the recorded 409 exact_replace_snapshot_changed
// (the exact-replace-specific staleness code whose wire mapping names the
// truthful recovery, a fresh exact-replace preview, even on a first page where
// no page was ever issued); the rare monotonic edge (the declaration named a
// future revision that has since arrived) → the plan is computed INSIDE this
// transaction and the issuance handler runs over it, whose binding
// revalidation still fails closed when the state moved.
func (s *Service) exactReplacePreviewStaleBasisHandler(application domain.Application, cmd ExactReplacePreviewCommand, resourceID string, issued *receipts.IssuedReceipt, plan *ExactReplacePlan) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		meta, err := s.readExactReplaceMetadataOn(handlerCtx, tx, application, cmd.TargetEnvironmentSlug)
		if err != nil {
			return exactReplaceRecordedFailure(err, resourceID)
		}
		stillStale := cmd.Desired.ExpectedContentRevision != meta.targetContentRevision ||
			cmd.Desired.ExpectedStructureRevision != meta.structureRevision
		if stillStale {
			return recordedCopyFailureOutcome(409, CodeExactReplaceSnapshotChanged, resourceID), nil
		}
		// Monotonic edge: the declared basis matches now. Compute the plan
		// inside this transaction and run the issuance handler over it.
		fresh, err := s.computeExactReplacePlanOn(handlerCtx, tx, application, cmd.TargetEnvironmentSlug, cmd.Desired, cmd.DesiredPayloadHash, true)
		if err != nil {
			return exactReplaceRecordedFailure(err, resourceID)
		}
		*plan = fresh
		return s.exactReplacePreviewIssueHandler(application, cmd, fresh, resourceID, issued)(handlerCtx, tx)
	}
}

// exactReplacePreviewIssueHandler builds the issuance handler: ONE short DoTx
// write transaction that (1) revalidates every bound revision of the plan
// binding through the transaction — a mismatch is a recorded 409 BEFORE the
// receipt is inserted — (2) re-verifies the declared basis and the cursor
// snapshot fingerprint against the fresh state, and (3) inserts the receipt
// from the PLAN binding through the SAME transaction (IssueTx), so the receipt
// and the idempotency completed outcome commit atomically (R-C,
// ADR-0011 section 4).
func (s *Service) exactReplacePreviewIssueHandler(application domain.Application, cmd ExactReplacePreviewCommand, plan ExactReplacePlan, resourceID string, issued *receipts.IssuedReceipt) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		binding := plan.Binding
		// (1) Every bound revision is re-read through this write
		// transaction's fresh snapshot. A write that committed between the
		// plan snapshot and this transaction advanced a monotonic counter and
		// is detected here — a recorded 409 BEFORE the receipt insert.
		mismatch, err := s.revalidateExactReplaceBoundRevisions(handlerCtx, tx, application, cmd.TargetEnvironmentSlug, binding)
		if err != nil {
			return exactReplaceRecordedFailure(err, resourceID)
		}
		if mismatch != "" {
			return recordedCopyFailureOutcome(409, CodeExactReplaceSnapshotChanged, resourceID), nil
		}
		// (2) The declared basis is re-verified against the fresh state.
		meta, err := s.readExactReplaceMetadataOn(handlerCtx, tx, application, cmd.TargetEnvironmentSlug)
		if err != nil {
			return exactReplaceRecordedFailure(err, resourceID)
		}
		if cmd.Desired.ExpectedContentRevision != meta.targetContentRevision ||
			cmd.Desired.ExpectedStructureRevision != meta.structureRevision {
			return recordedCopyFailureOutcome(409, CodeExactReplaceSnapshotChanged, resourceID), nil
		}
		if cmd.Cursor != "" {
			decoded, derr := decodeDiffCursor(cmd.Cursor)
			if derr != nil {
				return exactReplaceRecordedFailure(derr, resourceID)
			}
			if decoded.Snapshot != diffSnapshotFingerprint(plan.EnvironmentDiff()) {
				return recordedCopyFailureOutcome(409, CodeExactReplaceSnapshotChanged, resourceID), nil
			}
		}
		// (3) Issue the receipt from the PLAN binding through the SAME
		// transaction.
		issuedReceipt, err := s.receipts.IssueTx(handlerCtx, tx, binding)
		if err != nil {
			var receiptErr *receipts.Error
			if errors.As(err, &receiptErr) {
				return recordedCopyFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), nil
			}
			return idempotency.Outcome{}, err
		}
		*issued = issuedReceipt
		return idempotency.Outcome{
			Status:          200,
			Summary:         buildExactReplacePreviewSummary(plan, issuedReceipt),
			ReceiptRedacted: true,
		}, nil
	}
}

// checkExactReplaceReviewReceiptForCursor validates the presented
// review-session receipt for an exact-replace preview cursor continuation
// (R-F) READ-ONLY against the fresh plan state: receipts.Check never consumes,
// enforces the fixed 15-minute window (expired → 409 receipt_expired), and
// revalidates every bound field against the plan binding — whose operation is
// applyExactReplace. The cursor must also bind the presented receipt's
// identity and expiry. It returns the recorded failure outcome to route into
// DoTx when the check fails (ok=false), ok=true when the presentation may
// proceed, and a non-nil error for infrastructure failures.
func (s *Service) checkExactReplaceReviewReceiptForCursor(ctx context.Context, cmd ExactReplacePreviewCommand, plan ExactReplacePlan, resourceID string) (outcome idempotency.Outcome, ok bool, err error) {
	binding := plan.Binding
	record, err := s.receipts.Check(ctx, cmd.ReceiptToken, validationFromBinding(binding))
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return recordedCopyFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), false, nil
		}
		return idempotency.Outcome{}, false, err
	}
	decoded, err := decodeDiffCursor(cmd.Cursor)
	if err != nil {
		return recordedCursorFailure(err, resourceID)
	}
	if decoded.ReceiptHash != record.TokenHash ||
		decoded.ReceiptExpiresAt != record.ExpiresAt.UTC().Format(time.RFC3339Nano) {
		// A foreign cursor: it was issued under a different receipt (or a
		// different expiry). Grant-independent 400, recorded so a retry
		// replays it.
		return recordedCopyFailureOutcome(400, CodeInvalidArgument, resourceID), false, nil
	}
	return idempotency.Outcome{}, true, nil
}
