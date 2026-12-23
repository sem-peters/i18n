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

// This file integrates the P4-003 opaque preview-receipt primitive
// (internal/receipts) with the P4-001 directional diff (Service.DiffEnvironments
// in diff.go) and the shared API-008 idempotency primitive
// (internal/idempotency). It owns the receipt binding construction from one
// EnvironmentDiff, the idempotency-integrated preview issuance service method,
// the receipt-bound diff-review presentation reads, and the service-level
// receipt revalidation entry points. The HTTP wire rendering lives in
// internal/api/translationapi; the exact-replace apply endpoint that consumes
// these receipts is P4-007 scope.
//
// # Receipt binding from a diff (DFF-004, DOM-011)
//
// A diff preview receipt binds exactly the values DFF-004 requires:
//   - operation (EXACT binding, ADR-0053: previewDiff for a plain diff
//     review, or the APPLY operation the receipt authorizes —
//     applyPreviousCopy / applyExactReplace; preview request operationIds are
//     never bound),
//   - source and target environments (exact-replace receipts have no
//     source — ADR-0016),
//   - the complete namespace/locale scope,
//   - the relevant content revisions (source and target environment content
//     revisions plus every relevant namespace content revision),
//   - the application structure revision (DOM-011),
//   - the change-set hash (P4-001 computeChangeSetHash),
//   - for exact-replace receipts additionally the canonical desired-payload
//     SHA-256 (DFF-007).
//
// The receipt's validity is the fixed 15 minutes of internal/receipts; the
// API-008 record retention (400 days default) never extends it.
//
// # Preview flow structure (coordinator rulings R-A, R-C, R-Q — ADR-0053)
//
// PreviewDiff runs in three phases so the SQLite write lock (the adapter
// begins every transaction IMMEDIATE) is never held during the O(K×L) diff
// computation and the receipt insert plus the idempotency completed outcome
// commit atomically:
//
//  1. Phase A — a SHORT read-only transaction reads only the review-basis
//     metadata (structure revision, source/target content revisions) and
//     commits. The declared revision expectations (R-Q) are checked against
//     this metadata BEFORE any expensive content read; a stale declaration
//     routes to a handler that records the 409 without paying the content
//     reads.
//  2. Phase B — one read-only transaction reads the complete snapshot (the
//     diff rows plus ONE set-based per-namespace revision query) and commits;
//     the diff and change-set hash are computed OUTSIDE any transaction, so
//     no write lock is held during the computation (R-A).
//  3. Phase C — ONE short idempotency DoTx write transaction whose handler
//     (a) revalidates every bound revision through the transaction — a fresh
//     snapshot, so a write that committed between the phase-B read and this
//     transaction is detected (monotonic counters make equality revalidation
//     sound against ABA); a mismatch is a recorded 409 BEFORE the receipt is
//     inserted — (b) inserts the receipt through the same transaction
//     (receipts.Service.IssueTx), and (c) returns the outcome, so the
//     receipt and the idempotency completed outcome commit ATOMICALLY
//     (R-C, ADR-0011 section 4).
//
// Every routing decision phases A/B make only selects which handler is
// passed to DoTx; the caller-visible result always comes from DoTx, whose
// completed-record lookup precedes every stale check (ADR-0011 section 3
// step 4), so an own-commit retry replays the original outcome even when the
// state has since moved past the declared basis.
//
// # API-008 idempotency (ADR-0011, ADR-0053)
//
// Preview issuance is a state-changing operation (it writes a receipt_records
// row), so it runs through the shared idempotency primitive: the ULID key is
// scoped by subject+operation+application, the canonical payload hash covers
// the registered wire request verbatim (R-D), concurrent same-key callers
// single-flight (and cross-instance callers wait on the durable record per
// R-B), a completed same-key retry replays the original status and bounded
// result summary with receiptRedacted:true and NEVER a reusable raw token, a
// same-key/different-payload retry is 409, and an expired key is 410 without
// re-execution.
//
// # Receipt-bound review sessions (coordinator ruling R-F — ADR-0053)
//
// The preview issues ONE receipt bound to operation previewDiff. Subsequent
// paginated value/key page requests and the full export REQUIRE that receipt
// (X-I18N-Receipt header): they validate it read-only via receipts.Check
// (never consuming it), enforce the fixed 15-minute window (expired → 409
// receipt_expired), and paginate within the receipt's bound snapshot — the
// fresh one-snapshot diff must match every bound field or the check fails
// 409 receipt_stale. Pagination cursors bind the receipt identity (token
// hash) and expiry, so a cursor can never continue under a different
// receipt. The summary is part of the preview response itself.

// Canonical route templates of the registered preview endpoints (P4-003 fix
// round, ruling 1: the OpenAPI registry wins — these are the EXACT route
// templates api/openapi/v1/openapi.json registers for the preview
// operationIds, hashed into the ADR-0011 envelope target and mounted by the
// HTTP layer as ServeMux patterns).
const (
	// RouteDiffPreview is the registered route template of the directional
	// diff-preview endpoint (OpenAPI operationId previewDiff).
	RouteDiffPreview = "/v1/applications/{applicationSlug}/diffs:preview"
	// RouteCopyPreviousPreview is the registered route template of the
	// copy-preview endpoint (OpenAPI operationId previewPreviousCopy). The
	// environmentSlug path parameter is the copy TARGET.
	RouteCopyPreviousPreview = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:preview"
	// RouteDiffPreviewValues is the registered route template of the
	// receipt-bound review value-page endpoint (OpenAPI operationId
	// previewDiffValues, coordinator ruling R-F, recorded in ADR-0053):
	// subsequent paginated value pages of the review session the preview
	// receipt authorizes.
	RouteDiffPreviewValues = "/v1/applications/{applicationSlug}/diffs:preview/values"
	// RouteDiffPreviewKeys is the registered route template of the
	// receipt-bound review key-page endpoint (OpenAPI operationId
	// previewDiffKeys, R-F).
	RouteDiffPreviewKeys = "/v1/applications/{applicationSlug}/diffs:preview/keys"
	// RouteDiffPreviewExport is the registered route template of the
	// receipt-bound full diff export endpoint (OpenAPI operationId
	// previewDiffExport, R-F) — the full-export-with-receipt operation the
	// registry was missing.
	RouteDiffPreviewExport = "/v1/applications/{applicationSlug}/diffs:preview/export"
)

// Registered contentSchema values of the preview request bodies (R-D: the
// API-008 payload hash is computed over the registered wire request verbatim
// in canonical form — ADR-0009 canonical JSON under the registered
// contentSchema for application/json, per the x-api008-ordinary-json rule of
// api/openapi/v1/openapi.json).
const (
	// contentSchemaBase is the registered contentSchema base IRI.
	contentSchemaBase = "https://github.com/sempeters/i18n/api/openapi/v1/openapi.json#/components/schemas/"
	// contentSchemaDiffPreviewRequest is the registered contentSchema of the
	// diffs:preview request body.
	contentSchemaDiffPreviewRequest = contentSchemaBase + "DiffPreviewRequest"
	// contentSchemaCopyPreviewRequest is the registered contentSchema of the
	// copy-previous:preview request body.
	contentSchemaCopyPreviewRequest = contentSchemaBase + "CopyPreviewRequest"
)

