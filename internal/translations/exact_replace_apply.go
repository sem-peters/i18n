package translations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file implements the P4-007 exact-replace APPLY flow (DFF-007, DFF-004,
// DFF-005, DFF-006, RT-003, API-008, AUTH-003): Service.ApplyExactReplace,
// mounted on the registered exact-replace:apply route (OpenAPI operationId
// applyExactReplace). It reuses the P4-006 R-A three-phase apply pattern
// (ADR-0055 §16) and the standing environment-replaced event policy
// (ADR-0055 §8), extended for exact replace per ADR-0056:
//
//   - Phase A (outside any write tx): ONE short read-only transaction reads
//     only the review-basis metadata (four indexed reads — the structure
//     revision, the target content revision, and the application's ordered
//     locale and namespace sets; exact replace has no source revision) and
//     classifies a stale declared basis AND the DFF-007 completeness EARLY —
//     before the O(K×L) content reads are paid (R-Q cheap-metadata-first).
//   - Phase B (outside any lock): ONE read-only snapshot transaction — the
//     target content read set and the set-based per-namespace revisions —
//     commits BEFORE the computation; the desired→current diff, the
//     change-set document and hash, the staged mirror classification, and the
//     receipt binding are computed OUTSIDE any transaction, so no write lock
//     is held during the O(K×L) work (the SQLite _txlock=immediate rule).
//   - Phase C (ONE short DoTx write tx), in this order:
//      1. LockApplicationRevisionRowTx FIRST (the domain mutator convention)
//         — every later read describes one coherent state on both backends;
//      2. in-tx authorization revalidation of the AUTH-003 exact-replace row
//         (authz.ActionExactReplace: target read + target write +
//         environment.exact-replace) through the tx-bound, cache-less engine
//         (Config.EngineOn) — a denial ABORTS WITHOUT RECORDING (ruling G-2,
//         ADR-0055 §18): zero writes, no durable record, a FRESH 403, and a
//         same-key retry re-executes;
//      3. the in-tx DFF-007 completeness re-verification against this
//         transaction's own fresh structure read — an omitted application
//         namespace/locale (or an unknown one) → RECORDED 400
//         desired_state_incomplete with ZERO writes (the registered golden
//         apply matrix cases 1/2: executionStarts=1; 400 is recordable and
//         desired_state_incomplete is not a fresh-only code), before any
//         write — fail-closed;
//      4. set-based re-read of EVERY bound revision (target content revision,
//         structure revision, per-namespace revisions — O(namespaces)
//         statements, NOT O(K×L)) — mismatch → recorded 409 with the
//         registered golden-matrix classification (target content revision →
//         revision_conflict via the exact_replace_snapshot_changed service
//         code; structure revision → receipt_stale; content precedence when
//         both moved) with ZERO writes; all match → the pre-computed plan is
//         valid by construction (DOM-011 monotonic revisions guarantee
//         identical content — the serialization basis verified in
//         ADR-0055 §16);
//      5. the body's declared expected revisions vs the plan's vectors —
//         mismatch → recorded 409 with the same registered classification
//         (BEFORE any write);
//      6. receipt consumption through tx against the plan binding — the plan
//         binding carries the PRESENTED body's desiredPayloadHash and the
//         RECOMPUTED change-set hash, so a body that differs from the
//         previewed one fails 409 receipt_hash_mismatch and a moved state
//         fails 409 with the registered staleness classification (steps 4/5),
//         both with zero writes; rejections record WITHOUT consuming;
//      7. the staged SET-BASED mirror writes from the pre-computed plan
//         (domain.MirrorChangeSetFromDiff over the desired→current diff +
//         TranslationStore.ApplyMirrorTx — the target content and
//         per-namespace revisions advance once on the actual-change path
//         inside ApplyMirrorTx; a no-op apply advances nothing);
//      8. exactly ONE environment-replaced outbox event in the same tx
//         (RT-003) — a no-op apply still emits exactly one with noop:true,
//         zero counts, and unchanged revisions (addendum §3);
//      9. the outcome; the completed idempotency record commits in the same
//         transaction (ADR-0011 section 4).
//
// Every classified rejection before the first content write is a RECORDED
// known-failure outcome (it commits only the idempotency record — zero content
// writes); every error at or after the first content write propagates so the
// transaction rolls back (no partial state, no orphan event, no consumed
// receipt). A handler error follows idempotency recovery (recovery_required) —
// never a silent re-execution. Phase A/B failures return FRESH (they run
// before the idempotency primitive — the established P4-003 R-A pattern).
//
// The exact-replace environment-replaced event carries NO sourceEnvironment /
// sourceContentRevision (no source exists — DFF-007) and additionally carries
// the desiredPayloadHash binding; the payload shape is recorded in ADR-0056.

// validateExactReplaceApplyCommand runs the grant-independent input validation
// of one exact-replace apply request: actor shape, the target slug, the parsed
// desired structure, the required receipt token, and the idempotency key
// presence.
func validateExactReplaceApplyCommand(actor Actor, cmd ExactReplaceApplyCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	if err := validateDesiredStateStructure(cmd.Desired); err != nil {
		return err
	}
	if cmd.ReceiptToken == "" {
		return newError(400, "invalid_receipt", fmt.Errorf("the X-I18N-Receipt capability is required for an exact-replace apply"))
	}
	if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
		return newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
	}
	if cmd.IdempotencyKey == "" {
		return newError(400, "invalid_idempotency_key", fmt.Errorf("the Idempotency-Key header is required"))
	}
	return nil
}

