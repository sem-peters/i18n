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
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file implements the P4-006 atomic previous-environment copy
// (requirements DFF-003, DFF-004, DFF-005, DFF-006, RT-003, API-008,
// AUTH-003): the copy-preview flow (mounted on the registered
// copy-previous:preview route) and the copy-apply flow (mounted on the
// registered copy-previous:apply route), plus the `environment-replaced`
// outbox event POLICY on top of the generic P4-005 primitive (the primitive
// itself stays generic — ADR-0050).
//
// # Copy preview (coordinator pin 1)
//
// PreviewPreviousCopy issues copy-preview receipts EXCLUSIVELY through
// Service.PlanPreviousCopy — which enforces the DFF-003 immediate-predecessor
// rule in-snapshot over the unfiltered full mirror — and issues from the
// plan's ReceiptBinding() (operation applyPreviousCopy, the APPLY operation
// the preview authorizes). The registered CopyPreviewRequest carries no
// client source selector, so the flow pre-resolves the immediate predecessor
// in a short read-only order read (after target authorization, preserving the
// anti-enumeration ordering of ADR-0054 decision 4) and passes it as the
// PROPOSED source; the planner re-verifies it inside its one snapshot and
// fails closed (409 copy_predecessor_changed → wire revision_conflict) under
// a concurrent reorder. PreviewDiff never mints copy-operation receipts on
// any path (coordinator pin 2, closed in receipts.go).
//
// # Copy apply (coordinator pins 3 and 5, DFF-004/DFF-005/DFF-006)
//
// ApplyPreviousCopy runs the first-time apply in the R-A three-phase
// structure (P4-006 fix round ruling G-1, recorded in ADR-0055 — the same
// pattern the P4-003 preview flow uses):
//
//   - Phase A (outside any write tx): ONE short read-only transaction reads
//     only the review-basis metadata (three indexed reads) and classifies a
//     stale declared basis EARLY — before the O(K×L) content reads are paid
//     (R-Q cheap-metadata-first).
//   - Phase B (outside any lock): ONE read-only repeatable-read snapshot
//     transaction — the in-snapshot DFF-003 predecessor enforcement, the
//     shared diff read set, and the set-based per-namespace revisions —
//     commits BEFORE the computation; the diff, the change-set hash, the
//     staged mirror classification, and the receipt binding are computed
//     OUTSIDE any transaction, so no write lock is held during the O(K×L)
//     work (the SQLite _txlock=immediate rule). The per-value revision maps
//     are NOT built on this path (nothing reads them — perf minor).
//   - Phase C (ONE short DoTx write tx), in this order:
//      1. lockApplicationRevisionRowTx FIRST (the domain mutator convention)
//         — every later read describes one coherent state on both backends;
//      2. re-resolve the immediate predecessor IN-SNAPSHOT through tx
//         (pin 3 — the backstop that fails closed under a concurrent
//         reorder even if a receipt was wrongly minted);
//      3. revalidate authorization INSIDE the tx (pin 5) through the
//         tx-bound, cache-less engine (Config.EngineOn): the AUTH-003 copy
//         row — source read + target read + target copy
//         (authz.ActionEnvironmentCopy). A revocation committed before this
//         statement ABORTS WITHOUT RECORDING (ruling G-2): the registered
//         replay contract forbids recording 403, so the handler aborts the
//         execution — zero writes, no durable record, a FRESH 403, and a
//         same-key retry re-executes instead of replaying;
//      4. re-read ALL bound revisions through the tx (set-based,
//         O(namespaces) statements — NOT O(K×L)): any mismatch vs the plan's
//         snapshot revisions is a recorded 409 receipt_stale with ZERO
//         writes; all match → the pre-computed plan is valid by construction
//         (DOM-011 monotonic revisions guarantee identical content — the
//         serialization basis verified in ADR-0055);
//      5. verify the copy-apply body declarations against the plan's
//         vectors (recorded rejection BEFORE any write) and the declared
//         change-set hash against the PRE-COMPUTED plan hash — no in-tx
//         O(K×L) recompute (recorded reasoning in ADR-0055);
//      6. consume/validate the receipt through tx against the plan binding
//         (which step 4 proved equal to the live state) — rejections record
//         WITHOUT consuming;
//      7. execute the staged SET-BASED mirror writes (DFF-006 —
//         domain.MirrorChangeSetFromDiff classified in phase B +
//         TranslationStore.ApplyMirrorTx; no row-by-row writes) — the target
//         content/per-namespace revisions advance once on the actual-change
//         path inside ApplyMirrorTx (a no-op apply advances nothing —
//         addendum §3);
//      8. append EXACTLY ONE `environment-replaced` outbox event in the same
//         tx (RT-003/DFF-006) — a no-op apply still emits exactly one with
//         noop:true, zero counts, and unchanged revisions (addendum §3);
//      9. return the outcome; the completed idempotency record commits in
//         the same transaction (ADR-0011 section 4).
//
// Every classified rejection before the first content write is a RECORDED
// known-failure outcome (it commits only the idempotency record — zero
// content writes); every error at or after the first content write propagates
// so the transaction rolls back (no partial mirror, no orphan event, no
// consumed receipt). A handler error follows idempotency recovery
// (recovery_required) — never a silent re-execution. Phase A/B failures
// return FRESH (they run before the idempotency primitive — the established
// P4-003 R-A pattern; recorded in ADR-0055).
//
// # API-008 (ADR-0011, ADR-0053)
//
// Both flows route through the shared idempotency primitive: ULID keys scoped
// by subject+operation+application, canonical payload hash (the preview hashes
// the registered CopyPreviewRequest fields plus the exact query spellings and
// any presented receipt; the apply hashes the canonical copy-apply-v1 body
// WITH the exact X-I18N-Receipt value via HashBodyEnvelopeWithReceipt —
// rulings R-M/R-S), single-flight, completed-record lookup BEFORE every stale
// check (an own-commit retry replays the original status and bounded summary —
// never a raw receipt token), 409 on payload mismatch, 410 after expiry
// without re-execution.
//
// # environment-replaced event policy (P4-006 owns the policy)
//
//   - StreamID: the application slug (ADR-0017 realtime_sequence_domain =
//     (application_slug); the outbox per-stream sequence is the advanced
//     realtime sequence for this feed in Phase 4 — the reconciliation with
//     application_revisions.realtime_sequence remains P5-001 scope per
//     ADR-0050).
//   - Type: "environment-replaced".
//   - Payload: canonical JSON {schemaVersion:1, kind:"environment-replaced",
//     application, sourceEnvironment, targetEnvironment, noop, changeCounts,
//     sourceContentRevision, targetContentRevision (post-apply),
//     structureRevision (unchanged), changeSetHash}. A no-op apply carries
//     noop:true, all-zero counts, and the unchanged revisions.
//
// Phase 4 proves durable post-commit events and the explicit authorized REST
// snapshot refresh (the apply summary carries the post-apply target revision
// vector; the existing GET environment export serves the ETag/vector read) —
// NOT WebSocket wakeup or client convergence (Phase 5).

// RouteCopyPreviousApply is the registered route template of the copy-apply
// endpoint (OpenAPI operationId applyPreviousCopy). The environmentSlug path
// parameter is the copy TARGET.
const RouteCopyPreviousApply = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply"

// The environment-replaced outbox event policy (P4-006; the generic primitive
// in internal/outbox defines no type constants — ADR-0050).
const (
	// EventTypeEnvironmentReplaced is the event type of the one durable event
	// every copy apply commits in its content transaction (DFF-006, RT-003).
	EventTypeEnvironmentReplaced = "environment-replaced"
	// environmentReplacedKind is the payload document kind.
	environmentReplacedKind = "environment-replaced"
)