// PreviewDiffCommand is one diff preview receipt request (P4-003, DFF-004,
// API-008): compute the directional diff over ONE snapshot and issue an
// opaque receipt binding the result, idempotently. The caller later presents
// the receipt to the receipt-bound review presentations (R-F) or to a copy or
// exact-replace apply, which revalidates every binding inside its transaction.
type PreviewDiffCommand struct {
	ApplicationSlug       string
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	// Operation is the receipt operation identity (EXACT binding, ADR-0053):
	// OperationPreviewDiff for a plain diff review, or the APPLY operation of
	// the flow the receipt will authorize (OperationApplyPreviousCopy,
	// OperationApplyExactReplace). A preview issuance binds the apply
	// operation it authorizes (ADR-0016 wording); preview request
	// operationIds are never bound and are rejected at issuance.
	Operation string
	// DesiredPayloadHash is the canonical desired-payload SHA-256 for
	// exact-replace preview receipts (DFF-007). It is RESERVED for the
	// P4-007 exact-replace preview flow: this source→target PreviewDiff
	// rejects OperationApplyExactReplace, and copy/diff receipts never
	// contain a desired-payload hash (ADR-0016), so any non-empty value
	// here is rejected upfront with 400 validation_failed (the registry-
	// valid code for issuance rejections).
	DesiredPayloadHash string
	// IdempotencyKey is the API-008 idempotency key of this preview
	// request: one canonical uppercase ULID, unique per
	// (subject, preview operationId, application). REQUIRED — preview
	// issuance routes through the idempotency primitive; a missing or
	// malformed key is 400 invalid_idempotency_key, never a silently
	// non-idempotent issuance.
	IdempotencyKey string
	// ExpectedSourceContentRevision, ExpectedTargetContentRevision, and
	// ExpectedStructureRevision are the client-declared review basis (the
	// revision fields of the registered DiffPreviewRequest schema, decimal
	// strings — registered-REQUIRED on the wire, coordinator ruling R-G;
	// optional at the service layer for direct callers). When present they
	// are compared against the review-basis metadata BEFORE the expensive
	// content reads (R-Q) and re-verified inside the first-execution handler
	// — after the idempotency primitive's completed-record lookup — so an
	// own-commit retry replays the original result instead of re-checking
	// (ADR-0011 section 3 step 4), while a fresh key presenting a stale
	// declared basis is a recorded 409 diff_snapshot_changed.
	ExpectedSourceContentRevision string
	ExpectedTargetContentRevision string
	ExpectedStructureRevision     string
	// NamespaceSlug is the registered optional namespace filter (R-H): when
	// non-empty the diff scope narrows to that one namespace (and the
	// receipt binds the narrowed scope).
	NamespaceSlug string
	// Order is the registered deterministic pagination direction (R-H):
	// "", "asc", or "desc". "" and "asc" are the ascending default; "desc"
	// reverses the deterministic pagination order.
	Order string
	// Limit and Cursor paginate the value-level details page of the preview
	// response (the registered limit/cursor query parameters). Limit 0
	// selects DefaultDiffPageSize; LimitSet records that the limit parameter
	// was explicitly present on the wire (an explicit limit=0 is hashed
	// verbatim into the payload hash, R-D). Cursor must be a values-kind diff
	// cursor of this exact query (validated grant-independently upfront, and
	// its snapshot fingerprint re-checked inside the handler).
	Limit    int
	LimitSet bool
	// LimitRaw is the EXACT wire spelling of the limit query parameter
	// (coordinator ruling m3, recorded in ADR-0053): the registered envelope
	// algorithm hashes target.query as exact string values, so wire-distinct
	// spellings (?limit=007 vs ?limit=7) must produce DIFFERENT payload
	// hashes — a same-key retry across spellings is a 409 payload mismatch,
	// never a silent replay (API-008). The HTTP layer populates it from the
	// raw query value; direct service callers leave it empty, in which case
	// the payload hash falls back to the canonical decimal spelling of Limit.
	LimitRaw string
	Cursor   string
	// ReceiptToken is the X-I18N-Receipt capability presented when Cursor
	// continues a review session (R-F): subsequent paginated page requests
	// REQUIRE the receipt that issued the cursor. It is validated read-only
	// (receipts.Check) before the idempotency primitive and bound into the
	// payload hash envelope; a cursor presented without it is rejected.
	ReceiptToken string
}

// PreviewDiffResult is the service's answer to one PreviewDiffCommand. On a
// committed FIRST execution it carries the complete one-snapshot diff, the
// issued opaque receipt (the raw token returned exactly once), the first
// value-details page, and the bounded result summary. On a REPLAY it carries
// ONLY the original status, the byte-identical bounded summary, and the
// replay/redaction metadata — never the raw receipt token and never a
// re-computed diff (API-008 replays the original result, never a
// re-execution; ADR-0016 returns the raw token exactly once).
type PreviewDiffResult struct {
	// Operation is the registered preview operationId that scoped this
	// request's idempotency key (previewDiff or previewPreviousCopy) — the
	// operation the idempotent-replay envelope names.
	Operation string
	// Diff is the one-snapshot diff the receipt binds. Zero on replay and
	// on recorded failures.
	Diff EnvironmentDiff
	// Receipt is the issued receipt. Zero on replay (ReceiptRedacted) and
	// on recorded failures — the raw token is NEVER replayed.
	Receipt receipts.IssuedReceipt
	// Details is the first page of value-level delta details under the
	// issued snapshot; NextCursor continues the pagination on the same
	// snapshot under the same receipt (R-F). Zero on replay.
	Details    []domain.DiffValueDetail
	NextCursor string
	// Status is the original HTTP status of the outcome (200 on success).
	Status int
	// Code is the stable machine-readable failure code of a RECORDED
	// failure outcome (empty on success).
	Code string
	// Summary is the bounded non-secret canonical result summary,
	// byte-identical on replay.
	Summary []byte
	// Replayed reports a completed-record replay (no re-execution).
	Replayed bool
	// ReceiptRedacted reports that the operation produces a one-time
	// receipt and this answer omits the raw token (always true on replay;
	// the stored summary carries receiptRedacted:true).
	ReceiptRedacted bool
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require, populated on both first execution and
	// replay.
	Record MutationRecordMeta
}

// Err returns a non-nil *Error when the result is a recorded failure outcome
// (Status >= 400) and nil for a success, mirroring MutationResult.Err so
// callers can handle the recorded-rejection channel uniformly with the
// error-returning channels.
func (r PreviewDiffResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("preview recorded a failure outcome (status %d)", r.Status))
}

// receiptBindingFromDiff constructs the receipt Binding for one
// EnvironmentDiff. The binding carries the ordered pair identity, the shared
// structure dimensions, both sides' revision vectors, and the change-set
// hash — exactly the DFF-004 binding set. Namespace content revisions are
// read by the caller inside the same snapshot transaction and supplied via
// namespaceRevisions.
func receiptBindingFromDiff(diff EnvironmentDiff, operation, desiredPayloadHash string, namespaceRevisions map[string]string) receipts.Binding {
	counts := receipts.ChangeCounts{
		CreatedKeys:    diff.Result.CreatedKeys,
		ModifiedKeys:   diff.Result.ModifiedKeys,
		DeletedKeys:    diff.Result.DeletedKeys,
		CreatedValues:  diff.Result.CreatedValues,
		ModifiedValues: diff.Result.ModifiedValues,
		DeletedValues:  diff.Result.DeletedValues,
		MissingValues:  diff.Result.MissingValues,
	}
	binding := receipts.Binding{
		Operation:                 operation,
		ApplicationSlug:           diff.Application,
		TargetEnvironment:         diff.TargetEnvironment,
		ScopeNamespaces:           append([]string(nil), diff.Namespaces...),
		ScopeLocales:              append([]string(nil), diff.Locales...),
		TargetContentRevision:     diff.TargetVector.ContentRevision,
		NamespaceContentRevisions: namespaceRevisions,
		StructureRevision:         diff.TargetVector.StructureRevision,
		DesiredPayloadHash:        desiredPayloadHash,
		ChangeSetHash:             diff.ChangeSetHash,
		ChangeCounts:              counts,
	}
	// Exact-replace receipts (bound operation applyExactReplace — the apply
	// operation the preview authorizes, ADR-0016 wording) have NO source;
	// copy/diff receipts bind the source environment and its content
	// revision.
	if operation != receipts.OperationApplyExactReplace {
		binding.SourceEnvironment = diff.SourceEnvironment
		binding.SourceContentRevision = diff.SourceVector.ContentRevision
	}
	return binding
}

// validationFromBinding converts a receipt Binding into the matching
// receipts.Validation current-state presentation (same field set) — used by
// the receipt-bound review reads (R-F) to present the fresh one-snapshot
// state to receipts.Check.
func validationFromBinding(binding receipts.Binding) receipts.Validation {
	return receipts.Validation{
		Operation:                 binding.Operation,
		ApplicationSlug:           binding.ApplicationSlug,
		TargetEnvironment:         binding.TargetEnvironment,
		SourceEnvironment:         binding.SourceEnvironment,
		ScopeNamespaces:           append([]string(nil), binding.ScopeNamespaces...),
		ScopeLocales:              append([]string(nil), binding.ScopeLocales...),
		TargetContentRevision:     binding.TargetContentRevision,
		SourceContentRevision:     binding.SourceContentRevision,
		NamespaceContentRevisions: binding.NamespaceContentRevisions,
		StructureRevision:         binding.StructureRevision,
		DesiredPayloadHash:        binding.DesiredPayloadHash,
		ChangeSetHash:             binding.ChangeSetHash,
		ChangeCounts:              binding.ChangeCounts,
	}
}