// authorizeExactReplace authorizes the AUTH-003 "Exact replace" row — target
// read + target write + environment.exact-replace at whole-environment scope —
// as ONE compound engine decision (authz.ActionExactReplace), before the
// idempotency primitive.
func (s *Service) authorizeExactReplace(ctx context.Context, actor Actor, applicationID, targetSlug string) error {
	decision, err := s.engine.Authorize(ctx, authz.Request{
		Subject:       actor.Subject,
		Action:        authz.ActionExactReplace,
		ApplicationID: applicationID,
		Environment:   targetSlug,
	})
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize exact replace: %w", err))
	}
	if !decision.Allowed {
		return errPermissionDenied(authz.ActionExactReplace, decision.Reason)
	}
	return nil
}

// buildExactReplaceApplySummary renders the bounded non-secret canonical result
// summary of one committed exact-replace apply. The field set is the closed
// idempotent-replay-v1 summary set; the post-apply target revision vector lets
// the client refresh its snapshot from the apply response (deliverable 3).
func buildExactReplaceApplySummary(outcome ExactReplaceApplyOutcome) []byte {
	document := canonical.Object{
		"resourceType":       "environment",
		"resourceId":         exactReplaceResourceID(outcome.Application, outcome.TargetEnvironment),
		"state":              "replaced",
		"changeSetHash":      outcome.ChangeSetHash,
		"desiredPayloadHash": outcome.DesiredPayloadHash,
		"revisionVector": canonical.Object{
			"contentRevision":     outcome.TargetVector.ContentRevision,
			"structureRevision":   outcome.TargetVector.StructureRevision,
			"exportStructureHash": outcome.TargetVector.ExportStructureHash,
		},
	}
	counts := outcome.ChangeCounts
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
		return []byte(`{"resourceType":"environment","state":"summary_error"}`)
	}
	return raw
}