// CopyPreviewCommand is one copy-preview request (P4-006, DFF-003, DFF-004,
// API-008): plan the full mirror of TargetEnvironmentSlug from its immediate
// predecessor via PlanPreviousCopy and issue an opaque receipt binding the
// plan, idempotently. The source is NEVER client-selected — the flow resolves
// the immediate predecessor itself (the registered CopyPreviewRequest has no
// source selector) and the planner re-verifies it in-snapshot.
type CopyPreviewCommand struct {
	ApplicationSlug       string
	TargetEnvironmentSlug string
	// ExpectedSourceContentRevision, ExpectedTargetContentRevision, and
	// ExpectedStructureRevision are the client-declared review basis (the
	// registered CopyPreviewRequest revision fields, decimal strings —
	// registered-REQUIRED on the wire; optional at the service layer for
	// direct callers). A declaration that no longer matches the planned state
	// is a recorded 409 copy_snapshot_changed (wire revision_conflict) —
	// DFF-004: stale state requires a fresh preview.
	ExpectedSourceContentRevision string
	ExpectedTargetContentRevision string
	ExpectedStructureRevision     string
	// IdempotencyKey is the API-008 idempotency key of this preview request:
	// one canonical uppercase ULID, unique per (subject, previewPreviousCopy,
	// application). REQUIRED.
	IdempotencyKey string
	// Order is the registered deterministic pagination direction ("", "asc",
	// "desc").
	Order string
	// Limit, LimitSet, LimitRaw, Cursor paginate the value-level details page
	// (the registered limit/cursor query parameters; LimitRaw is the EXACT
	// wire spelling hashed into the payload hash — ruling m3). Cursor must be
	// a values-kind diff cursor of this exact query (validated against the
	// resolved predecessor).
	Limit    int
	LimitSet bool
	LimitRaw string
	Cursor   string
	// ReceiptToken is the X-I18N-Receipt capability presented when Cursor
	// continues a copy-review session: subsequent paginated page requests
	// REQUIRE the receipt that issued the cursor (R-F route-family rules).
	ReceiptToken string
}

// CopyPreviewResult is the service's answer to one CopyPreviewCommand. On a
// committed FIRST execution it carries the plan, the issued opaque receipt
// (the raw token returned exactly once), the first value-details page, and the
// bounded result summary. On a REPLAY it carries ONLY the original status, the
// byte-identical bounded summary, and the replay/redaction metadata — never
// the raw receipt token and never a re-computed plan (API-008).
type CopyPreviewResult struct {
	// Operation is the registered preview operationId that scoped this
	// request's idempotency key (previewPreviousCopy).
	Operation string
	// Plan is the one-snapshot full-mirror plan the receipt binds. Zero on
	// replay and on recorded failures.
	Plan CopyPlan
	// Receipt is the issued receipt. Zero on replay (ReceiptRedacted) and on
	// recorded failures — the raw token is NEVER replayed.
	Receipt receipts.IssuedReceipt
	// Details is the first page of value-level delta details under the
	// planned snapshot; NextCursor continues the pagination on the same
	// snapshot under the same receipt (R-F). Zero on replay.
	Details    []domain.DiffValueDetail
	NextCursor string
	// Status is the original HTTP status of the outcome (200 on success).
	Status int
	// Code is the stable machine-readable failure code of a RECORDED failure
	// outcome (empty on success).
	Code string
	// Summary is the bounded non-secret canonical result summary,
	// byte-identical on replay.
	Summary []byte
	// Replayed reports a completed-record replay (no re-execution).
	Replayed bool
	// ReceiptRedacted reports that the operation produces a one-time receipt
	// and this answer omits the raw token.
	ReceiptRedacted bool
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require.
	Record MutationRecordMeta
}

// Err returns a non-nil *Error when the result is a recorded failure outcome
// (Status >= 400) and nil for a success.
func (r CopyPreviewResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("copy preview recorded a failure outcome (status %d)", r.Status))
}

// CopyApplyCommand is one copy-apply request (P4-006, DFF-004, DFF-005,
// API-008): atomically apply the reviewed immediate-predecessor full mirror in
// one transaction. The receipt is REQUIRED (X-I18N-Receipt) and its exact
// value is hashed into the API-008 payload hash together with the canonical
// copy-apply-v1 body.
type CopyApplyCommand struct {
	ApplicationSlug       string
	TargetEnvironmentSlug string
	// SourceContentRevision, TargetContentRevision, StructureRevision, and
	// ChangeSetHash are the client-declared reviewed basis of the registered
	// copy-apply-v1 body (strict-decoded by the HTTP layer). First execution
	// verifies them against the current in-transaction state BEFORE any
	// write: a revision mismatch is a recorded 409 receipt_stale, a
	// change-set hash mismatch a recorded 409 receipt_hash_mismatch.
	SourceContentRevision string
	TargetContentRevision string
	StructureRevision     string
	ChangeSetHash         string
	// Body is the API-008 idempotency body representation computed by the
	// HTTP layer from the raw request bytes (media type, schema version,
	// payload SHA-256) — the canonical payload hash binds the exact wire
	// bytes a retry replays (the BulkUpsertCommand.Body convention).
	Body idempotency.Body
	// IdempotencyKey is the API-008 idempotency key: one canonical uppercase
	// ULID, unique per (subject, applyPreviousCopy, application). REQUIRED.
	IdempotencyKey string
	// ReceiptToken is the REQUIRED X-I18N-Receipt capability whose exact
	// value is included in the API-008 payload hash.
	ReceiptToken string
}

// CopyApplyOutcome is the committed first-execution domain answer of one copy
// apply. Zero on replay and on recorded failures (API-008 replays the original
// status and bounded summary, never a re-execution).
type CopyApplyOutcome struct {
	Application       string
	SourceEnvironment string
	TargetEnvironment string
	// Noop reports a no-op apply (the source already equaled the target): zero
	// change counts, unchanged content/structure revisions, and exactly one
	// noop environment-replaced event (addendum §3).
	Noop         bool
	ChangeCounts ChangeCounts
	// TargetVector is the POST-APPLY target revision vector (content revision
	// advanced once on the actual-change path, unchanged on a no-op) — the
	// apply response lets the client refresh its snapshot (deliverable 3).
	TargetVector  canonical.RevisionVector
	ChangeSetHash string
	// SourceContentRevision is the source environment's content revision read
	// in the apply transaction (bound into the event payload).
	SourceContentRevision string
	// OutboxStream and OutboxSequence identify the one durable
	// environment-replaced event committed in the same transaction.
	OutboxStream   string
	OutboxSequence int64
}

// CopyApplyResult is the service's answer to one CopyApplyCommand, mirroring
// the MutationResult contract: a RECORDED outcome (success or known domain
// failure) returns with nil error; a pre-execution rejection returns a non-nil
// *Error and is never recorded.
type CopyApplyResult struct {
	Status   int
	Code     string
	Summary  []byte
	Replayed bool
	// Result carries the committed apply answer on a first execution; zero on
	// replay and on recorded failures by design.
	Result CopyApplyOutcome
	Record MutationRecordMeta
}

// MutationResult converts the apply result to the shared mutation-result shape
// the HTTP layer renders (mutation-result-v1 / idempotent-replay-v1).
func (r CopyApplyResult) MutationResult() MutationResult {
	return MutationResult{
		Status:   r.Status,
		Summary:  r.Summary,
		Code:     r.Code,
		Replayed: r.Replayed,
		Record:   r.Record,
	}
}

// Err returns a non-nil *Error when the result is a recorded failure outcome.
func (r CopyApplyResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("copy apply recorded a failure outcome (status %d)", r.Status))
}

// copyResourceID renders the bounded resource identity of one copy flow for
// recorded summaries.
func copyResourceID(applicationSlug, sourceSlug, targetSlug string) string {
	return boundResourceID("environment", applicationSlug+"/"+sourceSlug+"/"+targetSlug)
}