// namespaceContentRevisionsOn reads the per-namespace content revisions of
// one environment inside the caller's transaction with ONE set-based query
// (the former per-namespace domain.NamespaceContentRevisionOn loop cost one
// round trip per namespace and ran in a SECOND transaction after the diff
// read, tearing the binding under concurrent writes).
//
// It honors domain.NamespaceContentRevisionOn's same-handle skip-check
// contract: the caller MUST have proven application, environment, and
// namespace existence on the SAME handle earlier in the same transaction
// (readDiffSnapshotOn does exactly that, in sentinel order, before this
// query runs), and a scope whose content has never changed has no revision
// row and reads as revision 0 — rows are created lazily on the first actual
// change, never as shell rows. The result map covers exactly the requested
// namespace set (empty when the scope is empty).
//
// Driver/connection failures (query, scan, rows iteration) are marked with
// the domain.ErrStorageUnavailable sentinel — the same marking the domain
// stores apply via domain storageError/markStorage — so classifyDomainError
// surfaces 503 and the HTTP layer's sentinel-first mapping answers 503
// database_unavailable (docs/contract/error-codes-v1.json) instead of a
// misclassified 500 internal_error. Input-validation failures (invalid
// slugs) are NOT storage failures and stay unmarked.
func (s *Service) namespaceContentRevisionsOn(ctx context.Context, tx domain.DBTX, applicationID, environmentSlug string, namespaceSlugs []string) (map[string]string, error) {
	revisions := make(map[string]string, len(namespaceSlugs))
	for _, namespace := range namespaceSlugs {
		if err := domain.ValidateSlug(namespace); err != nil {
			return nil, fmt.Errorf("namespace content revision namespace: %w", err)
		}
		revisions[namespace] = "0"
	}
	if err := domain.ValidateSlug(environmentSlug); err != nil {
		return nil, fmt.Errorf("namespace content revision environment: %w", err)
	}
	if len(namespaceSlugs) == 0 {
		return revisions, nil
	}
	// One set-based query over the (application, environment) prefix — the
	// table is keyed by (application_id, environment_slug, namespace_slug),
	// so this scan touches exactly the application's revision rows for the
	// environment regardless of the namespace count.
	rows, err := tx.QueryContext(ctx, s.rebind.Rebind(
		"SELECT namespace_slug, content_revision FROM translation_namespace_revisions WHERE application_id = ? AND environment_slug = ?"),
		applicationID, environmentSlug)
	if err != nil {
		return nil, markStorageFailure("namespace content revisions "+environmentSlug, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var namespace string
		var revision int64
		if err := rows.Scan(&namespace, &revision); err != nil {
			return nil, markStorageFailure("namespace content revisions "+environmentSlug, err)
		}
		if _, ok := revisions[namespace]; ok {
			revisions[namespace] = strconv.FormatInt(revision, 10)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, markStorageFailure("namespace content revisions "+environmentSlug, err)
	}
	return revisions, nil
}

// markStorageFailure wraps a driver/connection failure from this package's
// one raw query with the domain.ErrStorageUnavailable sentinel (P4-004 fix
// round ruling F-3): the domain stores mark their driver errors the same way
// (domain storageError/markStorage), so every storage failure in the service
// classifies 503 and maps to the registered 503 database_unavailable on the
// wire. The inner error is wrapped with %w so errors.Is/As root-cause
// mapping still works.
func markStorageFailure(op string, err error) error {
	return fmt.Errorf("%w: %s: %w", domain.ErrStorageUnavailable, op, err)
}

// validatePreviewDiffCommand runs the grant-independent input validation of
// one preview request (the same validate-before-authorize order
// DiffEnvironments applies, ADR-0030 round-1 F1): actor shape, both
// environment slugs, the DFF-001 distinctness rule, the operation gate, the
// desired-payload rule, the namespace filter shape, the order value, the page
// limit, the cursor shape plus query binding, and the receipt rule for cursor
// continuations (R-F). It returns the normalized receipt-binding operation.
//
// The operation gate is a service-flow rule (400 invalid_argument, mapped to
// the wire's validation_failed): empty or OperationPreviewDiff issue a
// diff-review receipt — the ONLY operation this flow may bind into a NEW
// receipt, on EVERY path (P4-006 coordinator pin 2, recorded in ADR-0055).
// OperationApplyPreviousCopy is rejected UNCONDITIONALLY — cursor presence no
// longer matters: the P4-004 fix round F-2(c) guard keyed on first-page
// (cursor-absent) requests only, which left the stale-basis path
// (PreviewDiff → previewStaleBasisHandler → previewIssueHandler → IssueTx)
// able to mint an operation-bound receipt without the check. Pin 2 keys the
// guard on the OPERATION BEING ISSUED on every issuance path: the command gate
// below rejects the operation upfront, and previewIssueHandler re-asserts it
// at the single IssueTx choke point (defense in depth), so no path can mint a
// non-previewDiff receipt. Copy-preview issuance composes PlanPreviousCopy —
// which enforces the DFF-003 immediate-predecessor rule in-snapshot — and
// issues from the plan's binding through the dedicated copy-preview flow
// (P4-006), never through this flow; copy-review cursor continuations run on
// the copy-preview route family for the same reason.
// OperationApplyExactReplace is rejected because a correct exact-replace
// preview diffs the canonical desired payload against the target (no source
// environment), which is P4-007 scope, not this source→target diff; preview
// request operationIds and unknown operations are rejected (the bindable set
// is closed). The desired-payload rule is a receipt-binding rule and uses the
// registry-valid 400 validation_failed code directly (issuance rejections use
// registry-valid codes).
func validatePreviewDiffCommand(actor Actor, cmd PreviewDiffCommand) (string, error) {
	if err := validateDiffCommand(actor, DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		NamespaceSlug:         cmd.NamespaceSlug,
		Order:                 cmd.Order,
	}); err != nil {
		return "", err
	}
	if cmd.NamespaceSlug != "" {
		if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
			return "", newError(400, CodeInvalidArgument, fmt.Errorf("namespace filter: %w", err))
		}
	}
	switch cmd.Order {
	case "", "asc", "desc":
	default:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf("order %q: want \"asc\" or \"desc\"", cmd.Order))
	}
	operation := cmd.Operation
	switch operation {
	case "":
		operation = receipts.OperationPreviewDiff
	case receipts.OperationPreviewDiff:
		// The only operation this flow may bind into a NEW receipt.
	case receipts.OperationApplyPreviousCopy:
		// P4-006 coordinator pin 2 (recorded in ADR-0055), closing the
		// P4-004 fix round F-2(c) residual gap (ADR-0054): the guard keys
		// on the OPERATION BEING ISSUED, not cursor presence, so the
		// stale-basis path can no longer mint an operation-bound receipt
		// without the check. This flow must not mint a NEW receipt bound
		// to any operation other than previewDiff on ANY path —
		// first-page, stale-basis, or continuation. Copy previews compose
		// PlanPreviousCopy — which enforces the DFF-003
		// immediate-predecessor rule in-snapshot over the unfiltered full
		// mirror — and issue from the plan's binding through the dedicated
		// copy-preview flow (P4-006); copy-review cursor continuations run
		// on that route family too. previewIssueHandler re-asserts the same
		// rule at the single IssueTx choke point (defense in depth).
		// Registry-valid issuance-rejection code (the same convention as
		// the desired-payload-hash rejection below): 400 validation_failed.
		return "", newError(400, "validation_failed", fmt.Errorf(
			"operation %q: new receipts issued through this flow bind only %q on every path; copy previews compose PlanPreviousCopy and issue from the plan binding through the copy-preview flow (P4-006)",
			cmd.Operation, receipts.OperationPreviewDiff))
	case receipts.OperationApplyExactReplace:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf(
			"operation %q: an exact-replace preview diffs the canonical desired payload against the target (no source environment); that flow is P4-007 scope, not this source→target diff preview",
			cmd.Operation))
	case receipts.OperationPreviewPreviousCopy, receipts.OperationPreviewExactReplace:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf(
			"operation %q is a preview request operationId (the API-008 scope of the preview request), never a receipt binding; a preview issuance binds the apply operation it authorizes",
			cmd.Operation))
	default:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf("unknown receipt operation %q", cmd.Operation))
	}
	if cmd.DesiredPayloadHash != "" {
		// Registry-valid issuance-rejection code: copy/diff receipts never
		// contain a desired-payload hash (ADR-0016), and this source→target
		// preview never authorizes an exact-replace flow.
		return "", newError(400, "validation_failed", fmt.Errorf(
			"desired-payload hash: copy/diff receipts never contain a desired-payload hash; the exact-replace preview that binds one is P4-007 scope"))
	}
	if _, err := validateDiffPageLimit(cmd.Limit); err != nil {
		return "", err
	}
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		NamespaceSlug:         cmd.NamespaceSlug,
		Order:                 cmd.Order,
	}
	if cmd.Cursor != "" {
		if err := ValidateDiffCursor(cmd.Cursor, DiffKindValues, diffCmd, cmd.ReceiptToken); err != nil {
			return "", err
		}
		// R-F: a cursor continues the review session the preview receipt
		// authorized, so the receipt capability is REQUIRED and must carry
		// the opaque token grammar (receipts.Check re-validates it).
		if cmd.ReceiptToken == "" {
			return "", newError(400, "validation_failed", fmt.Errorf(
				"cursor continuation requires the X-I18N-Receipt capability of the review session"))
		}
		if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
			return "", newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
		}
	} else if cmd.ReceiptToken != "" {
		return "", newError(400, "validation_failed", fmt.Errorf(
			"X-I18N-Receipt is only accepted together with a pagination cursor on the preview route; first pages need no receipt"))
	}
	for name, revision := range map[string]string{
		"sourceContentRevision": cmd.ExpectedSourceContentRevision,
		"targetContentRevision": cmd.ExpectedTargetContentRevision,
		"structureRevision":     cmd.ExpectedStructureRevision,
	} {
		if revision != "" {
			if _, err := strconv.ParseUint(revision, 10, 64); err != nil {
				return "", newError(400, CodeInvalidArgument, fmt.Errorf("%s: want an unsigned decimal revision string: %w", name, err))
			}
		}
	}
	return operation, nil
}