// exactReplaceEnvironmentReplacedPayload renders the canonical payload of the
// one environment-replaced outbox event an exact-replace apply commits (the
// standing P4-006 event policy on top of the generic primitive — ADR-0055 §8,
// extended for exact replace in ADR-0056): NO sourceEnvironment or
// sourceContentRevision (exact replace has no source — DFF-007), and the
// desiredPayloadHash binding is carried alongside the change-set hash. A no-op
// apply carries noop:true, all-zero counts, and the unchanged revisions
// (addendum §3).
func exactReplaceEnvironmentReplacedPayload(outcome ExactReplaceApplyOutcome) (string, error) {
	counts := outcome.ChangeCounts
	document := canonical.Object{
		"schemaVersion":     1,
		"kind":              environmentReplacedKind,
		"application":       outcome.Application,
		"targetEnvironment": outcome.TargetEnvironment,
		"noop":              outcome.Noop,
		"changeCounts": canonical.Object{
			"createdKeys":    counts.CreatedKeys,
			"modifiedKeys":   counts.ModifiedKeys,
			"deletedKeys":    counts.DeletedKeys,
			"createdValues":  counts.CreatedValues,
			"modifiedValues": counts.ModifiedValues,
			"deletedValues":  counts.DeletedValues,
			"missingValues":  counts.MissingValues,
		},
		"targetContentRevision": outcome.TargetVector.ContentRevision,
		"structureRevision":     outcome.TargetVector.StructureRevision,
		"changeSetHash":         outcome.ChangeSetHash,
		"desiredPayloadHash":    outcome.DesiredPayloadHash,
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("marshal environment-replaced payload: %w", err)
	}
	return string(raw), nil
}