// validateCopyPreviewCommand runs the grant-independent input validation of
// one copy-preview request: actor shape, the target slug, the declared
// revision shapes, the order value, the page limit, and the receipt rules for
// cursor continuations (R-F). The application slug is deliberately NOT
// validated here — resolveApplication performs the identical check with the
// identical 400 (P4-004 fix round ruling m2). The cursor's query binding is
// validated after the predecessor pre-resolution (the source is
// server-resolved — see PreviewPreviousCopy).
func validateCopyPreviewCommand(actor Actor, cmd CopyPreviewCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	switch cmd.Order {
	case "", "asc", "desc":
	default:
		return newError(400, CodeInvalidArgument, fmt.Errorf("order %q: want \"asc\" or \"desc\"", cmd.Order))
	}
	if _, err := validateDiffPageLimit(cmd.Limit); err != nil {
		return err
	}
	for name, revision := range map[string]string{
		"sourceContentRevision": cmd.ExpectedSourceContentRevision,
		"targetContentRevision": cmd.ExpectedTargetContentRevision,
		"structureRevision":     cmd.ExpectedStructureRevision,
	} {
		if revision != "" {
			if _, err := strconv.ParseUint(revision, 10, 64); err != nil {
				return newError(400, CodeInvalidArgument, fmt.Errorf("%s: want an unsigned decimal revision string: %w", name, err))
			}
		}
	}
	if cmd.Cursor != "" {
		// R-F: a cursor continues the review session the preview receipt
		// authorized, so the receipt capability is REQUIRED and must carry
		// the opaque token grammar.
		if cmd.ReceiptToken == "" {
			return newError(400, "validation_failed", fmt.Errorf(
				"cursor continuation requires the X-I18N-Receipt capability of the review session"))
		}
		if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
			return newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
		}
	} else if cmd.ReceiptToken != "" {
		return newError(400, "validation_failed", fmt.Errorf(
			"X-I18N-Receipt is only accepted together with a pagination cursor on the copy-preview route; first pages need no receipt"))
	}
	return nil
}

// validateCopyApplyCommand runs the grant-independent input validation of one
// copy-apply request: actor shape, both slugs, the required receipt token, the
// declared body field shapes, and the idempotency key presence.
func validateCopyApplyCommand(actor Actor, cmd CopyApplyCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	if cmd.ReceiptToken == "" {
		return newError(400, "invalid_receipt", fmt.Errorf("the X-I18N-Receipt capability is required for a copy apply"))
	}
	if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
		return newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
	}
	if cmd.IdempotencyKey == "" {
		return newError(400, "invalid_idempotency_key", fmt.Errorf("the Idempotency-Key header is required"))
	}
	for name, revision := range map[string]string{
		"sourceContentRevision": cmd.SourceContentRevision,
		"targetContentRevision": cmd.TargetContentRevision,
		"structureRevision":     cmd.StructureRevision,
	} {
		if revision == "" {
			return newError(400, CodeInvalidArgument, fmt.Errorf("%s is required", name))
		}
		if _, err := strconv.ParseUint(revision, 10, 64); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("%s: want an unsigned decimal revision string: %w", name, err))
		}
	}
	if cmd.ChangeSetHash == "" {
		return newError(400, CodeInvalidArgument, fmt.Errorf("changeSetHash is required"))
	}
	if !canonical.ValidSha256Digest(cmd.ChangeSetHash) {
		return newError(400, CodeInvalidArgument, fmt.Errorf("changeSetHash: want a sha256: hex digest"))
	}
	return nil
}

// resolveCopyPredecessorPre resolves the target's immediate predecessor in a
// SHORT read-only transaction (the pre-resolution the copy flows need before
// authorization and cursor validation: the registered wire contract carries no
// client source selector). It runs AFTER the target authorization, preserving
// the anti-enumeration ordering of ADR-0054 decision 4 (403 precedes the
// existence classifications for ungranted callers). The planner and the apply
// handler re-verify the resolved predecessor in-snapshot, so this pre-read is
// never the enforcement point — it only names the proposed source.
//
// Classifications match the planner exactly: target not in the order → 404
// environment_not_found; target is the first environment → 400
// invalid_argument. The predecessor's identity is never echoed in a rejection.
func (s *Service) resolveCopyPredecessorPre(ctx context.Context, application domain.Application, targetSlug string) (string, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	order, err := domain.NewEnvironmentStore(tx, s.rebind, s.storeOpts...).EnvironmentOrder(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return "", newError(status, code, fmt.Errorf("read environment order: %w", err))
	}
	if _, ok := order.BySlug(targetSlug); !ok {
		return "", newError(404, CodeEnvironmentNotFound,
			fmt.Errorf("target environment %q", targetSlug))
	}
	predecessor, ok := order.Predecessor(targetSlug)
	if !ok {
		return "", newError(400, CodeInvalidArgument,
			fmt.Errorf("target environment %q is the first environment of application %q and has no immediate predecessor", targetSlug, application.Slug))
	}
	if err := tx.Commit(); err != nil {
		return "", newError(500, CodeInternalError, fmt.Errorf("commit predecessor pre-read: %w", err))
	}
	return predecessor.Slug, nil
}

// authorizeEnvironmentCopy authorizes the AUTH-003 "Copy previous
// environment" row — source read + target read + target copy at
// whole-environment scope (application scope includes all environments) — as
// ONE compound engine decision (authz.ActionEnvironmentCopy), before the
// idempotency primitive.
func (s *Service) authorizeEnvironmentCopy(ctx context.Context, actor Actor, applicationID, sourceSlug, targetSlug string) error {
	decision, err := s.engine.Authorize(ctx, authz.Request{
		Subject:           actor.Subject,
		Action:            authz.ActionEnvironmentCopy,
		ApplicationID:     applicationID,
		Environment:       targetSlug,
		SourceEnvironment: sourceSlug,
	})
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize copy: %w", err))
	}
	if !decision.Allowed {
		return errPermissionDenied(authz.ActionEnvironmentCopy, decision.Reason)
	}
	return nil
}

// authorizeOnTx revalidates one authorization decision with every input read
// through the given transaction (P4-006 coordinator pin 5, recorded in
// ADR-0055): the engine is built per call by Config.EngineOn over the tx
// handle and must be cache-less, so the decision reads FRESH grant and marker
// state — a revocation that committed before this statement is honored even
// when the pool-bound engine's cache would still serve the old grants. Nil
// EngineOn fails closed with a coded internal error.
func (s *Service) authorizeOnTx(ctx context.Context, tx *sql.Tx, actor Actor, request authz.Request) error {
	if s.engineOn == nil {
		return newError(500, CodeInternalError, fmt.Errorf("in-transaction authorization is not configured"))
	}
	request.Subject = actor.Subject
	decision, err := s.engineOn(tx).Authorize(ctx, request)
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize %q in-transaction: %w", request.Action, err))
	}
	if !decision.Allowed {
		return errPermissionDenied(request.Action, decision.Reason)
	}
	return nil
}

// copyApplyPlan is the phase-B product of one copy apply (R-A, ruling G-1,
// recorded in ADR-0055): the pre-computed mirror plan — the resolved source,
// the one-snapshot diff, the staged mirror change set classified from that
// snapshot, and the receipt binding — all computed OUTSIDE any write
// transaction. Phase C re-verifies every bound revision through its write
// transaction; all match → this plan is valid by construction (DOM-011
// monotonic revisions guarantee identical content), all mismatch → recorded
// 409 with zero writes.
type copyApplyPlan struct {
	source  string
	diff    EnvironmentDiff
	mirror  domain.MirrorChangeSet
	binding receipts.Binding
}

// assembleApplyPlan computes the phase-B plan from one snapshot read: the
// diff and change-set hash WITHOUT the per-value revision maps (nothing on
// the apply path reads them — receiptBindingFromDiff and computeChangeSetHash
// bind only counts/vectors/hash/scopes; the maps exist for the R-G wire
// rendering on the preview path only), the staged mirror classification, and
// the receipt binding. Pure computation over already-read rows.
func (s *Service) assembleApplyPlan(ctx context.Context, application domain.Application, diffCmd DiffCommand, source string, read diffSnapshotRead, namespaceRevisions map[string]string) (copyApplyPlan, error) {
	diff, err := computeDiffFromSnapshotWithoutValueRevisions(ctx, application, diffCmd, read)
	if err != nil {
		return copyApplyPlan{}, err
	}
	mirror, err := domain.MirrorChangeSetFromDiff(diff.Result, read.targetValues, application.ID, diffCmd.TargetEnvironmentSlug, s.now())
	if err != nil {
		return copyApplyPlan{}, newError(500, CodeInternalError, fmt.Errorf("classify mirror change set: %w", err))
	}
	return copyApplyPlan{
		source:  source,
		diff:    diff,
		mirror:  mirror,
		binding: receiptBindingFromDiff(diff, receipts.OperationApplyPreviousCopy, "", namespaceRevisions),
	}, nil
}