// previewRequestIdentity resolves the API-008 identity of one preview
// request: the registered preview operationId that scopes the idempotency
// key, the registered route template hashed into the envelope target, the
// path parameters, and the registered contentSchema of the request body. A
// diff review scopes under previewDiff (the diffs:preview route); a copy
// preview scopes under previewPreviousCopy (the copy-previous:preview route,
// whose environmentSlug path parameter is the copy target) — the EXACT
// registered operationIds, route templates, and content schemas (R-D).
func previewRequestIdentity(cmd PreviewDiffCommand, operation string) (previewOperation, route, contentSchema string, path map[string]string) {
	path = map[string]string{"applicationSlug": cmd.ApplicationSlug}
	if operation == receipts.OperationApplyPreviousCopy {
		return receipts.OperationPreviewPreviousCopy, RouteCopyPreviousPreview, contentSchemaCopyPreviewRequest,
			map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug}
	}
	return receipts.OperationPreviewDiff, RouteDiffPreview, contentSchemaDiffPreviewRequest, path
}

// previewPayloadHash builds the canonical API-008 payload hash of one preview
// request (coordinator ruling R-D, recorded in ADR-0053): the ADR-0011
// envelope over the registered preview operationId, the application scope,
// the registered route template with its path parameters and the pagination
// query values, and the registered wire request body VERBATIM in canonical
// form — ADR-0009 canonical JSON under the registered contentSchema for
// application/json (the x-api008-ordinary-json rule: strict-parse,
// schema-validate, then CJSONv1 of the parsed validated value).
//
// The body document uses the REGISTERED field names verbatim
// (sourceEnvironmentSlug, targetEnvironmentSlug, sourceContentRevision,
// targetContentRevision, structureRevision, namespaceSlug) — no invented
// fields (the former "operation"), no renamed fields (the former
// "expected*"), and no dropped accepted fields: the query map carries order
// and an explicitly present limit (including limit=0) exactly as sent, and a
// presented receipt is hashed into the envelope under "receipt" (ADR-0016).
// Independent clients reproduce the hash from the public request plus the
// registered algorithm. The hash is a pure function of the command, so an
// ordinary retry computes the identical hash and replays while a changed
// request is a 409 payload mismatch.
func previewPayloadHash(cmd PreviewDiffCommand, previewOperation, route, contentSchema string, path map[string]string, applicationScope string) (string, error) {
	body := canonical.Object{
		"sourceEnvironmentSlug": cmd.SourceEnvironmentSlug,
		"targetEnvironmentSlug": cmd.TargetEnvironmentSlug,
	}
	// The registered revision fields carry their registered names verbatim.
	// At the service layer they are optional (direct callers); the wire
	// contract requires them (R-G), so wire requests always hash them.
	if cmd.ExpectedSourceContentRevision != "" {
		body["sourceContentRevision"] = cmd.ExpectedSourceContentRevision
	}
	if cmd.ExpectedTargetContentRevision != "" {
		body["targetContentRevision"] = cmd.ExpectedTargetContentRevision
	}
	if cmd.ExpectedStructureRevision != "" {
		body["structureRevision"] = cmd.ExpectedStructureRevision
	}
	if cmd.NamespaceSlug != "" {
		body["namespaceSlug"] = cmd.NamespaceSlug
	}
	raw, err := canonical.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("canonical preview request body: %w", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return "", err
	}
	// R-D: no dropped accepted fields — order and the limit are hashed
	// exactly as sent: an explicitly present limit (including an explicit
	// limit=0, LimitSet) and any non-zero service-level limit. Ruling m3:
	// the limit is hashed as the EXACT wire string (LimitRaw) whenever the
	// HTTP layer captured it, so wire-distinct spellings (?limit=007 vs
	// ?limit=7) produce different payload hashes; direct service callers
	// (LimitRaw empty) fall back to the canonical decimal spelling.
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
		Operation:        previewOperation,
		ApplicationScope: applicationScope,
		Target: idempotency.Target{
			Method: "POST",
			Route:  route,
			Path:   path,
			Query:  query,
		},
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeOrdinaryJSON,
			ContentSchema: contentSchema,
			SchemaVersion: 1,
			PayloadSHA256: payloadSHA256,
		},
		Receipt: cmd.ReceiptToken,
	})
}

// formatSummaryTimestamp renders a timestamp for a stored result summary:
// millisecond-precision UTC, the common-v1 timestamp form the
// idempotent-replay-v1 schema requires for receiptExpiresAt.
func formatSummaryTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// buildPreviewSummary renders the bounded non-secret canonical result summary
// of one successful preview issuance. The field set is the closed
// idempotent-replay-v1 summary set: resourceType, resourceId, state,
// changeCounts (when any count is non-zero), changeSetHash, receiptRedacted
// (always true — the operation produces a one-time receipt), and
// receiptExpiresAt. Translation value content and the raw receipt token are
// never part of the summary.
func buildPreviewSummary(diff EnvironmentDiff, issued receipts.IssuedReceipt) []byte {
	document := canonical.Object{
		"resourceType":     "diff",
		"resourceId":       boundResourceID("diff", diff.Application+"/"+diff.SourceEnvironment+"/"+diff.TargetEnvironment),
		"state":            "previewed",
		"changeSetHash":    diff.ChangeSetHash,
		"receiptRedacted":  true,
		"receiptExpiresAt": formatSummaryTimestamp(issued.Record.ExpiresAt),
	}
	result := diff.Result
	if result.CreatedKeys != 0 || result.ModifiedKeys != 0 || result.DeletedKeys != 0 ||
		result.CreatedValues != 0 || result.ModifiedValues != 0 || result.DeletedValues != 0 ||
		result.MissingValues != 0 {
		document["changeCounts"] = canonical.Object{
			"createdKeys":    result.CreatedKeys,
			"modifiedKeys":   result.ModifiedKeys,
			"deletedKeys":    result.DeletedKeys,
			"createdValues":  result.CreatedValues,
			"modifiedValues": result.ModifiedValues,
			"deletedValues":  result.DeletedValues,
			"missingValues":  result.MissingValues,
		}
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		// The document is a fixed flat structure of strings and counts, so a
		// marshal failure is a programmer error; fall back to a hardcoded
		// minimal VALID canonical summary rather than ignoring a second error.
		return []byte(`{"receiptRedacted":true,"resourceType":"diff","state":"summary_error"}`)
	}
	return raw
}

// previewIssuance is what one first-time preview execution produces inside
// the idempotency handler: the captured domain answer. (R-T: the former
// outcome field was assigned and never read — removed.)
type previewIssuance struct {
	diff   EnvironmentDiff
	issued receipts.IssuedReceipt
}

// previewMetadata is the cheap review-basis metadata of phase A (R-Q): the
// revisions the declared expectations are checked against BEFORE any
// expensive content read.
type previewMetadata struct {
	structureRevision     string
	sourceContentRevision string
	targetContentRevision string
}

// readPreviewMetadataOn reads the phase-A review-basis metadata on a
// caller-supplied handle (a short read-only transaction in phase A, or the
// DoTx write transaction inside a handler): the structure revision plus both
// environments' content revisions — three indexed reads. Environment
// existence is proven here (a missing environment classifies exactly like
// the full read).
func (s *Service) readPreviewMetadataOn(ctx context.Context, tx domain.DBTX, application domain.Application, cmd DiffCommand) (previewMetadata, error) {
	var meta previewMetadata
	applications := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...)
	revisions, err := applications.Revisions(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return previewMetadata{}, newError(status, code, err)
	}
	meta.structureRevision = strconv.FormatInt(revisions.StructureRevision, 10)
	sourceRevision, err := domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.SourceEnvironmentSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return previewMetadata{}, newError(status, code, err)
	}
	meta.sourceContentRevision = strconv.FormatInt(sourceRevision, 10)
	targetRevision, err := domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.TargetEnvironmentSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return previewMetadata{}, newError(status, code, err)
	}
	meta.targetContentRevision = strconv.FormatInt(targetRevision, 10)
	return meta, nil
}

// readPreviewMetadata runs phase A: one SHORT read-only transaction reading
// only the review-basis metadata, then commit (R-Q).
func (s *Service) readPreviewMetadata(ctx context.Context, application domain.Application, cmd DiffCommand) (previewMetadata, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return previewMetadata{}, err
	}
	defer func() { _ = tx.Rollback() }()
	meta, err := s.readPreviewMetadataOn(ctx, tx, application, cmd)
	if err != nil {
		return previewMetadata{}, err
	}
	if err := tx.Commit(); err != nil {
		return previewMetadata{}, newError(500, CodeInternalError, fmt.Errorf("commit preview metadata: %w", err))
	}
	return meta, nil
}