// ApplyExactReplace atomically applies the reviewed complete desired-state
// snapshot so the target environment exactly equals it (DFF-007, DFF-004,
// DFF-005, DFF-006, RT-003, API-008, AUTH-003) in the R-A three-phase
// structure — see the file header for the phase A/B/C step order, the
// fail-closed recording discipline, and the G-2 abort-without-recording
// semantics.
//
// Pre-execution order: grant-independent validation → application resolution →
// target authorization (content.read, caller-named slug — anti-enumeration) →
// the AUTH-003 exact-replace row authorization (authz.ActionExactReplace)
// BEFORE the idempotency primitive (a revocation denies a replay immediately
// and authorization failures are never recorded) → phase A cheap metadata read
// with the early stale-basis classification → phase B one-snapshot plan
// compute outside any lock → the API-008 request
// (HashBodyEnvelopeWithReceipt over the desired-payload body representation
// WITH the exact receipt value — operation applyExactReplace is in the
// primitive's body-carrying receipt set, which REQUIRES the receipt) → DoTx
// (phase C).
func (s *Service) ApplyExactReplace(ctx context.Context, actor Actor, cmd ExactReplaceApplyCommand) (ExactReplaceApplyResult, error) {
	if s.receipts == nil {
		return ExactReplaceApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	if s.outbox == nil {
		return ExactReplaceApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("outbox appender is not configured"))
	}
	if s.engineOn == nil {
		return ExactReplaceApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("in-transaction authorization is not configured"))
	}
	if err := validateExactReplaceApplyCommand(actor, cmd); err != nil {
		return ExactReplaceApplyResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return ExactReplaceApplyResult{}, err
	}
	// Target authorization runs BEFORE the compound row authorization
	// (anti-enumeration ordering, ADR-0054 decision 4).
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return ExactReplaceApplyResult{}, err
	}
	// The AUTH-003 exact-replace row, BEFORE the idempotency primitive: target
	// read + target write + environment.exact-replace at whole-environment
	// scope, as ONE compound engine decision.
	if err := s.authorizeExactReplace(ctx, actor, application.ID, cmd.TargetEnvironmentSlug); err != nil {
		return ExactReplaceApplyResult{}, err
	}

	applicationScope := "application:" + application.Slug
	payloadHash, err := idempotency.HashBodyEnvelopeWithReceipt(
		receipts.OperationApplyExactReplace,
		applicationScope,
		"POST",
		RouteExactReplaceApply,
		map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug},
		nil,
		cmd.Body,
		cmd.ReceiptToken,
	)
	if err != nil {
		return ExactReplaceApplyResult{}, mapIdempotencyError(err)
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        receipts.OperationApplyExactReplace,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return ExactReplaceApplyResult{}, mapIdempotencyError(err)
	}

	resourceID := exactReplaceResourceID(cmd.ApplicationSlug, cmd.TargetEnvironmentSlug)
	var captured ExactReplaceApplyOutcome

	// Phase A (R-A/R-Q): ONE short read-only transaction reads only the
	// review-basis metadata and classifies a stale declared basis EARLY —
	// before the O(K×L) phase-B content reads are paid. A stale basis skips
	// phase B entirely; the phase-C handler re-verifies the declarations
	// against its own fresh in-tx state.
	meta, err := s.readExactReplaceMetadata(ctx, application, cmd.TargetEnvironmentSlug)
	if err != nil {
		return ExactReplaceApplyResult{}, err
	}
	basisStale := cmd.Desired.ExpectedContentRevision != meta.targetContentRevision ||
		cmd.Desired.ExpectedStructureRevision != meta.structureRevision
	// Phase A also classifies the DFF-007 completeness of the presented
	// payload against the application structure sets read in the same cheap
	// transaction (R-Q): an incomplete or structurally invalid payload skips
	// the O(K×L) phase-B compute entirely, and the phase-C handler
	// re-verifies the completeness against its own fresh in-transaction
	// structure read and RECORDS the rejection — the registered golden apply
	// matrix (apply-contract-cases-v1.json cases 1/2) expects
	// executionStarts=1 for omitted-namespace/locale rejections, and the
	// registered replay contract lists 400 in recordableStatuses with
	// desired_state_incomplete absent from freshStructuredErrorOnlyCodes, so
	// the rejection is a recorded 400 outcome, not a fresh pre-execution
	// error. Grant-independent schema rejections (unknown_field,
	// duplicate_key — freshStructuredErrorOnlyCodes) still return fresh from
	// the command validation and the strict parser before this point.
	completenessErr := validateDesiredStateCompleteness(cmd.Desired, application, cmd.TargetEnvironmentSlug, meta.locales, meta.namespaces)

	// Phase B (R-A): ONE read-only snapshot transaction commits BEFORE the
	// computation; the diff, the change-set document and hash, the staged
	// mirror classification, and the receipt binding are computed OUTSIDE any
	// transaction. Phase A/B failures return FRESH (they run before the
	// idempotency primitive — the established P4-003 R-A pattern, ADR-0055
	// §16). The per-value revision maps are NOT built on this path (nothing on
	// the apply path reads them — the wire rendering lives on the preview
	// path).
	var plan *ExactReplacePlan
	if !basisStale && completenessErr == nil {
		computed, err := s.computeExactReplacePlanOutsideTx(ctx, application, cmd.TargetEnvironmentSlug, cmd.Desired, cmd.DesiredPayloadHash, false, true)
		if err != nil {
			return ExactReplaceApplyResult{}, err
		}
		plan = &computed
	}

	// Test instrumentation (P4-007, recorded in ADR-0056): fires after the
	// pre-execution authorization and the phase-A/B planning and before DoTx,
	// so a test can commit a revocation or a concurrent edit in that window
	// deterministically and prove the in-transaction revalidation fails the
	// apply closed.
	if s.exactReplaceApplyBeforeTxHook != nil {
		s.exactReplaceApplyBeforeTxHook(ctx)
	}

	handler := func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		// 1. The revision-row lock is the FIRST statement (the domain
		// mutator convention): every later read describes one coherent
		// state on both backends.
		if err := domain.LockApplicationRevisionRowTx(handlerCtx, tx, s.rebind, application.ID); err != nil {
			return exactReplaceApplyRecordedFailure(err, resourceID)
		}
		// 2. In-tx authorization revalidation through the tx-bound,
		// cache-less engine — the AUTH-003 exact-replace row. A revocation
		// committed before this statement ABORTS WITHOUT RECORDING (ruling
		// G-2, ADR-0055 §18): the registered replay contract forbids
		// recording 403 (recordableStatuses excludes it;
		// freshStructuredErrorOnlyCodes includes permission_denied), so the
		// handler aborts the execution — the domain transaction rolls back,
		// the running record is removed, and the 403 returns FRESH. A
		// same-key retry re-elects and re-executes instead of replaying a
		// recorded 403. Infrastructure (storage-sentinel) errors are
		// abort-classified by the DoTx call-site wrapper (D-42): a known-
		// rollback storage failure returns fresh as 503 database_unavailable
		// with the key un-poisoned; plain handler errors still propagate to
		// recovery — fail-closed.
		if err := s.authorizeOnTx(handlerCtx, tx, actor, authz.Request{
			Action:        authz.ActionExactReplace,
			ApplicationID: application.ID,
			Environment:   cmd.TargetEnvironmentSlug,
		}); err != nil {
			var svcErr *Error
			if errors.As(err, &svcErr) && svcErr.Code == CodePermissionDenied {
				return idempotency.Outcome{}, idempotency.AbortWithoutRecord(err)
			}
			return idempotency.Outcome{}, err
		}
		// 2b. The in-transaction DFF-007 completeness re-verification against
		// this transaction's own fresh structure read (the phase-A
		// classification is only an early skip; this read is authoritative).
		// A payload that omits an application namespace or locale — or names
		// an unknown one — is a RECORDED 400 (the registered golden apply
		// matrix cases 1/2: executionStarts=1; 400 is in the replay
		// contract's recordableStatuses and desired_state_incomplete is
		// absent from freshStructuredErrorOnlyCodes), with ZERO writes. This
		// runs before the revision revalidation per the contract model's
		// precedence (completeness before revisions) and before any write —
		// fail-closed: the staged mirror writes never execute over a payload
		// that does not completely describe the live structure.
		freshMeta, err := s.readExactReplaceMetadataOn(handlerCtx, tx, application, cmd.TargetEnvironmentSlug)
		if err != nil {
			return exactReplaceApplyRecordedFailure(err, resourceID)
		}
		if completenessErr := validateDesiredStateCompleteness(cmd.Desired, application, cmd.TargetEnvironmentSlug, freshMeta.locales, freshMeta.namespaces); completenessErr != nil {
			return exactReplaceApplyRecordedFailure(completenessErr, resourceID)
		}
		// 4. The plan revalidation (R-A phase C). With a phase-B plan: every
		// bound revision is re-read through this write transaction
		// (set-based, O(namespaces) statements — NOT O(K×L)); a write that
		// committed between the phase-B snapshot and this transaction advanced
		// a monotonic counter and is detected here — a recorded 409 with ZERO
		// writes. All match → the pre-computed plan is valid by construction
		// (DOM-011 monotonic revisions guarantee identical content — the
		// serialization basis verified in ADR-0055 §16). Without a plan (the
		// phase-A stale basis): re-verify the declarations against this
		// transaction's fresh state — still stale → the recorded 409
		// receipt_stale; the rare monotonic edge → compute the plan inside
		// this transaction and continue over it.
		activePlan := plan
		if activePlan == nil {
			// No phase-B plan (the phase-A stale basis or incomplete
			// classification skipped it): re-verify the declarations against
			// this transaction's fresh state — still stale → the recorded 409
			// with the registered classification (content → revision_conflict
			// via exact_replace_snapshot_changed, structure → receipt_stale);
			// the rare monotonic edge → compute the plan inside this
			// transaction and continue over it.
			contentStale := cmd.Desired.ExpectedContentRevision != freshMeta.targetContentRevision
			structureStale := cmd.Desired.ExpectedStructureRevision != freshMeta.structureRevision
			if contentStale || structureStale {
				return recordedCopyFailureOutcome(409, exactReplaceApplyStalenessCode(contentStale), resourceID), nil
			}
			computed, err := s.computeExactReplacePlanOn(handlerCtx, tx, application, cmd.TargetEnvironmentSlug, cmd.Desired, cmd.DesiredPayloadHash, false)
			if err != nil {
				return exactReplaceApplyRecordedFailure(err, resourceID)
			}
			activePlan = &computed
		} else {
			mismatch, err := s.revalidateExactReplaceBoundRevisions(handlerCtx, tx, application, cmd.TargetEnvironmentSlug, activePlan.Binding)
			if err != nil {
				return exactReplaceApplyRecordedFailure(err, resourceID)
			}
			if mismatch != "" {
				return recordedCopyFailureOutcome(409, exactReplaceApplyMismatchCode(mismatch), resourceID), nil
			}
		}
		// 5. Verify the body's declared expected revisions against the plan's
		// vectors (proven current by step 4) BEFORE any write: a mismatch is
		// a recorded 409 with the registered classification (content →
		// revision_conflict via exact_replace_snapshot_changed, structure →
		// receipt_stale). The desired-payload hash and the
		// change-set hash are binding fields verified by the receipt
		// consumption in step 6 — no in-tx O(K×L) recompute: step 4 proved no
		// content write occurred since the phase-B snapshot, and DOM-011
		// monotonic revisions guarantee identical content, hence an identical
		// change-set hash by construction (ADR-0055 §16 reasoning reused).
		contentStale := cmd.Desired.ExpectedContentRevision != activePlan.Diff.TargetVector.ContentRevision
		structureStale := cmd.Desired.ExpectedStructureRevision != activePlan.Diff.TargetVector.StructureRevision
		if contentStale || structureStale {
			return recordedCopyFailureOutcome(409, exactReplaceApplyStalenessCode(contentStale), resourceID), nil
		}
		// 6. Consume/validate the receipt through tx. The presented current
		// state is the PLAN binding — step 4 proved it equal to the live
		// state — so the primitive's comparison is receipt-binding vs live
		// state transitively. The plan binding carries the PRESENTED body's
		// desiredPayloadHash and the RECOMPUTED change-set hash, so a body
		// that differs from the previewed one fails 409
		// receipt_hash_mismatch and a moved state fails 409 receipt_stale —
		// both with zero writes. Rejections record WITHOUT consuming (the
		// receipts primitive evaluates every binding before marking); success
		// marks the receipt consumed inside tx, committing atomically with
		// the apply.
		record, err := s.receipts.Validate(handlerCtx, tx, cmd.ReceiptToken, validationFromBinding(activePlan.Binding))
		if err != nil {
			var receiptErr *receipts.Error
			if errors.As(err, &receiptErr) {
				return recordedCopyFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), nil
			}
			return idempotency.Outcome{}, err
		}
		_ = record // the consumption mark is the authorization; the binding matched the current state by construction
		// 7. The staged SET-BASED mirror writes (DFF-006) from the PRE-COMPUTED
		// phase-B plan — the mirror was classified outside any lock from the
		// same snapshot the binding describes, and step 4 proved that snapshot
		// still current. From here on ANY error propagates (rollback — no
		// partial state, no orphan event, no consumed receipt); nothing is
		// recorded after the first content write.
		now := s.now()
		applyResult, err := s.storeOn(tx).ApplyMirrorTx(handlerCtx, tx, application.ID, cmd.TargetEnvironmentSlug, activePlan.Mirror, now)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		// Test instrumentation: mid-apply failure injection (after the staged
		// writes, before the outbox append) — proves the rollback leaves no
		// partial state and no orphan event.
		if s.exactReplaceApplyAfterWritesHook != nil {
			if err := s.exactReplaceApplyAfterWritesHook(handlerCtx); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		// The post-apply target content revision, re-read truthfully through
		// tx (advanced exactly once on the actual-change path; unchanged on a
		// no-op).
		postTargetRevision, err := domain.EnvironmentContentRevisionOn(handlerCtx, tx, s.rebind, application.ID, cmd.TargetEnvironmentSlug)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		noop := !applyResult.Changed
		// The change counts come truthful by construction from the
		// pre-computed phase-B diff (proven current by the step-3
		// revalidation). On a NO-OP apply the addendum §3 rule is controlling
		// and more specific than the common-v1 state-count vocabulary: the one
		// environment-replaced event carries noop:true with ZERO change counts
		// — all seven counts, including the missingValues post-state count —
		// and unchanged revisions, in the outcome, the result summary, and the
		// one noop event. The truthful post-state counts remain on the preview
		// and on every actual-change apply.
		outcome := ExactReplaceApplyOutcome{
			Application:       application.Slug,
			TargetEnvironment: cmd.TargetEnvironmentSlug,
			Noop:              noop,
			ChangeCounts: ChangeCounts{
				CreatedKeys:    activePlan.Diff.Result.CreatedKeys,
				ModifiedKeys:   activePlan.Diff.Result.ModifiedKeys,
				DeletedKeys:    activePlan.Diff.Result.DeletedKeys,
				CreatedValues:  activePlan.Diff.Result.CreatedValues,
				ModifiedValues: activePlan.Diff.Result.ModifiedValues,
				DeletedValues:  activePlan.Diff.Result.DeletedValues,
				MissingValues:  activePlan.Diff.Result.MissingValues,
			},
			TargetVector: canonical.RevisionVector{
				ContentRevision:     strconv.FormatInt(postTargetRevision, 10),
				StructureRevision:   activePlan.Diff.TargetVector.StructureRevision,
				ExportStructureHash: activePlan.Diff.TargetVector.ExportStructureHash,
			},
			ChangeSetHash:      activePlan.Diff.ChangeSetHash,
			DesiredPayloadHash: activePlan.DesiredPayloadHash,
			OutboxStream:       application.Slug,
		}
		if noop {
			// Addendum §3: a no-op apply carries zero change counts in the
			// outcome, the result summary, and the one noop event.
			outcome.ChangeCounts = ChangeCounts{}
		}
		// 8. EXACTLY ONE environment-replaced event in the same tx (RT-003,
		// DFF-006) — a no-op apply still emits exactly one with noop:true.
		payload, err := exactReplaceEnvironmentReplacedPayload(outcome)
		if err != nil {
			return idempotency.Outcome{}, newError(500, CodeInternalError, fmt.Errorf("build environment-replaced payload: %w", err))
		}
		sequence, err := s.outbox.AppendTx(handlerCtx, tx, outbox.Event{
			StreamID: application.Slug,
			Type:     EventTypeEnvironmentReplaced,
			Payload:  payload,
		})
		if err != nil {
			return idempotency.Outcome{}, err
		}
		outcome.OutboxSequence = sequence
		captured = outcome
		// 9. The outcome: DoTx commits it in the same transaction as the
		// content writes, the receipt consumption, and the outbox event.
		return idempotency.Outcome{
			Status:  200,
			Summary: buildExactReplaceApplySummary(outcome),
		}, nil
	}

	// The handler is wrapped so any storage-sentinel error it returns is
	// abort-classified (D-42): inside the DoTx callback every error return is
	// a KNOWN-rollback window (contract.WithTx rolls back on callback errors;
	// commit errors are classified separately by the primitive), so a storage
	// failure here verifiably committed nothing and must map to a fresh
	// retryable 503 database_unavailable with the key NOT poisoned — never
	// recovery_required. Plain handler errors keep the designed
	// recovery_required semantics. The optional ApplyTxHooks (P4-010 benchmark
	// instrumentation, ADR-0059) ride along on the same DoTx so a benchmark
	// can timestamp the write transaction; nil is behaviour-identical.
	result, err := s.idem.DoTxWithOptions(ctx, request, wrapKnownRollbackStorageFailures(handler), idempotency.DoTxOptions{Hooks: s.applyTxHooks})
	if err != nil {
		// G-2: an in-transaction authorization denial aborted WITHOUT
		// recording — return the handler's own 403 FRESH (never a recorded
		// outcome, never recovery_required). This check must precede
		// mapIdempotencyError, which would map the AbortError to a 500.
		var abortErr *idempotency.AbortError
		if errors.As(err, &abortErr) {
			return ExactReplaceApplyResult{}, abortErr.Cause
		}
		// O-1 (coordinator ruling, ADR-0055 §24): a request cancellation
		// returns FRESH — the primitive removed the running record for a
		// pre-commit cancellation (the key is not poisoned; a same-key retry
		// re-executes), and a pre-primitive cancellation never created one.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ExactReplaceApplyResult{}, err
		}
		return ExactReplaceApplyResult{}, mapIdempotencyError(err)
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
		return ExactReplaceApplyResult{
			Status:   result.Status,
			Code:     result.Record.FailureCode,
			Summary:  result.Summary,
			Replayed: true,
			Record:   recordMeta,
		}, nil
	}
	if result.Status >= 400 {
		return ExactReplaceApplyResult{
			Status:  result.Status,
			Code:    result.Record.FailureCode,
			Summary: result.Summary,
			Record:  recordMeta,
		}, nil
	}
	return ExactReplaceApplyResult{
		Status:  result.Status,
		Summary: result.Summary,
		Result:  captured,
		Record:  recordMeta,
	}, nil
}