// computeApplyPlanOutsideTx runs phase B (R-A): ONE read-only repeatable-read
// snapshot transaction — the in-snapshot DFF-003 predecessor enforcement, the
// shared diff read set, and the set-based per-namespace revisions — commits
// BEFORE the computation; the O(K×L) diff, change-set hash, and mirror
// classification then run OUTSIDE any transaction, so no write lock is held
// during the compute (the SQLite _txlock=immediate rule). The
// copyApplyAfterSnapshotReadHook fires after the snapshot commit and before
// the compute (test instrumentation, ADR-0055 §15).
func (s *Service) computeApplyPlanOutsideTx(ctx context.Context, application domain.Application, diffCmd DiffCommand, planCmd CopyPlanCommand) (copyApplyPlan, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return copyApplyPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Predecessor resolution and enforcement join the SAME snapshot as every
	// content read (the one-snapshot read rule, ADR-0053 §Decision 3).
	source, err := s.resolveCopyPredecessorOn(ctx, tx, application, planCmd)
	if err != nil {
		return copyApplyPlan{}, err
	}
	read, err := s.readDiffSnapshotOn(ctx, tx, application, diffCmd)
	if err != nil {
		return copyApplyPlan{}, err
	}
	// The per-namespace content revisions join the SAME snapshot: one
	// set-based query on the same transaction (the NamespaceContentRevisionOn
	// skip-check contract — readDiffSnapshotOn proved existence on this
	// handle).
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, diffCmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return copyApplyPlan{}, err
		}
		return copyApplyPlan{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return copyApplyPlan{}, newError(500, CodeInternalError, fmt.Errorf("commit copy apply snapshot: %w", err))
	}
	// Test instrumentation: fires after the snapshot read commits and before
	// the O(K×L) compute, so a test can commit a concurrent edit inside the
	// compute window deterministically and prove the phase-C revalidation
	// catches it (recorded 409, zero writes) — never a torn or lost write.
	if s.copyApplyAfterSnapshotReadHook != nil {
		s.copyApplyAfterSnapshotReadHook(ctx)
	}
	// Pure computation after the commit: no transaction — therefore no write
	// lock — is held during the diff computation, the change-set hash, and
	// the mirror classification (R-A).
	return s.assembleApplyPlan(ctx, application, diffCmd, source, read, namespaceRevisions)
}

// computeApplyPlanOn is the in-transaction variant of phase B for the rare
// monotonic edge of the stale-basis path (the declaration named a future
// revision that has since arrived): every read runs through the caller's
// write transaction (the SQLite MaxOpenConns(1) self-deadlock rule — the
// handler contract requires every database access through the provided tx).
func (s *Service) computeApplyPlanOn(ctx context.Context, tx *sql.Tx, application domain.Application, diffCmd DiffCommand, planCmd CopyPlanCommand) (copyApplyPlan, error) {
	source, err := s.resolveCopyPredecessorOn(ctx, tx, application, planCmd)
	if err != nil {
		return copyApplyPlan{}, err
	}
	read, err := s.readDiffSnapshotOn(ctx, tx, application, diffCmd)
	if err != nil {
		return copyApplyPlan{}, err
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, diffCmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return copyApplyPlan{}, err
		}
		return copyApplyPlan{}, newError(status, code, err)
	}
	return s.assembleApplyPlan(ctx, application, diffCmd, source, read, namespaceRevisions)
}

// EnvironmentDiff renders the EnvironmentDiff view of one CopyPlan (the same
// assembly CopyPlan.ReceiptBinding delegates through), for the snapshot
// fingerprint, pagination, and wire-rendering helpers that consume an
// EnvironmentDiff.
func (p CopyPlan) EnvironmentDiff() EnvironmentDiff {
	return EnvironmentDiff{
		Application:          p.Application,
		SourceEnvironment:    p.SourceEnvironment,
		TargetEnvironment:    p.TargetEnvironment,
		SourceVector:         p.SourceVector,
		TargetVector:         p.TargetVector,
		Locales:              p.Locales,
		Namespaces:           p.Namespaces,
		Result:               p.Result,
		ChangeSetHash:        p.ChangeSetHash,
		SourceValueRevisions: p.SourceValueRevisions,
		TargetValueRevisions: p.TargetValueRevisions,
	}
}

// declaredCopyBasisMismatchMeta returns the name of the first declared
// revision expectation that no longer matches the phase-A metadata, or ""
// when every present expectation matches (or none was declared).
func declaredCopyBasisMismatchMeta(cmd CopyPreviewCommand, meta previewMetadata) string {
	if cmd.ExpectedSourceContentRevision != "" && cmd.ExpectedSourceContentRevision != meta.sourceContentRevision {
		return "sourceContentRevision"
	}
	if cmd.ExpectedTargetContentRevision != "" && cmd.ExpectedTargetContentRevision != meta.targetContentRevision {
		return "targetContentRevision"
	}
	if cmd.ExpectedStructureRevision != "" && cmd.ExpectedStructureRevision != meta.structureRevision {
		return "structureRevision"
	}
	return ""
}

// copyPreviewPayloadHash builds the canonical API-008 payload hash of one
// copy-preview request (R-D): the ADR-0011 envelope over the registered
// previewPreviousCopy operationId, the application scope, the registered
// copy-previous:preview route template with its path parameters and the
// pagination query values as EXACT wire spellings (ruling m3), and the
// registered CopyPreviewRequest body fields verbatim in canonical form under
// the registered contentSchema. A presented receipt (continuations) is hashed
// into the envelope under "receipt" (ADR-0016).
func copyPreviewPayloadHash(cmd CopyPreviewCommand, applicationScope string) (string, error) {
	body := canonical.Object{}
	if cmd.ExpectedSourceContentRevision != "" {
		body["sourceContentRevision"] = cmd.ExpectedSourceContentRevision
	}
	if cmd.ExpectedTargetContentRevision != "" {
		body["targetContentRevision"] = cmd.ExpectedTargetContentRevision
	}
	if cmd.ExpectedStructureRevision != "" {
		body["structureRevision"] = cmd.ExpectedStructureRevision
	}
	raw, err := canonical.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("canonical copy preview request body: %w", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return "", err
	}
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
		Operation:        receipts.OperationPreviewPreviousCopy,
		ApplicationScope: applicationScope,
		Target: idempotency.Target{
			Method: "POST",
			Route:  RouteCopyPreviousPreview,
			Path:   map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug},
			Query:  query,
		},
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeOrdinaryJSON,
			ContentSchema: contentSchemaCopyPreviewRequest,
			SchemaVersion: 1,
			PayloadSHA256: payloadSHA256,
		},
		Receipt: cmd.ReceiptToken,
	})
}

// buildCopyPreviewSummary renders the bounded non-secret canonical result
// summary of one successful copy-preview issuance (the closed
// idempotent-replay-v1 summary set; never the raw token, never value content).
func buildCopyPreviewSummary(plan CopyPlan, issued receipts.IssuedReceipt) []byte {
	document := canonical.Object{
		"resourceType":     "environment",
		"resourceId":       copyResourceID(plan.Application, plan.SourceEnvironment, plan.TargetEnvironment),
		"state":            "previewed",
		"changeSetHash":    plan.ChangeSetHash,
		"receiptRedacted":  true,
		"receiptExpiresAt": formatSummaryTimestamp(issued.Record.ExpiresAt),
	}
	counts := plan.ChangeCounts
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

// copyPreviewRecordedFailure converts one known service rejection into a
// recorded failure outcome (nil error), or returns the error unchanged when it
// is not a classified *Error (infrastructure failures follow recovery instead
// of being recorded).
func copyPreviewRecordedFailure(err error, resourceID string) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return idempotency.Outcome{
			Status:  svcErr.Status,
			Summary: buildSummary("environment", resourceID, svcErr.Code, nil),
			Failure: &idempotency.Failure{Code: svcErr.Code},
		}, nil
	}
	return idempotency.Outcome{}, err
}