// declaredBasisMismatchMeta returns the name of the first declared revision
// expectation that no longer matches the phase-A metadata, or "" when every
// present expectation matches (or none was declared).
func declaredBasisMismatchMeta(cmd PreviewDiffCommand, meta previewMetadata) string {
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

// previewSnapshot is the phase-B product: the complete one-snapshot read plus
// the computed diff, with the read transaction already committed so the
// computation runs outside any write lock (R-A).
type previewSnapshot struct {
	diff               EnvironmentDiff
	namespaceRevisions map[string]string
}

// readPreviewSnapshot runs phase B: ONE read-only transaction reads the
// complete snapshot — the diff read set plus ONE set-based per-namespace
// revision query on the same handle — and commits; the diff and change-set
// hash are then computed OUTSIDE any transaction (R-A: no write lock is held
// during the O(K×L) computation). The optional afterRead hook is test
// instrumentation (coordinator ruling R-K(2), recorded in ADR-0053): it fires
// after the read transaction commits and before the computation, so a test
// can commit a concurrent write inside that window deterministically.
func (s *Service) readPreviewSnapshot(ctx context.Context, application domain.Application, cmd DiffCommand, afterRead func(ctx context.Context)) (previewSnapshot, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return previewSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	read, err := s.readDiffSnapshotOn(ctx, tx, application, cmd)
	if err != nil {
		return previewSnapshot{}, err
	}
	// The per-namespace content revisions join the SAME snapshot: one
	// set-based query on the same transaction, after readDiffSnapshotOn has
	// proven application, environment, and namespace existence on this
	// handle (the NamespaceContentRevisionOn skip-check contract).
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, cmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return previewSnapshot{}, err
		}
		return previewSnapshot{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return previewSnapshot{}, newError(500, CodeInternalError, fmt.Errorf("commit preview snapshot: %w", err))
	}
	if afterRead != nil {
		afterRead(ctx)
	}
	// Pure computation after the commit: no transaction — therefore no write
	// lock — is held during the diff computation and the change-set hash
	// (R-A). R-O: the computation honors context cancellation.
	diff, err := computeDiffFromSnapshot(ctx, application, cmd, read)
	if err != nil {
		return previewSnapshot{}, err
	}
	return previewSnapshot{diff: diff, namespaceRevisions: namespaceRevisions}, nil
}

// previewRecordedFailure converts one known service rejection into a recorded
// failure outcome (nil error), or returns the error unchanged when it is not
// a classified *Error (infrastructure failures follow recovery instead of
// being recorded). Ruling m12: it builds the summary on the SAME real
// resourceID as recordedFailureOutcome, so both recorded-failure builders
// produce byte-identical summaries for the same logical failure and replays
// are consistent (API-008).
func previewRecordedFailure(err error, resourceID string) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return idempotency.Outcome{
			Status:  svcErr.Status,
			Summary: buildSummary("diff", resourceID, svcErr.Code, nil),
			Failure: &idempotency.Failure{Code: svcErr.Code},
		}, nil
	}
	return idempotency.Outcome{}, err
}

// recordedFailureOutcome builds the recorded failure outcome for one
// classified rejection of the preview flow.
func recordedFailureOutcome(status int, code, resourceID string) idempotency.Outcome {
	return idempotency.Outcome{
		Status:  status,
		Summary: buildSummary("diff", resourceID, code, nil),
		Failure: &idempotency.Failure{Code: code},
	}
}

// previewResourceID renders the bounded resource identity of one preview
// request for recorded summaries.
func previewResourceID(cmd PreviewDiffCommand) string {
	return boundResourceID("diff", cmd.ApplicationSlug+"/"+cmd.SourceEnvironmentSlug+"/"+cmd.TargetEnvironmentSlug)
}

// revalidateBoundRevisions re-reads every revision the receipt binding binds
// through the DoTx write transaction — a FRESH snapshot, so a write that
// committed between the phase-B snapshot read and this transaction is
// detected (R-A: monotonic counters make equality revalidation sound against
// ABA). It returns the name of the first mismatched bound revision, or ""
// when every bound revision still matches.
func (s *Service) revalidateBoundRevisions(ctx context.Context, tx *sql.Tx, application domain.Application, cmd DiffCommand, binding receipts.Binding) (string, error) {
	meta, err := s.readPreviewMetadataOn(ctx, tx, application, cmd)
	if err != nil {
		return "", err
	}
	if meta.structureRevision != binding.StructureRevision {
		return "structureRevision", nil
	}
	if meta.sourceContentRevision != binding.SourceContentRevision {
		return "sourceContentRevision", nil
	}
	if meta.targetContentRevision != binding.TargetContentRevision {
		return "targetContentRevision", nil
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, cmd.TargetEnvironmentSlug, binding.ScopeNamespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return "", err
		}
		return "", newError(status, code, err)
	}
	for namespace, bound := range binding.NamespaceContentRevisions {
		if namespaceRevisions[namespace] != bound {
			return "namespaceContentRevision:" + namespace, nil
		}
	}
	return "", nil
}