// exactReplaceApplyRecordedFailure converts one known rejection into a recorded
// failure outcome (nil error), or returns the error unchanged when it is not a
// classified rejection (infrastructure failures follow recovery instead of
// being recorded). It is used ONLY before the first content write; at or after
// the first write every error propagates so the transaction rolls back.
// Structured details ride into the recorded summary (P4-007 round-2, ruling
// D-44): a recorded completeness rejection identifies the offending payload
// position on the wire and on every idempotent replay, exactly like the fresh
// preview path does.
func exactReplaceApplyRecordedFailure(err error, resourceID string) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return recordedCopyFailureOutcomeDetailed(svcErr.Status, svcErr.Code, resourceID, svcErr.Details), nil
	}
	var receiptErr *receipts.Error
	if errors.As(err, &receiptErr) {
		return recordedCopyFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), nil
	}
	// Domain sentinels classify through the same table the rest of the
	// service uses (a missing environment, for example).
	if status, code, known := classifyDomainError(err); known {
		return recordedCopyFailureOutcome(status, code, resourceID), nil
	}
	return idempotency.Outcome{}, err
}

// exactReplaceApplyStalenessCode classifies one apply-time staleness
// rejection per the registered golden apply matrix
// (docs/contract/fixtures/exact-replace/apply-contract-cases-v1.json cases
// 5/6) and the Perl contract model (docs/contract/tests/lib/I18N/Contract/
// Apply.pm evaluate_apply_case): a target CONTENT revision mismatch — the
// declared basis or a bound target/per-namespace content revision — is 409
// revision_conflict on the wire (via the exact_replace_snapshot_changed
// service code, the P4-003/P4-006 snapshot-changed pattern), and a STRUCTURE
// revision mismatch is 409 receipt_stale. Content takes precedence when both
// moved (the contract model checks the content revision first); callers guard
// with (contentStale || structureStale) and pass contentStale. Both are
// recorded outcomes with zero writes.
func exactReplaceApplyStalenessCode(contentStale bool) string {
	if contentStale {
		return CodeExactReplaceSnapshotChanged
	}
	return "receipt_stale"
}

// exactReplaceApplyMismatchCode maps one bound-counter mismatch name from
// revalidateExactReplaceBoundRevisions to the registered apply staleness
// classification (see exactReplaceApplyStalenessCode): the structure counter
// is receipt_stale; the target content counter and every per-namespace
// content counter are revision_conflict (via exact_replace_snapshot_changed).
func exactReplaceApplyMismatchCode(mismatch string) string {
	if mismatch == "structureRevision" {
		return "receipt_stale"
	}
	return CodeExactReplaceSnapshotChanged
}