// recordedCopyFailureOutcome builds the recorded failure outcome for one
// classified rejection of a copy flow.
func recordedCopyFailureOutcome(status int, code, resourceID string) idempotency.Outcome {
	return recordedCopyFailureOutcomeDetailed(status, code, resourceID, nil)
}

// recordedCopyFailureOutcomeDetailed is recordedCopyFailureOutcome plus
// optional structured rejection details (P4-007 round-2, coordinator ruling
// D-44): the details ride in the bounded recorded summary, so the recorded
// outcome and its idempotent replays identify the offense. Populated only for
// the DFF-007 completeness family (the caller's own payload positions);
// every other rejection passes nil and the summary shape is unchanged.
func recordedCopyFailureOutcomeDetailed(status int, code, resourceID string, details []ErrorDetail) idempotency.Outcome {
	return idempotency.Outcome{
		Status:  status,
		Summary: buildSummaryDetailed("environment", resourceID, code, nil, details),
		Failure: &idempotency.Failure{Code: code},
	}
}

// PreviewPreviousCopy plans the previous-environment full mirror of one target
// environment from its immediate predecessor (DFF-003, DOM-006) and issues an
// opaque receipt binding the plan (DFF-004, API-008) — EXCLUSIVELY through
// PlanPreviousCopy (coordinator pin 1), never through PreviewDiff.
//
// Processing order: grant-independent validation → application resolution →
// target authorization (content.read whole-environment, caller-named slug) →
// predecessor pre-resolution (short read-only order read) → cursor query
// binding validation against the resolved triple → source authorization
// (fail-closed both sides, before the idempotency primitive) → plan via
// PlanPreviousCopy (re-verifies the predecessor in-snapshot and re-authorizes
// both sides) → the API-008 idempotent execution (ONE short DoTx write
// transaction that revalidates every bound revision through the tx, re-verifies
// the declared basis and cursor fingerprint, read-only Checks the presented
// receipt for continuations, and inserts the receipt from the plan binding
// through the same transaction — receipt and completed outcome commit
// atomically, R-C).
//
// Cursor continuations re-issue a fresh receipt from the fresh plan binding
// (the same semantics as the P4-003 diff-preview continuations) and require
// the X-I18N-Receipt capability of the review session (R-F route-family
// rules). A completed same-key retry replays the original status and bounded
// summary with receiptRedacted:true and NEVER the raw token; a same-key
// different-payload retry is 409; an expired key is 410 without re-execution.
func (s *Service) PreviewPreviousCopy(ctx context.Context, actor Actor, cmd CopyPreviewCommand) (CopyPreviewResult, error) {
	if s.receipts == nil {
		return CopyPreviewResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	if err := validateCopyPreviewCommand(actor, cmd); err != nil {
		return CopyPreviewResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return CopyPreviewResult{}, err
	}
	// Target authorization runs BEFORE the predecessor pre-read, preserving
	// the anti-enumeration ordering (ADR-0054 decision 4): an ungranted caller
	// is denied 403 before any existence classification.
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return CopyPreviewResult{}, err
	}
	source, err := s.resolveCopyPredecessorPre(ctx, application, cmd.TargetEnvironmentSlug)
	if err != nil {
		return CopyPreviewResult{}, err
	}
	// The cursor's query binding is validated against the RESOLVED triple
	// (the source is server-resolved, so this half cannot run before the
	// predecessor pre-read — recorded decision D-16 in ADR-0055; the cursor
	// shape and receipt-family rules were validated grant-independently
	// upfront).
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		Order:                 cmd.Order,
	}
	if cmd.Cursor != "" {
		if err := ValidateDiffCursor(cmd.Cursor, DiffKindValues, diffCmd, cmd.ReceiptToken); err != nil {
			return CopyPreviewResult{}, err
		}
	}
	// Source authorization (fail-closed both sides) runs BEFORE the
	// idempotency primitive: a revocation denies a replay immediately and
	// authorization failures are never recorded.
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, source, ""); err != nil {
		return CopyPreviewResult{}, err
	}

	// Pin 1: the plan — and therefore the receipt binding — comes EXCLUSIVELY
	// from PlanPreviousCopy, which enforces the DFF-003 immediate-predecessor
	// rule in-snapshot over the unfiltered full mirror.
	//
	// Phase A (R-Q cheap-metadata-first, P4-006 fix round ruling G-1 folded
	// with coherence minor R-Q, recorded in ADR-0055): ONE short read-only
	// transaction reads only the review-basis metadata and classifies a stale
	// declared basis EARLY — before the O(K×L) plan is paid. A stale basis
	// records the 409 from the cheap read (the handler re-verifies in-tx); a
	// matching basis pays the phase-B plan (whose snapshot read commits
	// before the computation, so no write lock is held during the O(K×L)
	// work — R-A).
	meta, err := s.readPreviewMetadata(ctx, application, diffCmd)
	if err != nil {
		return CopyPreviewResult{}, err
	}
	basisStale := declaredCopyBasisMismatchMeta(cmd, meta) != ""

	var plan CopyPlan
	if !basisStale {
		plan, err = s.PlanPreviousCopy(ctx, actor, CopyPlanCommand{
			ApplicationSlug:       cmd.ApplicationSlug,
			SourceEnvironmentSlug: source,
			TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		})
		if err != nil {
			return CopyPreviewResult{}, err
		}
	}

	applicationScope := "application:" + application.Slug
	payloadHash, err := copyPreviewPayloadHash(cmd, applicationScope)
	if err != nil {
		return CopyPreviewResult{}, newError(500, CodeInternalError, fmt.Errorf("build copy preview payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        receipts.OperationPreviewPreviousCopy,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return CopyPreviewResult{}, mapIdempotencyError(err)
	}

	resourceID := copyResourceID(cmd.ApplicationSlug, source, cmd.TargetEnvironmentSlug)
	var handler idempotency.TxHandler
	var captured struct {
		issued receipts.IssuedReceipt
		plan   CopyPlan
	}

	if basisStale {
		// The declared basis mismatched the phase-A metadata — the recorded
		// 409 comes from the cheap read WITHOUT paying the plan (R-Q;
		// DFF-004: stale state requires a fresh preview). The handler
		// re-verifies against its own fresh snapshot first; the rare
		// monotonic edge computes the plan inside the transaction and falls
		// through to the issuance handler, whose binding revalidation still
		// fails closed if the state moved.
		handler = s.copyPreviewStaleBasisHandler(application, cmd, diffCmd, resourceID, &captured.issued, &captured.plan)
	} else {
		captured.plan = plan
		if cmd.Cursor != "" {
			// R-F: the continuation presents the review-session receipt. It is
			// validated READ-ONLY here (before the idempotency primitive; a
			// completed record still replays first inside DoTx) against the
			// fresh plan binding (operation applyPreviousCopy — pin 4), and the
			// cursor must bind that exact receipt identity and expiry.
			outcome, ok, rerr := s.checkCopyReviewReceiptForCursor(ctx, cmd, plan, resourceID)
			if rerr != nil {
				return CopyPreviewResult{}, rerr
			}
			if !ok {
				handler = fixedOutcomeHandler(outcome)
			} else {
				handler = s.copyPreviewIssueHandler(application, cmd, diffCmd, plan, resourceID, &captured.issued)
			}
		} else {
			handler = s.copyPreviewIssueHandler(application, cmd, diffCmd, plan, resourceID, &captured.issued)
		}
	}

	result, err := s.idem.DoTx(ctx, request, handler)
	if err != nil {
		return CopyPreviewResult{}, mapIdempotencyError(err)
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
		return CopyPreviewResult{
			Operation:       receipts.OperationPreviewPreviousCopy,
			Status:          result.Status,
			Code:            result.Record.FailureCode,
			Summary:         result.Summary,
			Replayed:        true,
			ReceiptRedacted: result.Record.ReceiptRedacted,
			Record:          recordMeta,
		}, nil
	}
	if result.Status >= 400 {
		return CopyPreviewResult{
			Operation: receipts.OperationPreviewPreviousCopy,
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
		return CopyPreviewResult{}, err // unreachable: validated upfront
	}
	var position *diffCursor
	if cmd.Cursor != "" {
		decoded, derr := decodeDiffCursor(cmd.Cursor)
		if derr != nil {
			return CopyPreviewResult{}, derr // unreachable: validated upfront and checked pre-DoTx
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
		return CopyPreviewResult{}, err
	}
	return CopyPreviewResult{
		Operation:  receipts.OperationPreviewPreviousCopy,
		Plan:       captured.plan,
		Receipt:    captured.issued,
		Details:    details,
		NextCursor: nextCursor,
		Status:     result.Status,
		Summary:    result.Summary,
		Record:     recordMeta,
	}, nil
}

// copyPreviewStaleBasisHandler builds the handler for a declared basis that
// mismatched the phase-A metadata (R-Q cheap-metadata-first). It re-verifies
// the declaration against its own fresh snapshot through the DoTx transaction:
// still stale → the recorded 409 copy_snapshot_changed (no content reads were
// paid in phase B — the copy-specific staleness code whose wire message names
// the truthful recovery, a fresh copy preview, even on a first page where no
// page was ever issued; ruling ux-1, recorded in ADR-0055); the rare monotonic
// edge (the declaration named a future revision that has since arrived) → the
// plan is computed INSIDE this transaction (every read through tx — the
// MaxOpenConns(1) self-deadlock rule) and the issuance handler runs over it,
// whose binding revalidation still fails closed when the state moved. The
// issued receipt and the in-tx plan are captured for the post-DoTx response
// assembly.
func (s *Service) copyPreviewStaleBasisHandler(application domain.Application, cmd CopyPreviewCommand, diffCmd DiffCommand, resourceID string, issued *receipts.IssuedReceipt, plan *CopyPlan) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		meta, err := s.readPreviewMetadataOn(handlerCtx, tx, application, diffCmd)
		if err != nil {
			return copyPreviewRecordedFailure(err, resourceID)
		}
		stillStale := (cmd.ExpectedSourceContentRevision != "" && cmd.ExpectedSourceContentRevision != meta.sourceContentRevision) ||
			(cmd.ExpectedTargetContentRevision != "" && cmd.ExpectedTargetContentRevision != meta.targetContentRevision) ||
			(cmd.ExpectedStructureRevision != "" && cmd.ExpectedStructureRevision != meta.structureRevision)
		if stillStale {
			return recordedCopyFailureOutcome(409, CodeCopySnapshotChanged, resourceID), nil
		}
		// Monotonic edge: the declared basis matches now. Compute the plan
		// inside this transaction and run the issuance handler over it.
		fresh, err := s.planPreviousCopyOn(handlerCtx, tx, application, CopyPlanCommand{
			ApplicationSlug:       cmd.ApplicationSlug,
			SourceEnvironmentSlug: diffCmd.SourceEnvironmentSlug,
			TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		})
		if err != nil {
			return copyPreviewRecordedFailure(err, resourceID)
		}
		*plan = fresh
		return s.copyPreviewIssueHandler(application, cmd, diffCmd, fresh, resourceID, issued)(handlerCtx, tx)
	}
}

// copyPreviewIssueHandler builds the issuance handler: ONE short DoTx write
// transaction that (1) revalidates every bound revision of the plan binding
// through the transaction — a mismatch is a recorded 409 BEFORE the receipt is
// inserted — (2) re-verifies the declared basis and the cursor snapshot
// fingerprint against the fresh state, and (3) inserts the receipt from the
// PLAN binding through the SAME transaction (IssueTx), so the receipt and the
// idempotency completed outcome commit atomically (R-C, ADR-0011 section 4).
func (s *Service) copyPreviewIssueHandler(application domain.Application, cmd CopyPreviewCommand, diffCmd DiffCommand, plan CopyPlan, resourceID string, issued *receipts.IssuedReceipt) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		binding := plan.ReceiptBinding()
		// (1) Every bound revision is re-read through this write
		// transaction's fresh snapshot. A write that committed between the
		// plan snapshot and this transaction advanced a monotonic counter and
		// is detected here — a recorded 409 BEFORE the receipt insert.
		mismatch, err := s.revalidateBoundRevisions(handlerCtx, tx, application, diffCmd, binding)
		if err != nil {
			return copyPreviewRecordedFailure(err, resourceID)
		}
		if mismatch != "" {
			return recordedCopyFailureOutcome(409, CodeCopySnapshotChanged, resourceID), nil
		}
		// (2) The declared basis is re-verified against the fresh state.
		meta, err := s.readPreviewMetadataOn(handlerCtx, tx, application, diffCmd)
		if err != nil {
			return copyPreviewRecordedFailure(err, resourceID)
		}
		if (cmd.ExpectedSourceContentRevision != "" && cmd.ExpectedSourceContentRevision != meta.sourceContentRevision) ||
			(cmd.ExpectedTargetContentRevision != "" && cmd.ExpectedTargetContentRevision != meta.targetContentRevision) ||
			(cmd.ExpectedStructureRevision != "" && cmd.ExpectedStructureRevision != meta.structureRevision) {
			return recordedCopyFailureOutcome(409, CodeCopySnapshotChanged, resourceID), nil
		}
		if cmd.Cursor != "" {
			decoded, derr := decodeDiffCursor(cmd.Cursor)
			if derr != nil {
				return copyPreviewRecordedFailure(derr, resourceID)
			}
			if decoded.Snapshot != diffSnapshotFingerprint(plan.EnvironmentDiff()) {
				return recordedCopyFailureOutcome(409, CodeCopySnapshotChanged, resourceID), nil
			}
		}
		// (3) Issue the receipt from the PLAN binding through the SAME
		// transaction (pin 1: issuance exclusively through PlanPreviousCopy).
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
			Summary:         buildCopyPreviewSummary(plan, issuedReceipt),
			ReceiptRedacted: true,
		}, nil
	}
}

