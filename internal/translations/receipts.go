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
// and the service-level receipt revalidation entry points. The HTTP wire
// rendering lives in internal/api/translationapi; the exact-replace apply
// endpoint that consumes these receipts is P4-007 scope.
//
// # Receipt binding from a diff (DFF-004, DOM-011)
//
// A diff preview receipt binds exactly the values DFF-004 requires:
//   - operation (EXACT binding, P4-003 ruling / ADR-0053: previewDiff for a
//     plain diff review, or the APPLY operation the receipt authorizes —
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
// # One snapshot, one transaction (P4-003 fix round, finding 2)
//
// PreviewDiff reads ALL binding inputs — the diff rows, the change-set hash
// inputs, the source/target content revisions, the per-namespace content
// revisions, and the structure revision — inside ONE repeatable-read
// transaction, with ONE set-based query for the namespace revisions (no
// per-namespace round trips), and issues the receipt through that SAME
// transaction (receipts.Service.IssueTx). A concurrent write can therefore
// never mix two database states into one receipt binding.
//
// # API-008 idempotency (P4-003 fix round, finding 1)
//
// Preview issuance is a state-changing operation (it writes a receipt_records
// row), so it runs through the shared idempotency primitive: the ULID key is
// scoped by subject+operation+application, the canonical payload hash covers
// the full request, concurrent same-key callers single-flight, a completed
// same-key retry replays the original status and bounded result summary with
// receiptRedacted:true and NEVER a reusable raw token, a same-key/different-
// payload retry is 409, the completed-record lookup precedes every stale
// receipt/revision check (the declared revision expectations are verified
// INSIDE the first-execution handler, after the primitive's record lookup),
// and an expired key is 410 without re-execution.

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
)