// PreviewDiff computes the directional source → target diff of two distinct
// environments of one application over ONE snapshot and issues an opaque
// preview receipt binding the result (P4-003, DFF-004, API-008), structured
// per coordinator rulings R-A/R-C/R-Q (see the file header).
//
// Processing order: grant-independent validation (validatePreviewDiffCommand)
// → application resolution → authorization (content.read at WHOLE-ENVIRONMENT
// scope on BOTH sides, fail-closed — a denied preview writes no receipt row
// and is never recorded) → phase A metadata read with the R-Q early
// declared-basis check → phase B one-snapshot read with the computation
// outside any write lock → the API-008 idempotent execution (ONE short DoTx
// write transaction that revalidates every bound revision, inserts the
// receipt through the same transaction, and records the completed outcome
// atomically). The primitive validates the ULID key, checks expiry (410)
// before lookup, single-flights concurrent same-key callers, replays the
// original status and bounded summary for a completed record BEFORE any
// stale check, and returns 409 on a payload-hash mismatch.
//
// The command operation selects the receipt's EXACT bound operation
// (ADR-0053), subject to the P4-006 coordinator pin 2 issuance guard
// (recorded in ADR-0055, closing the ADR-0054 residual gap): empty or
// OperationPreviewDiff issues a diff-review receipt — the only operation this
// flow may bind into a NEW receipt, on EVERY path (first-page, stale-basis,
// continuation); any other operation is rejected 400 validation_failed at the
// command gate and re-asserted at the previewIssueHandler IssueTx choke point.
// Copy previews compose PlanPreviousCopy and issue from the plan's binding
// through the dedicated copy-preview flow (P4-006), never through this flow.
// OperationApplyExactReplace is rejected (P4-007 scope); preview request
// operationIds and unknown operations are rejected.
func (s *Service) PreviewDiff(ctx context.Context, actor Actor, cmd PreviewDiffCommand) (PreviewDiffResult, error) {
	if s.receipts == nil {
		return PreviewDiffResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	operation, err := validatePreviewDiffCommand(actor, cmd)
	if err != nil {
		return PreviewDiffResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return PreviewDiffResult{}, err
	}
	// Authorization runs BEFORE the idempotency primitive (the runMutation
	// pattern): a revocation denies a replay immediately and authorization
	// failures are never recorded.
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.SourceEnvironmentSlug, ""); err != nil {
		return PreviewDiffResult{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return PreviewDiffResult{}, err
	}

	applicationScope := "application:" + application.Slug
	previewOperation, route, contentSchema, path := previewRequestIdentity(cmd, operation)
	payloadHash, err := previewPayloadHash(cmd, previewOperation, route, contentSchema, path, applicationScope)
	if err != nil {
		// The envelope is built from server-defined operation / route
		// constants and already-validated command values, so a failure here
		// is a server-side contract-construction bug, not client input.
		return PreviewDiffResult{}, newError(500, CodeInternalError, fmt.Errorf("build preview payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        previewOperation,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return PreviewDiffResult{}, mapIdempotencyError(err)
	}

	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		NamespaceSlug:         cmd.NamespaceSlug,
		Order:                 cmd.Order,
	}
	resourceID := previewResourceID(cmd)

	// Phases A/B below only SELECT the handler passed to DoTx — the
	// caller-visible result always comes from DoTx, whose completed-record
	// lookup precedes every stale check (ADR-0011 section 3 step 4), so an
	// own-commit retry replays the original outcome even when the state has
	// since moved past the declared basis.
	var handler idempotency.TxHandler
	var captured previewIssuance

	meta, metaErr := s.readPreviewMetadata(ctx, application, diffCmd)

	switch {
	case metaErr != nil:
		// A classified rejection (for example a missing environment) is
		// recorded so a retry replays it; an infrastructure failure returns
		// directly — no idempotency record exists yet, so there is nothing
		// to recover.
		outcome, rerr := previewRecordedFailure(metaErr, resourceID)
		if rerr != nil {
			return PreviewDiffResult{}, metaErr
		}
		handler = fixedOutcomeHandler(outcome)
	case declaredBasisMismatchMeta(cmd, meta) != "":
		// R-Q: the declared basis is stale against the cheap metadata —
		// record the 409 WITHOUT paying the content reads. The handler
		// re-verifies against its own fresh snapshot first (revisions are
		// monotonic, so a basis that mismatched can only match again when
		// the declaration named a future revision; in that rare case the
		// handler falls through to the full flow).
		handler = s.previewStaleBasisHandler(application, cmd, diffCmd, operation, resourceID, &captured)
	default:
		// Phase B (R-A): the one-snapshot read commits, then the diff and
		// change-set hash are computed OUTSIDE any write lock.
		snapshot, serr := s.readPreviewSnapshot(ctx, application, diffCmd, s.previewAfterSnapshotReadHook)
		if serr != nil {
			outcome, rerr := previewRecordedFailure(serr, resourceID)
			if rerr != nil {
				return PreviewDiffResult{}, serr
			}
			handler = fixedOutcomeHandler(outcome)
			break
		}
		captured.diff = snapshot.diff
		binding := receiptBindingFromDiff(snapshot.diff, operation, cmd.DesiredPayloadHash, snapshot.namespaceRevisions)

		// R-F: a cursor continuation presents the review-session receipt.
		// It is validated READ-ONLY here (before the idempotency primitive;
		// a completed record still replays first inside DoTx) against the
		// fresh one-snapshot state, and the cursor must bind that exact
		// receipt identity and expiry.
		if cmd.Cursor != "" {
			outcome, ok, rerr := s.checkReviewReceiptForCursor(ctx, cmd, operation, snapshot, resourceID)
			if rerr != nil {
				return PreviewDiffResult{}, rerr
			}
			if !ok {
				handler = fixedOutcomeHandler(outcome)
				break
			}
		}
		handler = s.previewIssueHandler(application, cmd, diffCmd, operation, resourceID, binding, &captured)
	}

	result, err := s.idem.DoTx(ctx, request, handler)
	if err != nil {
		return PreviewDiffResult{}, mapIdempotencyError(err)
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
		// never a re-computed diff (API-008, ADR-0016).
		return PreviewDiffResult{
			Operation:       previewOperation,
			Status:          result.Status,
			Code:            result.Record.FailureCode,
			Summary:         result.Summary,
			Replayed:        true,
			ReceiptRedacted: result.Record.ReceiptRedacted,
			Record:          recordMeta,
		}, nil
	}
	if result.Status >= 400 {
		// A recorded known-failure outcome (for example a stale declared
		// revision basis): a completed, replayable outcome returned with a
		// nil error, mirroring the MutationResult contract.
		return PreviewDiffResult{
			Operation: previewOperation,
			Status:    result.Status,
			Code:      result.Record.FailureCode,
			Summary:   result.Summary,
			Record:    recordMeta,
		}, nil
	}

	// Committed first execution: derive the details page from the captured
	// one-snapshot diff (pure slicing over the same sorted details the
	// P4-002 presentation pages), in the requested direction (R-H), with the
	// next cursor bound to the issued receipt (R-F).
	pageSize, err := validateDiffPageLimit(cmd.Limit)
	if err != nil {
		return PreviewDiffResult{}, err // unreachable: validated upfront
	}
	var position *diffCursor
	if cmd.Cursor != "" {
		decoded, derr := decodeDiffCursor(cmd.Cursor)
		if derr != nil {
			return PreviewDiffResult{}, derr // unreachable: validated upfront and checked pre-DoTx
		}
		position = &decoded
	}
	pageOpts := diffPageOptions{
		Order:            cmd.Order,
		NamespaceFilter:  cmd.NamespaceSlug,
		ReceiptHash:      captured.issued.Record.TokenHash,
		ReceiptExpiresAt: captured.issued.Record.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	details, nextCursor, err := paginateDiffValues(captured.diff, position, pageSize, pageOpts)
	if err != nil {
		return PreviewDiffResult{}, err
	}
	return PreviewDiffResult{
		Operation:  previewOperation,
		Diff:       captured.diff,
		Receipt:    captured.issued,
		Details:    details,
		NextCursor: nextCursor,
		Status:     result.Status,
		Summary:    result.Summary,
		Record:     recordMeta,
	}, nil
}

// fixedOutcomeHandler returns a TxHandler that records one precomputed
// outcome and performs no domain work — used when a pre-DoTx phase already
// determined the recorded rejection (R-Q early basis check, classified read
// failures, R-F receipt rejections). The completed-record lookup inside DoTx
// still precedes the handler, so retries replay the original outcome.
func fixedOutcomeHandler(outcome idempotency.Outcome) idempotency.TxHandler {
	return func(ctx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		return outcome, nil
	}
}

// previewStaleBasisHandler builds the handler for a declared basis that
// mismatched the phase-A metadata (R-Q). It re-verifies the basis against its
// own fresh snapshot through the DoTx transaction: still stale → the recorded
// 409 diff_snapshot_changed (no content reads were paid in phase B); the rare
// monotonic edge where the declaration named a future revision that has since
// arrived → the full issuance flow inside the transaction.
func (s *Service) previewStaleBasisHandler(application domain.Application, cmd PreviewDiffCommand, diffCmd DiffCommand, operation, resourceID string, captured *previewIssuance) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		meta, err := s.readPreviewMetadataOn(handlerCtx, tx, application, diffCmd)
		if err != nil {
			return previewRecordedFailure(err, resourceID)
		}
		if declaredBasisMismatchMeta(cmd, meta) != "" {
			return recordedFailureOutcome(409, CodeDiffSnapshotChanged, resourceID), nil
		}
		// Monotonic edge: the declared basis matches now. Run the full flow
		// inside this transaction (all reads through tx — MaxOpenConns(1)
		// safe).
		return s.previewIssueHandler(application, cmd, diffCmd, operation, resourceID, receipts.Binding{}, captured)(handlerCtx, tx)
	}
}

// previewIssueHandler builds the phase-C handler (R-A/R-C): ONE short DoTx
// write transaction that (1) revalidates every bound revision through the
// transaction — a mismatch is a recorded 409 BEFORE the receipt is inserted —
// (2) re-verifies the declared basis and the cursor snapshot fingerprint
// against the fresh state, (3) inserts the receipt through the SAME
// transaction (IssueTx), and (4) returns the outcome, so the receipt and the
// idempotency completed outcome commit atomically (R-C, ADR-0011 section 4).
//
// When binding is empty (the stale-basis monotonic edge), the handler first
// runs the full snapshot read through tx and builds the binding itself.
//
// P4-006 coordinator pin 2 (recorded in ADR-0055): this handler is the single
// IssueTx choke point of the PreviewDiff flow, so it re-asserts the issuance
// guard on the OPERATION BEING ISSUED — every path (first-page, the
// stale-basis monotonic edge that builds its binding inside the transaction,
// and cursor continuations) must bind previewDiff, and any other operation is
// a recorded 400 validation_failed that mints nothing. The command gate in
// validatePreviewDiffCommand rejects foreign operations upfront; this
// assertion is the defense-in-depth backstop that closes the former
// stale-basis residual gap (ADR-0054) structurally.
func (s *Service) previewIssueHandler(application domain.Application, cmd PreviewDiffCommand, diffCmd DiffCommand, operation, resourceID string, binding receipts.Binding, captured *previewIssuance) idempotency.TxHandler {
	return func(handlerCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		if binding.Operation == "" {
			// Full flow inside the transaction (monotonic edge of the
			// stale-basis handler): read the snapshot through tx, compute,
			// and build the binding.
			read, err := s.readDiffSnapshotOn(handlerCtx, tx, application, diffCmd)
			if err != nil {
				return previewRecordedFailure(err, resourceID)
			}
			namespaceRevisions, err := s.namespaceContentRevisionsOn(handlerCtx, tx, application.ID, diffCmd.TargetEnvironmentSlug, read.namespaces)
			if err != nil {
				return previewRecordedFailure(err, resourceID)
			}
			diff, err := computeDiffFromSnapshot(handlerCtx, application, diffCmd, read)
			if err != nil {
				return previewRecordedFailure(err, resourceID)
			}
			captured.diff = diff
			binding = receiptBindingFromDiff(diff, operation, cmd.DesiredPayloadHash, namespaceRevisions)
		}
		// Pin 2 choke point: the operation being issued must be previewDiff
		// on every path — never a copy or exact-replace operation.
		if binding.Operation != receipts.OperationPreviewDiff {
			return recordedFailureOutcome(400, "validation_failed", resourceID), nil
		}
		// (1) R-A revalidation: every bound revision is re-read through this
		// write transaction's fresh snapshot. A write that committed between
		// the phase-B read and this transaction advanced a monotonic counter
		// and is detected here — a recorded 409 BEFORE the receipt insert.
		mismatch, err := s.revalidateBoundRevisions(handlerCtx, tx, application, diffCmd, binding)
		if err != nil {
			return previewRecordedFailure(err, resourceID)
		}
		if mismatch != "" {
			return recordedFailureOutcome(409, CodeDiffSnapshotChanged, resourceID), nil
		}
		// (2) The declared basis and the cursor fingerprint are re-verified
		// against the fresh state (the binding matched, so the captured diff
		// still describes it).
		if name := declaredRevisionMismatch(cmd, captured.diff); name != "" {
			return recordedFailureOutcome(409, CodeDiffSnapshotChanged, resourceID), nil
		}
		if cmd.Cursor != "" {
			decoded, derr := decodeDiffCursor(cmd.Cursor)
			if derr != nil {
				return previewRecordedFailure(derr, resourceID)
			}
			if decoded.Snapshot != diffSnapshotFingerprint(captured.diff) {
				return recordedFailureOutcome(409, CodeDiffSnapshotChanged, resourceID), nil
			}
		}
		// (3) Issue the receipt through the SAME transaction.
		issued, err := s.receipts.IssueTx(handlerCtx, tx, binding)
		if err != nil {
			var receiptErr *receipts.Error
			if errors.As(err, &receiptErr) {
				// A known contract rejection before any domain write: record
				// the failure outcome so a retry replays it (ADR-0011
				// section 4).
				return recordedFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), nil
			}
			return idempotency.Outcome{}, err
		}
		captured.issued = issued
		// (4) The outcome: DoTx commits it in the same transaction as the
		// receipt insert (R-C).
		return idempotency.Outcome{
			Status:          200,
			Summary:         buildPreviewSummary(captured.diff, issued),
			ReceiptRedacted: true,
		}, nil
	}
}