// checkCopyReviewReceiptForCursor validates the presented review-session
// receipt for a copy-preview cursor continuation (R-F) READ-ONLY against the
// fresh plan state: receipts.Check never consumes, enforces the fixed
// 15-minute window (expired → 409 receipt_expired), and revalidates every
// bound field against the plan binding — whose operation is applyPreviousCopy
// (pin 4: copy-review continuations bind the correct operation). The cursor
// must also bind the presented receipt's identity and expiry. It returns the
// recorded failure outcome to route into DoTx when the check fails (ok=false),
// ok=true when the presentation may proceed, and a non-nil error for
// infrastructure failures.
func (s *Service) checkCopyReviewReceiptForCursor(ctx context.Context, cmd CopyPreviewCommand, plan CopyPlan, resourceID string) (outcome idempotency.Outcome, ok bool, err error) {
	binding := plan.ReceiptBinding()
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

// buildCopyApplySummary renders the bounded non-secret canonical result
// summary of one committed copy apply. The field set is the closed
// idempotent-replay-v1 summary set; the post-apply target revision vector lets
// the client refresh its snapshot from the apply response (deliverable 3).
func buildCopyApplySummary(outcome CopyApplyOutcome) []byte {
	document := canonical.Object{
		"resourceType":  "environment",
		"resourceId":    copyResourceID(outcome.Application, outcome.SourceEnvironment, outcome.TargetEnvironment),
		"state":         "replaced",
		"changeSetHash": outcome.ChangeSetHash,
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

// environmentReplacedPayload renders the canonical payload of the one
// environment-replaced outbox event a copy apply commits (the P4-006 event
// policy on top of the generic primitive — ADR-0055). A no-op apply carries
// noop:true, all-zero counts, and the unchanged revisions (addendum §3).
func environmentReplacedPayload(outcome CopyApplyOutcome) (string, error) {
	counts := outcome.ChangeCounts
	document := canonical.Object{
		"schemaVersion":     1,
		"kind":              environmentReplacedKind,
		"application":       outcome.Application,
		"sourceEnvironment": outcome.SourceEnvironment,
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
		"sourceContentRevision": outcome.SourceContentRevision,
		"targetContentRevision": outcome.TargetVector.ContentRevision,
		"structureRevision":     outcome.TargetVector.StructureRevision,
		"changeSetHash":         outcome.ChangeSetHash,
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("marshal environment-replaced payload: %w", err)
	}
	return string(raw), nil
}

// ApplyPreviousCopy atomically applies the reviewed immediate-predecessor full
// mirror of one target environment (DFF-003, DFF-004, DFF-005, DFF-006,
// RT-003, API-008, AUTH-003) in the R-A three-phase structure — see the file
// header for the phase A/B/C step order, the fail-closed recording discipline,
// and the G-2 abort-without-recording semantics.
//
// Pre-execution order: grant-independent validation → application resolution →
// target authorization (content.read, caller-named slug — anti-enumeration) →
// predecessor pre-resolution → the AUTH-003 copy-row authorization
// (authz.ActionEnvironmentCopy: source read + target read + target copy)
// BEFORE the idempotency primitive (a revocation denies a replay immediately
// and authorization failures are never recorded) → phase A cheap metadata
// read with the early stale-basis classification → phase B one-snapshot plan
// compute outside any lock → the API-008 request
// (HashBodyEnvelopeWithReceipt over the canonical copy-apply-v1 body WITH the
// exact receipt value — rulings R-M/R-S) → DoTx (phase C).
func (s *Service) ApplyPreviousCopy(ctx context.Context, actor Actor, cmd CopyApplyCommand) (CopyApplyResult, error) {
	if s.receipts == nil {
		return CopyApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	if s.outbox == nil {
		return CopyApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("outbox appender is not configured"))
	}
	if s.engineOn == nil {
		return CopyApplyResult{}, newError(500, CodeInternalError, fmt.Errorf("in-transaction authorization is not configured"))
	}
	if err := validateCopyApplyCommand(actor, cmd); err != nil {
		return CopyApplyResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return CopyApplyResult{}, err
	}
	// Target authorization runs BEFORE the predecessor pre-read
	// (anti-enumeration ordering, ADR-0054 decision 4).
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return CopyApplyResult{}, err
	}
	source, err := s.resolveCopyPredecessorPre(ctx, application, cmd.TargetEnvironmentSlug)
	if err != nil {
		return CopyApplyResult{}, err
	}
	// The AUTH-003 copy row, BEFORE the idempotency primitive: source read +
	// target read + target copy at whole-environment scope (application scope
	// includes all environments), as ONE compound engine decision.
	if err := s.authorizeEnvironmentCopy(ctx, actor, application.ID, source, cmd.TargetEnvironmentSlug); err != nil {
		return CopyApplyResult{}, err
	}

	applicationScope := "application:" + application.Slug
	payloadHash, err := idempotency.HashBodyEnvelopeWithReceipt(
		receipts.OperationApplyPreviousCopy,
		applicationScope,
		"POST",
		RouteCopyPreviousApply,
		map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug},
		nil,
		cmd.Body,
		cmd.ReceiptToken,
	)
	if err != nil {
		return CopyApplyResult{}, mapIdempotencyError(err)
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        receipts.OperationApplyPreviousCopy,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return CopyApplyResult{}, mapIdempotencyError(err)
	}

	resourceID := copyResourceID(cmd.ApplicationSlug, source, cmd.TargetEnvironmentSlug)
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}
	var captured CopyApplyOutcome

	// Phase A (R-A/R-Q, ruling G-1, recorded in ADR-0055): ONE short
	// read-only transaction reads only the review-basis metadata (three
	// indexed reads) and classifies a stale declared basis EARLY — before the
	// O(K×L) phase-B content reads are paid. A stale basis skips phase B
	// entirely; the phase-C handler re-verifies the declarations against its
	// own fresh in-tx state (still stale → recorded 409 receipt_stale; the
	// rare monotonic edge → the plan is computed inside the transaction).
	meta, err := s.readPreviewMetadata(ctx, application, diffCmd)
	if err != nil {
		return CopyApplyResult{}, err
	}
	basisStale := cmd.SourceContentRevision != meta.sourceContentRevision ||
		cmd.TargetContentRevision != meta.targetContentRevision ||
		cmd.StructureRevision != meta.structureRevision

	// Phase B (R-A): ONE read-only repeatable-read snapshot transaction — the
	// in-snapshot DFF-003 predecessor enforcement, the shared diff read set,
	// and the set-based per-namespace revisions — commits BEFORE the
	// computation; the diff, the change-set hash, the staged mirror
	// classification, and the receipt binding are computed OUTSIDE any
	// transaction, so no write lock is held during the O(K×L) work. Phase A/B
	// failures return FRESH (they run before the idempotency primitive — the
	// established P4-003 R-A pattern, recorded in ADR-0055).
	planCmd := CopyPlanCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}
	var plan *copyApplyPlan
	if !basisStale {
		computed, err := s.computeApplyPlanOutsideTx(ctx, application, diffCmd, planCmd)
		if err != nil {
			return CopyApplyResult{}, err
		}
		plan = &computed
	}

	// Test instrumentation (P4-006, recorded in ADR-0055 §15): fires after the
	// pre-execution authorization and the phase-A/B planning and before DoTx,
	// so a test can commit a revocation or reorder in that window
	// deterministically and prove the in-transaction revalidation (pins 3 and
	// 5) fails the apply closed.
	if s.copyApplyBeforeTxHook != nil {
		s.copyApplyBeforeTxHook(ctx)
	}

	handler := func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		// 1. The revision-row lock is the FIRST statement (the domain
		// mutator convention): every later read describes one coherent
		// state on both backends.
		if err := domain.LockApplicationRevisionRowTx(handlerCtx, tx, s.rebind, application.ID); err != nil {
			return copyApplyRecordedFailure(err, resourceID)
		}
		// 2. Pin 3: re-resolve the immediate predecessor IN-SNAPSHOT through
		// tx — the backstop that fails closed under a concurrent reorder even
		// if a receipt was wrongly minted.
		resolvedSource, err := s.resolveCopyPredecessorOn(handlerCtx, tx, application, planCmd)
		if err != nil {
			return copyApplyRecordedFailure(err, resourceID)
		}
		// 3. Pin 5: revalidate authorization INSIDE the tx through the
		// tx-bound, cache-less engine — the AUTH-003 copy row. A revocation
		// committed before this statement ABORTS WITHOUT RECORDING (ruling
		// G-2, recorded in ADR-0055): the registered replay contract forbids
		// recording 403 (recordableStatuses excludes it;
		// freshStructuredErrorOnlyCodes includes permission_denied), so the
		// handler aborts the execution — the domain transaction rolls back,
		// the running record is removed, and the 403 returns FRESH. A
		// same-key retry re-elects and re-executes instead of replaying a
		// recorded 403. Infrastructure errors (not denials) still propagate
		// to recovery — fail-closed.
		if err := s.authorizeOnTx(handlerCtx, tx, actor, authz.Request{
			Action:            authz.ActionEnvironmentCopy,
			ApplicationID:     application.ID,
			Environment:       cmd.TargetEnvironmentSlug,
			SourceEnvironment: resolvedSource,
		}); err != nil {
			var svcErr *Error
			if errors.As(err, &svcErr) && svcErr.Code == CodePermissionDenied {
				return idempotency.Outcome{}, idempotency.AbortWithoutRecord(err)
			}
			return idempotency.Outcome{}, err
		}
		// 4. The plan revalidation (R-A phase C). With a phase-B plan: every
		// bound revision is re-read through this write transaction
		// (set-based, O(namespaces) statements — NOT O(K×L)); a write that
		// committed between the phase-B snapshot and this transaction advanced
		// a monotonic counter and is detected here — a recorded 409 with ZERO
		// writes. All match → the pre-computed plan is valid by construction
		// (DOM-011 monotonic revisions guarantee identical content — the
		// serialization basis verified in ADR-0055). Without a plan (the
		// phase-A stale basis): re-verify the declarations against this
		// transaction's fresh state — still stale → the recorded 409
		// receipt_stale; the rare monotonic edge → compute the plan inside
		// this transaction and continue over it.
		activePlan := plan
		if activePlan == nil {
			freshMeta, err := s.readPreviewMetadataOn(handlerCtx, tx, application, diffCmd)
			if err != nil {
				return copyApplyRecordedFailure(err, resourceID)
			}
			stillStale := cmd.SourceContentRevision != freshMeta.sourceContentRevision ||
				cmd.TargetContentRevision != freshMeta.targetContentRevision ||
				cmd.StructureRevision != freshMeta.structureRevision
			if stillStale {
				return recordedCopyFailureOutcome(409, "receipt_stale", resourceID), nil
			}
			computed, err := s.computeApplyPlanOn(handlerCtx, tx, application, diffCmd, planCmd)
			if err != nil {
				return copyApplyRecordedFailure(err, resourceID)
			}
			activePlan = &computed
		} else {
			mismatch, err := s.revalidateBoundRevisions(handlerCtx, tx, application, diffCmd, activePlan.binding)
			if err != nil {
				return copyApplyRecordedFailure(err, resourceID)
			}
			if mismatch != "" {
				return recordedCopyFailureOutcome(409, "receipt_stale", resourceID), nil
			}
		}
		// 5. Verify the copy-apply body declarations against the plan's
		// vectors (proven current by step 4) BEFORE any write: a revision
		// mismatch is a recorded 409 receipt_stale, a change-set hash mismatch
		// a recorded 409 receipt_hash_mismatch (decision D-08). The hash is
		// the PRE-COMPUTED plan hash — no in-tx O(K×L) recompute: step 4
		// proved no content write occurred since the phase-B snapshot, and
		// DOM-011 monotonic revisions guarantee identical content, hence an
		// identical change-set hash by construction (recorded in ADR-0055).
		if cmd.SourceContentRevision != activePlan.diff.SourceVector.ContentRevision ||
			cmd.TargetContentRevision != activePlan.diff.TargetVector.ContentRevision ||
			cmd.StructureRevision != activePlan.diff.TargetVector.StructureRevision {
			return recordedCopyFailureOutcome(409, "receipt_stale", resourceID), nil
		}
		if cmd.ChangeSetHash != activePlan.diff.ChangeSetHash {
			return recordedCopyFailureOutcome(409, "receipt_hash_mismatch", resourceID), nil
		}
		// 6. Consume/validate the receipt through tx. The presented current
		// state is the PLAN binding — step 4 proved it equal to the live
		// state — so the primitive's comparison is receipt-binding vs live
		// state transitively. Rejections record WITHOUT consuming (the
		// receipts primitive evaluates every binding before marking); success
		// marks the receipt consumed inside tx, committing atomically with the
		// apply.
		record, err := s.receipts.Validate(handlerCtx, tx, cmd.ReceiptToken, validationFromBinding(activePlan.binding))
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
		// partial mirror, no orphan event, no consumed receipt); nothing is
		// recorded after the first content write.
		now := s.now()
		applyResult, err := s.storeOn(tx).ApplyMirrorTx(handlerCtx, tx, application.ID, cmd.TargetEnvironmentSlug, activePlan.mirror, now)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		// Test instrumentation: mid-apply failure injection (after the staged
		// writes, before the outbox append) — proves the rollback leaves no
		// partial mirror and no orphan event.
		if s.copyApplyAfterWritesHook != nil {
			if err := s.copyApplyAfterWritesHook(handlerCtx); err != nil {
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
		// pre-computed phase-B diff (proven current by the step-4
		// revalidation). On a NO-OP apply the addendum §3 rule is controlling
		// and more specific than the common-v1 state-count vocabulary: the one
		// environment-replaced event carries noop:true with ZERO change counts
		// — all seven counts, including the missingValues post-state count —
		// and unchanged revisions (continuation decision D-19, ADR-0055; the
		// earlier code-comment reading that kept missingValues truthful on a
		// no-op is superseded: it contradicted the addendum, the task brief's
		// "zero counts", and the proving test). The truthful post-state counts
		// remain on the preview/plan and on every actual-change apply.
		outcome := CopyApplyOutcome{
			Application:       application.Slug,
			SourceEnvironment: resolvedSource,
			TargetEnvironment: cmd.TargetEnvironmentSlug,
			Noop:              noop,
			ChangeCounts: ChangeCounts{
				CreatedKeys:    activePlan.diff.Result.CreatedKeys,
				ModifiedKeys:   activePlan.diff.Result.ModifiedKeys,
				DeletedKeys:    activePlan.diff.Result.DeletedKeys,
				CreatedValues:  activePlan.diff.Result.CreatedValues,
				ModifiedValues: activePlan.diff.Result.ModifiedValues,
				DeletedValues:  activePlan.diff.Result.DeletedValues,
				MissingValues:  activePlan.diff.Result.MissingValues,
			},
			TargetVector: canonical.RevisionVector{
				ContentRevision:     strconv.FormatInt(postTargetRevision, 10),
				StructureRevision:   activePlan.diff.TargetVector.StructureRevision,
				ExportStructureHash: activePlan.diff.TargetVector.ExportStructureHash,
			},
			ChangeSetHash:         activePlan.diff.ChangeSetHash,
			SourceContentRevision: activePlan.diff.SourceVector.ContentRevision,
			OutboxStream:          application.Slug,
		}
		if noop {
			// Addendum §3: a no-op apply carries zero change counts in the
			// outcome, the result summary, and the one noop event.
			outcome.ChangeCounts = ChangeCounts{}
		}
		// 8. EXACTLY ONE environment-replaced event in the same tx (RT-003,
		// DFF-006) — a no-op apply still emits exactly one with noop:true.
		payload, err := environmentReplacedPayload(outcome)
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
			Summary: buildCopyApplySummary(outcome),
		}, nil
	}

	// The handler is wrapped so any storage-sentinel error it returns is
	// abort-classified (D-42, the P4-007 follow-up ruling; the two apply flows
	// must agree): inside the DoTx callback every error return is a
	// KNOWN-rollback window (contract.WithTx rolls back on callback errors;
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
			return CopyApplyResult{}, abortErr.Cause
		}
		// O-1 (coordinator ruling, recorded in ADR-0055 §24): a request
		// cancellation returns FRESH — the primitive removed the running
		// record for a pre-commit cancellation (the key is not poisoned; a
		// same-key retry re-executes), and a pre-primitive cancellation
		// never created one. Never mapped to a 500 or recovery_required.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return CopyApplyResult{}, err
		}
		return CopyApplyResult{}, mapIdempotencyError(err)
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
		return CopyApplyResult{
			Status:   result.Status,
			Code:     result.Record.FailureCode,
			Summary:  result.Summary,
			Replayed: true,
			Record:   recordMeta,
		}, nil
	}
	if result.Status >= 400 {
		return CopyApplyResult{
			Status:  result.Status,
			Code:    result.Record.FailureCode,
			Summary: result.Summary,
			Record:  recordMeta,
		}, nil
	}
	return CopyApplyResult{
		Status:  result.Status,
		Summary: result.Summary,
		Result:  captured,
		Record:  recordMeta,
	}, nil
}

// copyApplyRecordedFailure converts one known rejection into a recorded
// failure outcome (nil error), or returns the error unchanged when it is not a
// classified rejection (infrastructure failures follow recovery instead of
// being recorded). It is used ONLY before the first content write; at or after
// the first write every error propagates so the transaction rolls back.
func copyApplyRecordedFailure(err error, resourceID string) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return recordedCopyFailureOutcome(svcErr.Status, svcErr.Code, resourceID), nil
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