// PreviewDiffCommand is one diff preview receipt request (P4-003, DFF-004,
// API-008): compute the directional diff over ONE snapshot and issue an
// opaque receipt binding the result, idempotently. The caller later presents
// the receipt to a copy or exact-replace apply, which revalidates every
// binding inside its transaction.
type PreviewDiffCommand struct {
	ApplicationSlug       string
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	// Operation is the receipt operation identity (EXACT binding, P4-003
	// ruling / ADR-0053): OperationDiffPreview for a plain diff review, or
	// the APPLY operation of the flow the receipt will authorize
	// (OperationApplyCopy, OperationApplyExactReplace). A preview issuance
	// binds the apply operation it authorizes (ADR-0016 wording); preview
	// request operationIds are never bound and are rejected at issuance.
	Operation string
	// DesiredPayloadHash is the canonical desired-payload SHA-256 for
	// exact-replace preview receipts (DFF-007). It is RESERVED for the
	// P4-007 exact-replace preview flow: this source→target PreviewDiff
	// rejects OperationApplyExactReplace, and copy/diff receipts never
	// contain a desired-payload hash (ADR-0016), so any non-empty value
	// here is rejected upfront with 400 validation_failed (the registry-
	// valid code for issuance rejections, P4-003 fix-round ruling 2).
	DesiredPayloadHash string
	// IdempotencyKey is the API-008 idempotency key of this preview
	// request: one canonical uppercase ULID, unique per
	// (subject, preview operationId, application). REQUIRED — preview
	// issuance routes through the idempotency primitive (P4-003 fix round,
	// finding 1); a missing or malformed key is 400
	// invalid_idempotency_key, never a silently non-idempotent issuance.
	IdempotencyKey string
	// ExpectedSourceContentRevision, ExpectedTargetContentRevision, and
	// ExpectedStructureRevision are the OPTIONAL client-declared review
	// basis (the revision fields of the registered DiffPreviewRequest
	// schema, decimal strings). When present they are compared against the
	// one-snapshot read INSIDE the first-execution handler — after the
	// idempotency primitive's completed-record lookup — so an own-commit
	// retry replays the original result instead of re-checking (ADR-0011
	// section 3 step 4), while a fresh key presenting a stale declared
	// basis is a recorded 409 diff_snapshot_changed.
	ExpectedSourceContentRevision string
	ExpectedTargetContentRevision string
	ExpectedStructureRevision     string
	// Limit and Cursor paginate the value-level details page of the preview
	// response (the registered limit/cursor query parameters). Limit 0
	// selects DefaultDiffPageSize; Cursor must be a values-kind diff cursor
	// of this exact query (validated grant-independently upfront, and its
	// snapshot fingerprint re-checked inside the handler).
	Limit  int
	Cursor string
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
	// snapshot. Zero on replay.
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

// namespaceContentRevisionsOn reads the per-namespace content revisions of
// one environment inside the caller's transaction with ONE set-based query
// (P4-003 fix round, finding 2: the former per-namespace
// domain.NamespaceContentRevisionOn loop cost one round trip per namespace —
// 50 namespaces at reference width — and ran in a SECOND transaction after
// the diff read, tearing the binding under concurrent writes).
//
// It honors domain.NamespaceContentRevisionOn's same-handle skip-check
// contract: the caller MUST have proven application, environment, and
// namespace existence on the SAME handle earlier in the same transaction
// (readDiffSnapshotOn does exactly that, in sentinel order, before this
// query runs), and a scope whose content has never changed has no revision
// row and reads as revision 0 — rows are created lazily on the first actual
// change, never as shell rows. The result map covers exactly the requested
// namespace set (empty when the scope is empty, ruling 4).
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
		return nil, fmt.Errorf("namespace content revisions %s: %w", environmentSlug, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var namespace string
		var revision int64
		if err := rows.Scan(&namespace, &revision); err != nil {
			return nil, fmt.Errorf("namespace content revisions %s: %w", environmentSlug, err)
		}
		if _, ok := revisions[namespace]; ok {
			revisions[namespace] = strconv.FormatInt(revision, 10)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("namespace content revisions %s: %w", environmentSlug, err)
	}
	return revisions, nil
}

// validatePreviewDiffCommand runs the grant-independent input validation of
// one preview request (the same validate-before-authorize order
// DiffEnvironments applies, ADR-0030 round-1 F1): actor shape, both
// environment slugs, the DFF-001 distinctness rule, the operation gate, the
// desired-payload rule, the page limit, and the cursor shape plus query
// binding. It returns the normalized receipt-binding operation.
//
// The operation gate is a service-flow rule (400 invalid_argument, mapped to
// the wire's validation_failed): empty or OperationDiffPreview issue a
// diff-review receipt; OperationApplyCopy issues a copy-preview receipt
// binding the applyPreviousCopy operation it authorizes;
// OperationApplyExactReplace is rejected because a correct exact-replace
// preview diffs the canonical desired payload against the target (no source
// environment), which is P4-007 scope, not this source→target diff; preview
// request operationIds and unknown operations are rejected (the bindable set
// is closed). The desired-payload rule is a receipt-binding rule and uses the
// registry-valid 400 validation_failed code directly (P4-003 fix-round
// ruling 2: issuance rejections use registry-valid codes).
func validatePreviewDiffCommand(actor Actor, cmd PreviewDiffCommand) (string, error) {
	if err := validateDiffCommand(actor, DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}); err != nil {
		return "", err
	}
	operation := cmd.Operation
	switch operation {
	case "":
		operation = receipts.OperationDiffPreview
	case receipts.OperationDiffPreview, receipts.OperationApplyCopy:
		// Bindable operations for this source→target diff preview.
	case receipts.OperationApplyExactReplace:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf(
			"operation %q: an exact-replace preview diffs the canonical desired payload against the target (no source environment); that flow is P4-007 scope, not this source→target diff preview",
			cmd.Operation))
	case receipts.OperationPreviewCopy, receipts.OperationPreviewExactReplace:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf(
			"operation %q is a preview request operationId (the API-008 scope of the preview request), never a receipt binding; a preview issuance binds the apply operation it authorizes",
			cmd.Operation))
	default:
		return "", newError(400, CodeInvalidArgument, fmt.Errorf("unknown receipt operation %q", cmd.Operation))
	}
	if cmd.DesiredPayloadHash != "" {
		// Registry-valid issuance-rejection code (ruling 2): copy/diff
		// receipts never contain a desired-payload hash (ADR-0016), and this
		// source→target preview never authorizes an exact-replace flow.
		return "", newError(400, "validation_failed", fmt.Errorf(
			"desired-payload hash: copy/diff receipts never contain a desired-payload hash; the exact-replace preview that binds one is P4-007 scope"))
	}
	if _, err := validateDiffPageLimit(cmd.Limit); err != nil {
		return "", err
	}
	if cmd.Cursor != "" {
		if err := ValidateDiffCursor(cmd.Cursor, DiffKindValues, DiffCommand{
			ApplicationSlug:       cmd.ApplicationSlug,
			SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
			TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		}); err != nil {
			return "", err
		}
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
// key, the registered route template hashed into the envelope target, and
// the path parameters. A diff review scopes under previewDiff (the
// diffs:preview route); a copy preview scopes under previewPreviousCopy (the
// copy-previous:preview route, whose environmentSlug path parameter is the
// copy target) — the EXACT registered operationIds and route templates
// (P4-003 fix-round ruling 1).
func previewRequestIdentity(cmd PreviewDiffCommand, operation string) (previewOperation, route string, path map[string]string) {
	path = map[string]string{"applicationSlug": cmd.ApplicationSlug}
	if operation == receipts.OperationApplyCopy {
		return receipts.OperationPreviewCopy, RouteCopyPreviousPreview,
			map[string]string{"applicationSlug": cmd.ApplicationSlug, "environmentSlug": cmd.TargetEnvironmentSlug}
	}
	return receipts.OperationDiffPreview, RouteDiffPreview, path
}

// previewPayloadHash builds the canonical API-008 payload hash of one preview
// request: the ADR-0011 envelope over the registered preview operationId, the
// application scope, the registered route template with its path parameters
// and the pagination query values, and a canonical JSON body document of the
// request parameters. The hash is a pure function of the command, so an
// ordinary retry computes the identical hash and replays while a changed
// request is a 409 payload mismatch.
func previewPayloadHash(cmd PreviewDiffCommand, operation, previewOperation, route string, path map[string]string, applicationScope string) (string, error) {
	body := canonical.Object{
		"sourceEnvironmentSlug": cmd.SourceEnvironmentSlug,
		"targetEnvironmentSlug": cmd.TargetEnvironmentSlug,
		"operation":             operation,
	}
	if cmd.ExpectedSourceContentRevision != "" {
		body["expectedSourceContentRevision"] = cmd.ExpectedSourceContentRevision
	}
	if cmd.ExpectedTargetContentRevision != "" {
		body["expectedTargetContentRevision"] = cmd.ExpectedTargetContentRevision
	}
	if cmd.ExpectedStructureRevision != "" {
		body["expectedStructureRevision"] = cmd.ExpectedStructureRevision
	}
	raw, err := canonical.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("canonical preview request body: %w", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return "", err
	}
	query := map[string][]string{}
	if cmd.Limit != 0 {
		query["limit"] = []string{strconv.Itoa(cmd.Limit)}
	}
	if cmd.Cursor != "" {
		query["cursor"] = []string{cmd.Cursor}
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
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: payloadSHA256,
		},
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
// the idempotency handler: the captured domain answer plus the outcome the
// primitive records.
type previewIssuance struct {
	diff    EnvironmentDiff
	issued  receipts.IssuedReceipt
	outcome idempotency.Outcome
}

// runPreviewIssuance executes ONE first-time preview issuance inside the
// idempotency primitive's single-flight leader call (P4-003 fix round,
// findings 1 and 2). It opens ONE read-write repeatable-read transaction,
// reads every binding input through it (the diff read set plus ONE set-based
// namespace-revision query), verifies the declared revision expectations and
// the cursor snapshot fingerprint against that same snapshot, computes the
// diff and change-set hash, issues the receipt through the SAME transaction
// (IssueTx), and commits. Known contract rejections (classified domain
// errors, stale declared basis, receipt issuance rejections) are returned as
// RECORDED failure outcomes with a nil error — the snapshot transaction rolls
// back having made no domain write, so recording is honest — while
// infrastructure failures return a non-nil error and follow idempotency
// recovery instead of being recorded.
func (s *Service) runPreviewIssuance(ctx context.Context, application domain.Application, cmd PreviewDiffCommand, operation string, captured *previewIssuance) (idempotency.Outcome, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return idempotency.Outcome{}, newError(500, CodeInternalError, fmt.Errorf("begin preview snapshot: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}
	read, err := s.readDiffSnapshotOn(ctx, tx, application, diffCmd)
	if err != nil {
		return previewRecordedFailure(err)
	}
	// The per-namespace content revisions join the SAME snapshot: one
	// set-based query on the same transaction, after readDiffSnapshotOn has
	// proven application, environment, and namespace existence on this
	// handle (the NamespaceContentRevisionOn skip-check contract).
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, cmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{
			Status:  status,
			Summary: buildSummary("diff", boundResourceID("diff", application.Slug+"/"+cmd.SourceEnvironmentSlug+"/"+cmd.TargetEnvironmentSlug), code, nil),
			Failure: &idempotency.Failure{Code: code},
		}, nil
	}
	diff, err := computeDiffFromSnapshot(application, diffCmd, read)
	if err != nil {
		return previewRecordedFailure(err)
	}

	// The declared review basis (the registered DiffPreviewRequest revision
	// fields) is verified against THIS snapshot, inside the first-execution
	// handler — after the idempotency primitive's completed-record lookup —
	// so an own-commit retry replays instead of re-checking (ADR-0011
	// section 3 step 4). A stale declared basis on a fresh key is a recorded
	// 409 diff_snapshot_changed.
	if mismatch := declaredRevisionMismatch(cmd, diff); mismatch != "" {
		return idempotency.Outcome{
			Status:  409,
			Summary: buildSummary("diff", boundResourceID("diff", application.Slug+"/"+cmd.SourceEnvironmentSlug+"/"+cmd.TargetEnvironmentSlug), CodeDiffSnapshotChanged, nil),
			Failure: &idempotency.Failure{Code: CodeDiffSnapshotChanged},
		}, nil
	}
	// A presented pagination cursor must describe THIS snapshot (the same
	// fingerprint rule the P4-002 paginated presentations apply); the page
	// slicing itself is pure and runs after the primitive returns.
	if cmd.Cursor != "" {
		decoded, err := decodeDiffCursor(cmd.Cursor)
		if err != nil {
			return previewRecordedFailure(err)
		}
		if decoded.Snapshot != diffSnapshotFingerprint(diff) {
			return idempotency.Outcome{
				Status:  409,
				Summary: buildSummary("diff", boundResourceID("diff", application.Slug+"/"+cmd.SourceEnvironmentSlug+"/"+cmd.TargetEnvironmentSlug), CodeDiffSnapshotChanged, nil),
				Failure: &idempotency.Failure{Code: CodeDiffSnapshotChanged},
			}, nil
		}
	}

	binding := receiptBindingFromDiff(diff, operation, cmd.DesiredPayloadHash, namespaceRevisions)
	issued, err := s.receipts.IssueTx(ctx, tx, binding)
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			// A known contract rejection before any domain write: record the
			// failure outcome so a retry replays it (ADR-0011 section 4).
			return idempotency.Outcome{
				Status:  receiptErr.Status,
				Summary: buildSummary("diff", boundResourceID("diff", application.Slug+"/"+cmd.SourceEnvironmentSlug+"/"+cmd.TargetEnvironmentSlug), receiptErr.Code, nil),
				Failure: &idempotency.Failure{Code: receiptErr.Code},
			}, nil
		}
		return idempotency.Outcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return idempotency.Outcome{}, newError(500, CodeInternalError, fmt.Errorf("commit preview snapshot: %w", err))
	}
	captured.diff = diff
	captured.issued = issued
	return idempotency.Outcome{
		Status:          200,
		Summary:         buildPreviewSummary(diff, issued),
		ReceiptRedacted: true,
	}, nil
}

// previewRecordedFailure converts one known service rejection inside the
// issuance handler into a recorded failure outcome (nil error), or returns
// the error unchanged when it is not a classified *Error (infrastructure
// failures follow recovery instead of being recorded).
func previewRecordedFailure(err error) (idempotency.Outcome, error) {
	var svcErr *Error
	if errors.As(err, &svcErr) && svcErr.Status >= 400 && svcErr.Status < 500 {
		return idempotency.Outcome{
			Status:  svcErr.Status,
			Summary: buildSummary("diff", "", svcErr.Code, nil),
			Failure: &idempotency.Failure{Code: svcErr.Code},
		}, nil
	}
	return idempotency.Outcome{}, err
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

// PreviewDiff computes the directional source → target diff of two distinct
// environments of one application over ONE snapshot and issues an opaque
// preview receipt binding the result (P4-003, DFF-004, API-008).
//
// Processing order: grant-independent validation (validatePreviewDiffCommand)
// → application resolution → authorization (content.read at WHOLE-ENVIRONMENT
// scope on BOTH sides, fail-closed — a denied preview writes no receipt row
// and is never recorded) → the API-008 idempotent execution
// (runPreviewIssuance inside the primitive's single-flight leader call). The
// primitive validates the ULID key, checks expiry (410) before lookup,
// single-flights concurrent same-key callers, replays the original status and
// bounded summary for a completed record BEFORE any stale check, and returns
// 409 on a payload-hash mismatch.
//
// The command operation selects the receipt's EXACT bound operation (P4-003
// ruling, ADR-0053): empty or OperationDiffPreview issues a diff-review
// receipt; OperationApplyCopy issues a copy-preview receipt binding the
// applyPreviousCopy operation it authorizes. OperationApplyExactReplace is
// rejected (P4-007 scope); preview request operationIds and unknown
// operations are rejected.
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
	previewOperation, route, path := previewRequestIdentity(cmd, operation)
	payloadHash, err := previewPayloadHash(cmd, operation, previewOperation, route, path, applicationScope)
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

	var captured previewIssuance
	result, err := s.idem.Do(ctx, request, func(handlerCtx context.Context) (idempotency.Outcome, error) {
		return s.runPreviewIssuance(handlerCtx, application, cmd, operation, &captured)
	})
	if err != nil {
		return PreviewDiffResult{}, mapIdempotencyError(err)
	}

	meta := MutationRecordMeta{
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
			Record:          meta,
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
			Record:    meta,
		}, nil
	}

	// Committed first execution: derive the details page from the captured
	// one-snapshot diff (pure slicing over the same sorted details the
	// P4-002 presentation pages).
	pageSize, err := validateDiffPageLimit(cmd.Limit)
	if err != nil {
		return PreviewDiffResult{}, err // unreachable: validated upfront
	}
	var position *diffCursor
	if cmd.Cursor != "" {
		decoded, err := decodeDiffCursor(cmd.Cursor)
		if err != nil {
			return PreviewDiffResult{}, err // unreachable: validated upfront and fingerprint-checked in the handler
		}
		position = &decoded
	}
	details, nextCursor, err := paginateDiffValues(captured.diff, position, pageSize)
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
		Record:     meta,
	}, nil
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
// P4-003 fix-round ruling 5: the transaction is REQUIRED — the entire
// check/consume sequence runs through it, so the consumption mark commits
// atomically with the apply's domain mutation and a concurrent consumer is
// serialized by the database. A nil tx is rejected loudly by the receipts
// primitive; use CheckPreviewReceipt for a read-only, non-authorizing
// preflight that never consumes.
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
// mutation (P4-003 fix-round ruling 5). It exists for preflight/inspection
// callers — staleness assertions, administrative inspection — that must not
// burn the receipt; only ValidatePreviewReceipt inside the apply transaction
// consumes the receipt and authorizes the flow.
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