// declaredRevisionMismatch returns the name of the first declared revision
// expectation that no longer matches the one-snapshot diff, or "" when every
// present expectation matches (or none was declared).
func declaredRevisionMismatch(cmd PreviewDiffCommand, diff EnvironmentDiff) string {
	if cmd.ExpectedSourceContentRevision != "" && cmd.ExpectedSourceContentRevision != diff.SourceVector.ContentRevision {
		return "sourceContentRevision"
	}
	if cmd.ExpectedTargetContentRevision != "" && cmd.ExpectedTargetContentRevision != diff.TargetVector.ContentRevision {
		return "targetContentRevision"
	}
	if cmd.ExpectedStructureRevision != "" && cmd.ExpectedStructureRevision != diff.TargetVector.StructureRevision {
		return "structureRevision"
	}
	return ""
}

// recordedCursorFailure classifies one cursor-decode failure inside the
// preview flow (coordinator ruling m11, recorded in ADR-0053): a classified
// rejection becomes the recorded failure outcome routed into DoTx (ok=false,
// nil error — a retry replays it); an UNCLASSIFIED error is propagated as
// the error return, so a zero Outcome can never be routed into DoTx (which
// would fail validateOutcome and poison the record with
// recovery_required).
func recordedCursorFailure(err error, resourceID string) (idempotency.Outcome, bool, error) {
	outcome, rerr := previewRecordedFailure(err, resourceID)
	if rerr != nil {
		return idempotency.Outcome{}, false, rerr
	}
	return outcome, false, nil
}

// checkReviewReceiptForCursor validates the presented review-session receipt
// for a cursor continuation (R-F) READ-ONLY against the fresh one-snapshot
// state: receipts.Check never consumes, enforces the fixed 15-minute window
// (expired → 409 receipt_expired), and revalidates every bound field against
// the current state (mismatch → 409 receipt_stale). The cursor must also bind
// the presented receipt's identity and expiry. It returns the recorded
// failure outcome to route into DoTx when the check fails (ok=false), ok=true
// when the presentation may proceed, and a non-nil error for infrastructure
// failures (which return directly rather than recording a wrong outcome).
//
// operation is the command's normalized receipt-binding operation (m5): the
// current-state binding is built with the SAME operation the issuance bound.
// After the P4-006 pin 2 guard (ADR-0055) this flow only ever issues
// previewDiff receipts, so operation is previewDiff on every reachable path;
// the parameterization keeps the check honest for any future flow that
// continues a session under a different bound operation.
func (s *Service) checkReviewReceiptForCursor(ctx context.Context, cmd PreviewDiffCommand, operation string, snapshot previewSnapshot, resourceID string) (outcome idempotency.Outcome, ok bool, err error) {
	binding := receiptBindingFromDiff(snapshot.diff, operation, cmd.DesiredPayloadHash, snapshot.namespaceRevisions)
	record, err := s.receipts.Check(ctx, cmd.ReceiptToken, validationFromBinding(binding))
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return recordedFailureOutcome(receiptErr.Status, receiptErr.Code, resourceID), false, nil
		}
		return idempotency.Outcome{}, false, err
	}
	decoded, err := decodeDiffCursor(cmd.Cursor)
	if err != nil {
		// m11: classify/propagate — an unclassified decode error returns
		// as the error (never a zero Outcome routed into DoTx).
		return recordedCursorFailure(err, resourceID)
	}
	if decoded.ReceiptHash != record.TokenHash ||
		decoded.ReceiptExpiresAt != record.ExpiresAt.UTC().Format(time.RFC3339Nano) {
		// A foreign cursor: it was issued under a different receipt (or a
		// different expiry). Grant-independent 400, recorded so a retry
		// replays it.
		return recordedFailureOutcome(400, CodeInvalidArgument, resourceID), false, nil
	}
	return idempotency.Outcome{}, true, nil
}

// ---- receipt-bound review presentations (coordinator ruling R-F) ----

// PreviewReviewCommand is one receipt-bound review presentation request
// (R-F): a paginated value/key page or the full export of the review session
// a diff-preview receipt authorized. The receipt is REQUIRED and validated
// read-only; the request must describe the same ordered pair (and namespace
// filter) the receipt binds, or the check fails 409 receipt_stale.
type PreviewReviewCommand struct {
	ApplicationSlug       string
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	// NamespaceSlug must match the filter the receipt's scope was issued
	// with (empty for a whole-application review).
	NamespaceSlug string
	// Order is the deterministic pagination direction ("", "asc", "desc").
	Order  string
	Limit  int
	Cursor string
	// ReceiptToken is the REQUIRED X-I18N-Receipt capability of the review
	// session.
	ReceiptToken string
	// Operation is the receipt-bound operation this route family expects
	// (P4-006 coordinator pin 4, recorded in ADR-0055): the read-only Check
	// binding is built with THIS operation, so a copy-review continuation
	// binds applyPreviousCopy instead of always mismatching against a
	// hardcoded previewDiff binding. Empty defaults to
	// receipts.OperationPreviewDiff — the diffs:preview review route family
	// — so existing callers are unchanged and route-family isolation stays
	// fail-closed (a receipt bound to a different operation fails the check
	// 409 receipt_stale on either family).
	Operation string
}

// PreviewValuePage is one receipt-bound value-details page (R-F): the page
// plus the bound snapshot it was paginated from (which the receipt check
// proved current).
type PreviewValuePage struct {
	Diff       EnvironmentDiff
	Values     []domain.DiffValueDetail
	NextCursor string
}

// PreviewKeyPage is one receipt-bound key-summary page (R-F).
type PreviewKeyPage struct {
	Diff       EnvironmentDiff
	Keys       []domain.DiffKeySummary
	NextCursor string
}

// validatePreviewReviewCommand runs the grant-independent validation of one
// receipt-bound review request: command shape, order, page limit, cursor
// shape plus query binding (BEFORE authorization — R-N), and the required
// receipt token.
func validatePreviewReviewCommand(actor Actor, cmd PreviewReviewCommand, kind string) (DiffCommand, error) {
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		NamespaceSlug:         cmd.NamespaceSlug,
		Order:                 cmd.Order,
	}
	if err := validateDiffCommand(actor, diffCmd); err != nil {
		return DiffCommand{}, err
	}
	if cmd.NamespaceSlug != "" {
		if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
			return DiffCommand{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace filter: %w", err))
		}
	}
	switch cmd.Order {
	case "", "asc", "desc":
	default:
		return DiffCommand{}, newError(400, CodeInvalidArgument, fmt.Errorf("order %q: want \"asc\" or \"desc\"", cmd.Order))
	}
	if _, err := validateDiffPageLimit(cmd.Limit); err != nil {
		return DiffCommand{}, err
	}
	if err := ValidateDiffCursor(cmd.Cursor, kind, diffCmd, cmd.ReceiptToken); err != nil {
		return DiffCommand{}, err
	}
	if cmd.ReceiptToken == "" {
		return DiffCommand{}, newError(400, "validation_failed", fmt.Errorf(
			"the X-I18N-Receipt capability of the review session is required"))
	}
	if !receipts.ValidTokenFormat(cmd.ReceiptToken) {
		return DiffCommand{}, newError(400, "invalid_receipt", fmt.Errorf("malformed receipt token"))
	}
	return diffCmd, nil
}

// previewReviewSnapshot runs one receipt-bound review presentation's shared
// half (R-F): grant-independent validation, application resolution,
// authorization (the diff gate: content.read at whole-environment scope on
// BOTH sides, fail-closed), the fresh one-snapshot read with the computation
// outside any write lock, the READ-ONLY receipt check against that state
// (enforcing the fixed 15-minute window and every bound field), and the
// cursor's receipt-identity/expiry plus snapshot-fingerprint binding. It
// returns the bound snapshot, the validated receipt record, the decoded
// cursor position (nil on a first page), and the page size.
func (s *Service) previewReviewSnapshot(ctx context.Context, actor Actor, cmd PreviewReviewCommand, kind string) (EnvironmentDiff, *receipts.Record, *diffCursor, int, error) {
	if s.receipts == nil {
		return EnvironmentDiff{}, nil, nil, 0, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	diffCmd, err := validatePreviewReviewCommand(actor, cmd, kind)
	if err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err
	}
	pageSize, err := validateDiffPageLimit(cmd.Limit)
	if err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err // unreachable: validated above
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.SourceEnvironmentSlug, ""); err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err
	}
	snapshot, err := s.readPreviewSnapshot(ctx, application, diffCmd, nil)
	if err != nil {
		return EnvironmentDiff{}, nil, nil, 0, err
	}
	// R-F: validate the receipt READ-ONLY via Check against the fresh
	// one-snapshot state — never consuming it, enforcing the fixed
	// 15-minute window (expired → 409 receipt_expired) and every bound field
	// (mismatch → 409 receipt_stale). Paginating within the receipt's bound
	// snapshot is exactly this: the fresh state must equal the bound state.
	// P4-006 coordinator pin 4 (recorded in ADR-0055): the Check binding
	// carries the route family's expected operation (cmd.Operation,
	// defaulting to previewDiff) instead of a hardcoded previewDiff, so
	// copy-review continuations bind applyPreviousCopy and route-family
	// isolation stays fail-closed in both directions.
	operation := cmd.Operation
	if operation == "" {
		operation = receipts.OperationPreviewDiff
	}
	binding := receiptBindingFromDiff(snapshot.diff, operation, "", snapshot.namespaceRevisions)
	record, err := s.receipts.Check(ctx, cmd.ReceiptToken, validationFromBinding(binding))
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return EnvironmentDiff{}, nil, nil, 0, newError(receiptErr.Status, receiptErr.Code, err)
		}
		return EnvironmentDiff{}, nil, nil, 0, newError(500, CodeInternalError, fmt.Errorf("check review receipt: %w", err))
	}
	var position *diffCursor
	if cmd.Cursor != "" {
		decoded, derr := decodeDiffCursor(cmd.Cursor)
		if derr != nil {
			return EnvironmentDiff{}, nil, nil, 0, derr // unreachable: validated above
		}
		// R-F: the cursor binds the receipt identity and expiry — a cursor
		// issued under a different receipt cannot continue this session.
		if decoded.ReceiptHash != record.TokenHash ||
			decoded.ReceiptExpiresAt != record.ExpiresAt.UTC().Format(time.RFC3339Nano) {
			return EnvironmentDiff{}, nil, nil, 0, newError(400, CodeInvalidArgument,
				fmt.Errorf("cursor was issued under a different receipt"))
		}
		// The cursor's snapshot fingerprint must match the bound (and
		// receipt-checked) state.
		if decoded.Snapshot != diffSnapshotFingerprint(snapshot.diff) {
			return EnvironmentDiff{}, nil, nil, 0, newError(409, CodeDiffSnapshotChanged,
				fmt.Errorf("the diff snapshot changed since this cursor was issued"))
		}
		position = &decoded
	}
	return snapshot.diff, record, position, pageSize, nil
}

// reviewPageOptions renders the pagination options of one receipt-bound
// review page (R-F): the requested direction, the namespace filter, and the
// authorizing receipt's identity and expiry bound into the next cursor.
func reviewPageOptions(cmd PreviewReviewCommand, record *receipts.Record) diffPageOptions {
	return diffPageOptions{
		Order:            cmd.Order,
		NamespaceFilter:  cmd.NamespaceSlug,
		ReceiptHash:      record.TokenHash,
		ReceiptExpiresAt: record.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
}

// PreviewDiffValues serves one receipt-bound paginated page of the
// value-level delta details of the review session (R-F): the receipt is
// REQUIRED, validated read-only via Check with the fixed 15-minute window
// enforced, and the page is paginated within the receipt's bound snapshot.
func (s *Service) PreviewDiffValues(ctx context.Context, actor Actor, cmd PreviewReviewCommand) (PreviewValuePage, error) {
	diff, record, position, pageSize, err := s.previewReviewSnapshot(ctx, actor, cmd, DiffKindValues)
	if err != nil {
		return PreviewValuePage{}, err
	}
	page, nextCursor, err := paginateDiffValues(diff, position, pageSize, reviewPageOptions(cmd, record))
	if err != nil {
		return PreviewValuePage{}, err
	}
	return PreviewValuePage{Diff: diff, Values: page, NextCursor: nextCursor}, nil
}

// PreviewDiffKeys serves one receipt-bound paginated page of the key-level
// summaries of the review session (R-F), with the same receipt and snapshot
// semantics as PreviewDiffValues.
func (s *Service) PreviewDiffKeys(ctx context.Context, actor Actor, cmd PreviewReviewCommand) (PreviewKeyPage, error) {
	diff, record, position, pageSize, err := s.previewReviewSnapshot(ctx, actor, cmd, DiffKindKeys)
	if err != nil {
		return PreviewKeyPage{}, err
	}
	page, nextCursor, err := paginateDiffKeys(diff, position, pageSize, reviewPageOptions(cmd, record))
	if err != nil {
		return PreviewKeyPage{}, err
	}
	return PreviewKeyPage{Diff: diff, Keys: page, NextCursor: nextCursor}, nil
}

// PreviewDiffExport serves the receipt-bound FULL diff export of the review
// session (R-F) — the full-export-with-receipt presentation: the receipt is
// REQUIRED, validated read-only via Check with the fixed 15-minute window
// enforced, and the export renders the receipt's bound snapshot (the fresh
// state must equal it or the check fails).
func (s *Service) PreviewDiffExport(ctx context.Context, actor Actor, cmd PreviewReviewCommand) (EnvironmentDiff, error) {
	diff, _, _, _, err := s.previewReviewSnapshot(ctx, actor, cmd, DiffKindValues)
	if err != nil {
		return EnvironmentDiff{}, err
	}
	return diff, nil
}

// ValidatePreviewReceipt revalidates one raw receipt token against the
// current state of the application it binds (P4-003, DFF-004), CONSUMING the
// receipt. It is the service-level entry point a copy or exact-replace apply
// calls INSIDE its apply transaction after the API-008 completed-record
// lookup: a completed matching retry replays through the idempotency
// primitive before ever reaching this check, so a receipt's own commit or
// later expiry cannot make a valid retry look stale (ADR-0011 section 3
// step 4).
//
// The transaction is REQUIRED — the entire check/consume sequence runs
// through it, so the consumption mark commits atomically with the apply's
// domain mutation and a concurrent consumer is serialized by the database. A
// nil tx is rejected loudly by the receipts primitive; use
// CheckPreviewReceipt for a read-only, non-authorizing preflight that never
// consumes.
func (s *Service) ValidatePreviewReceipt(ctx context.Context, tx *sql.Tx, token string, current receipts.Validation) (*receipts.Record, error) {
	if s.receipts == nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	record, err := s.receipts.Validate(ctx, tx, token, current)
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return nil, newError(receiptErr.Status, receiptErr.Code, err)
		}
		return nil, newError(500, CodeInternalError, fmt.Errorf("validate receipt: %w", err))
	}
	return record, nil
}

// CheckPreviewReceipt performs the same receipt checks as
// ValidatePreviewReceipt but READ-ONLY: it never consumes the receipt and its
// result is NON-AUTHORIZING — a successful check does not authorize any
// mutation. It exists for preflight/inspection callers — staleness
// assertions, administrative inspection, and the receipt-bound review
// presentations (R-F) — that must not burn the receipt; only
// ValidatePreviewReceipt inside the apply transaction consumes the receipt
// and authorizes the flow.
func (s *Service) CheckPreviewReceipt(ctx context.Context, token string, current receipts.Validation) (*receipts.Record, error) {
	if s.receipts == nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	record, err := s.receipts.Check(ctx, token, current)
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return nil, newError(receiptErr.Status, receiptErr.Code, err)
		}
		return nil, newError(500, CodeInternalError, fmt.Errorf("check receipt: %w", err))
	}
	return record, nil
}
