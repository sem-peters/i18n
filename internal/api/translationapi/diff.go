package translationapi

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/translations"
)

// P4-002 diff presentation handlers (DFF-002, API-001): the wire surface for
// the four directional-diff read presentations — GET diffSummary, GET
// diffValues, GET diffKeys, and GET diffExport. The handlers mount the
// internal/translations presentation reads (diff_present.go) behind the
// reqscope fail-closed gates and render the canonical response documents.
//
// # One snapshot revision on the wire
//
// Every 200 response carries the same snapshot identity — sourceVector,
// targetVector, and changeSetHash — so a client can verify that the
// summary, the detail pages, the key pages, and the full export it consumed
// all describe ONE database state (the P4-001 one-transaction read).
// Paginated responses additionally carry an opaque nextCursor that binds
// the exact query (kind, application, source, target) and a snapshot
// fingerprint over the revision vectors plus the change-set hash; a cursor
// presented after any content or structure change on either side is
// rejected 409 revision_conflict (the service's diff_snapshot_changed,
// mapped onto the ALREADY-REGISTERED registry code — no new contract code),
// and the client restarts from the first page. Pages from two database
// states are therefore never mixed into one review.
//
// # Wire shapes
//
// All four presentations are canonical JSON (canonical.JSONMediaType) with
// schemaVersion 1 and a kind field:
//
//   - diff-summary: identity, locales, namespaces, the counts object, and
//     the snapshot identity.
//   - diff-value-page / diff-key-page: identity, the items page, nextCursor
//     (null on the last page), and the snapshot identity. A value detail
//     encodes each side's cell state exactly like the snapshot-v1 values
//     encoding and the change-set hash document: a present value (including
//     the empty string) is its text, a missing value is null — missing
//     versus empty stays distinct on the wire (DOM-009, DFF-002).
//   - diff-export: the complete document — identity, locales, namespaces,
//     counts, every value detail, every key summary, and the snapshot
//     identity.
//
// Authorization follows the P4-001 diff rule through the reqscope compound
// gate (AuthorizeRequest with the authz.ActionDiff template): content.read
// at WHOLE-ENVIRONMENT scope on BOTH sides, fail-closed — a caller holding
// read on only one side is denied 403, never silently narrowed to the
// granted side, and namespace-scoped grants never satisfy a
// whole-environment scope. Denial is 403 (a direct fetch, AUTH-009), never
// the anti-enumeration 404.
//
// All input validation — the path slug, the closed query set (source,
// target, and on the paged routes limit/cursor), slug shapes, the DFF-001
// distinctness rule, the limit range, and the cursor shape plus query
// binding — runs BEFORE any gate so malformed input answers 400
// validation_failed for every caller (the grant-independent error contract
// of ADR-0030 round-1 F1). The cursor's snapshot-fingerprint half is
// checked only inside the authorized service call: a staleness answer must
// never be reachable before authorization.

// diffQueryParams is the closed query-parameter set of the two unpaged
// presentations (summary, export): exactly source and target, both
// required.
var diffQueryParams = map[string]bool{
	"source": true, "target": true,
}

// diffPageQueryParams is the closed query-parameter set of the two paged
// presentations (values, keys): source, target, plus limit and cursor.
var diffPageQueryParams = map[string]bool{
	"source": true, "target": true, "limit": true, "cursor": true,
}

// diffRequest is the validated, resolved, and authorized target of one diff
// presentation request. The command fields are populated by parseDiffQuery;
// application, actor, and ctx are populated by resolveAndAuthorizeDiff.
type diffRequest struct {
	cmd         translations.DiffCommand
	application domain.Application
	actor       translations.Actor
	ctx         context.Context // carries the resolved application (the P2-009 round-1 F5 carrier)
}

// parseDiffQuery extracts and validates the closed query set of one diff
// presentation (grant-independent 400 before any gate). source and target
// are required singleton non-empty valid environment slugs and must be
// distinct (DFF-001: an identical pair is a malformed request, never a
// silently empty diff). On the paged routes limit must parse as an integer
// inside 0..MaxDiffPageSize and the cursor must pass the service's exported
// shape-plus-query-binding validation. Unknown parameters, repeated
// singletons, and present-but-empty values are rejected (the closed query
// schema, API-006 — the P2-009 round-1 list-cells pattern).
func (h *Handler) parseDiffQuery(w http.ResponseWriter, r *http.Request, paged bool, kind string) (translations.DiffCommand, string, int, bool) {
	allowed := diffQueryParams
	if paged {
		allowed = diffPageQueryParams
	}
	query := r.URL.Query()
	for name, values := range query {
		if !allowed[name] || len(values) > 1 || values[0] == "" {
			h.writeValidationError(w)
			return translations.DiffCommand{}, "", 0, false
		}
	}
	cmd := translations.DiffCommand{
		ApplicationSlug:       r.PathValue("applicationSlug"),
		SourceEnvironmentSlug: query.Get("source"),
		TargetEnvironmentSlug: query.Get("target"),
	}
	if domain.ValidateSlug(cmd.ApplicationSlug) != nil ||
		domain.ValidateSlug(cmd.SourceEnvironmentSlug) != nil ||
		domain.ValidateSlug(cmd.TargetEnvironmentSlug) != nil ||
		cmd.SourceEnvironmentSlug == cmd.TargetEnvironmentSlug {
		h.writeValidationError(w)
		return translations.DiffCommand{}, "", 0, false
	}
	cursor := query.Get("cursor")
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > translations.MaxDiffPageSize {
			h.writeValidationError(w)
			return translations.DiffCommand{}, "", 0, false
		}
		limit = parsed
	}
	// Grant-independent cursor validation BEFORE the gate (shape and
	// query binding only — the snapshot-fingerprint check needs the
	// authorized diff computation and stays inside the service). The
	// P4-002 routes are the receipt-less family (ruling D-3): they pass
	// no receipt token, so a cursor carrying a receipt binding is
	// rejected here, before authorization.
	if paged {
		if err := translations.ValidateDiffCursor(cursor, kind, cmd, ""); err != nil {
			h.writeValidationError(w)
			return translations.DiffCommand{}, "", 0, false
		}
	}
	return cmd, cursor, limit, true
}

// resolveAndAuthorizeDiff resolves the application and authorizes the diff
// through the reqscope compound gate: one authz.ActionDiff decision
// requiring content.read at whole-environment scope on BOTH the source and
// the target (fail-closed, never narrowed; denial is 403 per AUTH-009's
// direct-fetch rule). It then completes the request scope exactly like
// bindActor: the authenticated subject every gate already established and
// the resolved-application carrier, so the service skips its duplicate
// BySlug read. On failure the contract response is already written.
func (h *Handler) resolveAndAuthorizeDiff(w http.ResponseWriter, r *http.Request, req *diffRequest) bool {
	application, ok := h.enforcer.ResolveApplication(w, r, req.cmd.ApplicationSlug)
	if !ok {
		return false
	}
	req.application = application
	if !h.enforcer.AuthorizeRequest(w, r, authz.Request{
		Action:            authz.ActionDiff,
		ApplicationID:     application.ID,
		Environment:       req.cmd.TargetEnvironmentSlug,
		SourceEnvironment: req.cmd.SourceEnvironmentSlug,
	}) {
		return false
	}
	subject, ok := reqscope.SubjectFromContext(r.Context())
	if !ok {
		// Defense in depth: every gate already refused a request with no
		// identity, so this must never fire after a passed gate.
		h.errors.write(w, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired,
			"authentication is required", false, 0)
		return false
	}
	req.actor = translations.Actor{Subject: subject}
	req.ctx = translations.WithResolvedApplication(r.Context(), application)
	return true
}

// writeDiffSnapshotIdentity adds the snapshot identity fields shared by
// every diff presentation envelope: both sides' revision vectors and the
// deterministic change-set hash of the one snapshot all four presentations
// share.
func writeDiffSnapshotIdentity(envelope map[string]any, sourceVector, targetVector canonical.RevisionVector, changeSetHash string) {
	envelope["sourceVector"] = diffVectorObject(sourceVector)
	envelope["targetVector"] = diffVectorObject(targetVector)
	envelope["changeSetHash"] = changeSetHash
}

// diffVectorObject renders one side's revision vector.
func diffVectorObject(vector canonical.RevisionVector) map[string]any {
	return map[string]any{
		"contentRevision":     vector.ContentRevision,
		"structureRevision":   vector.StructureRevision,
		"exportStructureHash": vector.ExportStructureHash,
	}
}

// diffValueStateWire encodes one side's cell state exactly like the
// snapshot-v1 values encoding and the P4-001 change-set hash document: a
// present value (including the empty string) is its text, a missing value
// is null — missing versus empty stays distinct on the wire (DOM-009).
func diffValueStateWire(state domain.DiffValueState) any {
	if state.Present {
		return state.Text
	}
	return nil
}

// diffValueDetailObject renders one value-level delta detail.
func diffValueDetailObject(detail domain.DiffValueDetail) map[string]any {
	return map[string]any{
		"namespace": detail.NamespaceSlug,
		"key":       detail.Key,
		"locale":    detail.Locale,
		"change":    string(detail.Change),
		"source":    diffValueStateWire(detail.Source),
		"target":    diffValueStateWire(detail.Target),
	}
}

// diffKeySummaryObject renders one key-level summary.
func diffKeySummaryObject(summary domain.DiffKeySummary) map[string]any {
	return map[string]any{
		"namespace":       summary.NamespaceSlug,
		"key":             summary.Key,
		"change":          string(summary.Change),
		"createdValues":   summary.CreatedValues,
		"modifiedValues":  summary.ModifiedValues,
		"deletedValues":   summary.DeletedValues,
		"missingValues":   summary.MissingValues,
		"unchangedValues": summary.UnchangedValues,
	}
}

// diffCountsObject renders the aggregate change-count vocabulary.
func diffCountsObject(result domain.DiffResult) map[string]any {
	return map[string]any{
		"createdKeys":     result.CreatedKeys,
		"modifiedKeys":    result.ModifiedKeys,
		"deletedKeys":     result.DeletedKeys,
		"unchangedKeys":   result.UnchangedKeys,
		"createdValues":   result.CreatedValues,
		"modifiedValues":  result.ModifiedValues,
		"deletedValues":   result.DeletedValues,
		"missingValues":   result.MissingValues,
		"unchangedValues": result.UnchangedValues,
	}
}

// handleDiffSummary serves GET on RouteDiffSummary: the aggregate change
// counts of one directional diff under its snapshot identity.
func (h *Handler) handleDiffSummary(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoRequestBody(w, r) {
		return
	}
	cmd, _, _, ok := h.parseDiffQuery(w, r, false, "")
	if !ok {
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	summary, err := h.service.DiffSummary(req.ctx, req.actor, cmd)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	envelope := map[string]any{
		"schemaVersion": 1,
		"kind":          "diff-summary",
		"application":   summary.Application,
		"source":        summary.SourceEnvironment,
		"target":        summary.TargetEnvironment,
		"locales":       summary.Locales,
		"namespaces":    summary.Namespaces,
		"counts": map[string]any{
			"createdKeys":     summary.CreatedKeys,
			"modifiedKeys":    summary.ModifiedKeys,
			"deletedKeys":     summary.DeletedKeys,
			"unchangedKeys":   summary.UnchangedKeys,
			"createdValues":   summary.CreatedValues,
			"modifiedValues":  summary.ModifiedValues,
			"deletedValues":   summary.DeletedValues,
			"missingValues":   summary.MissingValues,
			"unchangedValues": summary.UnchangedValues,
		},
	}
	writeDiffSnapshotIdentity(envelope, summary.SourceVector, summary.TargetVector, summary.ChangeSetHash)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// handleDiffValues serves GET on RouteDiffValues: one deterministic keyset
// page of the value-level delta details under the shared snapshot identity.
func (h *Handler) handleDiffValues(w http.ResponseWriter, r *http.Request) {
	h.handleDiffPage(w, r, translations.DiffKindValues)
}

// handleDiffKeys serves GET on RouteDiffKeys: one deterministic keyset page
// of the key-level summaries under the shared snapshot identity.
func (h *Handler) handleDiffKeys(w http.ResponseWriter, r *http.Request) {
	h.handleDiffPage(w, r, translations.DiffKindKeys)
}

// handleDiffPage runs one paged diff presentation request end to end. kind
// selects the presentation (DiffKindValues or DiffKindKeys).
func (h *Handler) handleDiffPage(w http.ResponseWriter, r *http.Request, kind string) {
	if !h.requireNoRequestBody(w, r) {
		return
	}
	cmd, cursor, limit, ok := h.parseDiffQuery(w, r, true, kind)
	if !ok {
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	if kind == translations.DiffKindValues {
		page, err := h.service.DiffValues(req.ctx, req.actor, cmd, cursor, limit)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		items := make([]any, 0, len(page.Values))
		for _, detail := range page.Values {
			items = append(items, diffValueDetailObject(detail))
		}
		var nextCursor any
		if page.NextCursor != "" {
			nextCursor = page.NextCursor
		}
		envelope := map[string]any{
			"schemaVersion": 1,
			"kind":          "diff-value-page",
			"application":   cmd.ApplicationSlug,
			"source":        cmd.SourceEnvironmentSlug,
			"target":        cmd.TargetEnvironmentSlug,
			"items":         items,
			"nextCursor":    nextCursor,
		}
		writeDiffSnapshotIdentity(envelope, page.SourceVector, page.TargetVector, page.ChangeSetHash)
		h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
		return
	}
	page, err := h.service.DiffKeys(req.ctx, req.actor, cmd, cursor, limit)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(page.Keys))
	for _, summary := range page.Keys {
		items = append(items, diffKeySummaryObject(summary))
	}
	var nextCursor any
	if page.NextCursor != "" {
		nextCursor = page.NextCursor
	}
	envelope := map[string]any{
		"schemaVersion": 1,
		"kind":          "diff-key-page",
		"application":   cmd.ApplicationSlug,
		"source":        cmd.SourceEnvironmentSlug,
		"target":        cmd.TargetEnvironmentSlug,
		"items":         items,
		"nextCursor":    nextCursor,
	}
	writeDiffSnapshotIdentity(envelope, page.SourceVector, page.TargetVector, page.ChangeSetHash)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// handleDiffExport serves GET on RouteDiffExport: the complete diff
// document of one snapshot — counts, every value-level detail, and every
// key-level summary — under the shared snapshot identity.
func (h *Handler) handleDiffExport(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoRequestBody(w, r) {
		return
	}
	cmd, _, _, ok := h.parseDiffQuery(w, r, false, "")
	if !ok {
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	export, err := h.service.DiffExport(req.ctx, req.actor, cmd)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	diff := export.Diff
	values := make([]any, 0, len(diff.Result.Values))
	for _, detail := range diff.Result.Values {
		values = append(values, diffValueDetailObject(detail))
	}
	keys := make([]any, 0, len(diff.Result.Keys))
	for _, summary := range diff.Result.Keys {
		keys = append(keys, diffKeySummaryObject(summary))
	}
	envelope := map[string]any{
		"schemaVersion": 1,
		"kind":          "diff-export",
		"application":   diff.Application,
		"source":        diff.SourceEnvironment,
		"target":        diff.TargetEnvironment,
		"locales":       diff.Locales,
		"namespaces":    diff.Namespaces,
		"counts":        diffCountsObject(diff.Result),
		"values":        values,
		"keys":          keys,
	}
	writeDiffSnapshotIdentity(envelope, diff.SourceVector, diff.TargetVector, diff.ChangeSetHash)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// ---- P4-003 diff preview and receipt-bound review session (ADR-0053) ----

// previewQueryParams is the closed query-parameter set of the diff-preview
// route: exactly the registered limit, cursor, and order parameters.
var previewQueryParams = map[string]bool{
	"limit": true, "cursor": true, "order": true,
}

// reviewPageQueryParams is the closed query-parameter set of the
// receipt-bound review page routes (R-F): the ordered pair, the optional
// namespace filter, and the registered pagination parameters.
var reviewPageQueryParams = map[string]bool{
	"source": true, "target": true, "namespaceSlug": true, "limit": true, "cursor": true, "order": true,
}

// reviewExportQueryParams is the closed query-parameter set of the
// receipt-bound full export route (R-F): the ordered pair and the optional
// namespace filter.
var reviewExportQueryParams = map[string]bool{
	"source": true, "target": true, "namespaceSlug": true,
}

// maxPreviewBodyBytes bounds the diff-preview request body (the registered
// DiffPreviewRequest shape is a small flat object).
const maxPreviewBodyBytes = 4096

// diffPreviewBody is the strictly decoded registered DiffPreviewRequest body.
type diffPreviewBody struct {
	sourceEnvironmentSlug string
	targetEnvironmentSlug string
	sourceContentRevision string
	targetContentRevision string
	structureRevision     string
	namespaceSlug         string
}

// strictDecodeDiffPreviewRequest strictly parses and schema-validates the
// registered DiffPreviewRequest body (coordinator ruling R-D, recorded in
// ADR-0053) BEFORE any gate and before the idempotency lookup.
// canonical.Parse applies the strict UTF-8/JSON syntax, duplicate-object-
// name, surrogate, and safe-number checks (the x-api008-ordinary-json rule
// of api/openapi/v1/openapi.json: "Duplicate object names, unknown fields,
// invalid UTF-8 or surrogates, floating-point/exponent/negative-zero/unsafe
// numbers, and repeated singleton query parameters are rejected before
// idempotency lookup"), and the schema validation below enforces the
// registered DiffPreviewRequest contract — additionalProperties:false
// (unknown fields rejected), every field a string, the registered-REQUIRED
// fields present, non-empty, and revision-shaped (coordinator ruling R-G),
// and the optional namespaceSlug's registered minLength:1 (an explicitly
// present empty string is schema-invalid and rejected — ruling D-2). Every rejection is the registered 400
// validation_failed, grant-independent.
func strictDecodeDiffPreviewRequest(raw []byte) (diffPreviewBody, bool) {
	value, err := canonical.Parse(raw)
	if err != nil {
		return diffPreviewBody{}, false
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return diffPreviewBody{}, false
	}
	var body diffPreviewBody
	for name, field := range object {
		text, ok := field.(string)
		if !ok {
			// Every registered field is a string; numbers, booleans, nulls,
			// arrays, and nested objects are schema-invalid.
			return diffPreviewBody{}, false
		}
		switch name {
		case "sourceEnvironmentSlug":
			body.sourceEnvironmentSlug = text
		case "targetEnvironmentSlug":
			body.targetEnvironmentSlug = text
		case "sourceContentRevision":
			body.sourceContentRevision = text
		case "targetContentRevision":
			body.targetContentRevision = text
		case "structureRevision":
			body.structureRevision = text
		case "namespaceSlug":
			// The registered DiffPreviewRequest declares namespaceSlug with
			// minLength:1 — an EXPLICITLY present empty string is
			// schema-invalid and rejected here (coordinator ruling D-2,
			// recorded in ADR-0053), before the idempotency lookup, exactly
			// like the required-field rejections. An ABSENT namespaceSlug
			// remains valid (the optional filter). This also keeps the
			// payload hash honest: no accepted field is dropped, because
			// every accepted namespaceSlug value is non-empty and therefore
			// hashed.
			if text == "" {
				return diffPreviewBody{}, false
			}
			body.namespaceSlug = text
		default:
			// additionalProperties: false — unknown fields are rejected.
			return diffPreviewBody{}, false
		}
	}
	// R-G: the registered-required fields are REQUIRED on the wire.
	if body.sourceEnvironmentSlug == "" || body.targetEnvironmentSlug == "" ||
		body.sourceContentRevision == "" || body.targetContentRevision == "" ||
		body.structureRevision == "" {
		return diffPreviewBody{}, false
	}
	for _, revision := range []string{body.sourceContentRevision, body.targetContentRevision, body.structureRevision} {
		if len(revision) > 20 || !revisionPattern.MatchString(revision) {
			return diffPreviewBody{}, false
		}
	}
	return body, true
}

// diffChangeTypeWire maps the domain taxonomy classification onto the
// registered DiffDetail/DiffValueChange changeType enum (R-G).
func diffChangeTypeWire(change domain.DiffChange) string {
	switch change {
	case domain.DiffCreated:
		return "creation"
	case domain.DiffDeleted:
		return "deletion"
	case domain.DiffModified:
		return "modification"
	default:
		return "unchanged"
	}
}

// diffSummaryWire renders the registered DiffSummary shape (R-G): the
// key-level taxonomy counts under the registered field names — creations,
// deletions, modifications, unchanged (additionalProperties:false respected:
// exactly these four fields).
func diffSummaryWire(result domain.DiffResult) map[string]any {
	return map[string]any{
		"creations":     result.CreatedKeys,
		"deletions":     result.DeletedKeys,
		"modifications": result.ModifiedKeys,
		"unchanged":     result.UnchangedKeys,
	}
}

// diffValueRevisionWire renders one side's registered DiffValueChange
// revision field (R-G): the per-value revision decimal string when the side
// is present, null when the cell is missing (missing versus empty stays
// distinct, DOM-009).
func diffValueRevisionWire(revisions map[string]string, detail domain.DiffValueDetail, state domain.DiffValueState) any {
	if !state.Present {
		return nil
	}
	if revision, ok := revisions[translations.ValueRevisionCellKey(detail.NamespaceSlug, detail.Key, detail.Locale)]; ok {
		return revision
	}
	return nil
}

// diffDetailsWire groups one page of value-level delta cells into the
// registered DiffDetail shape (R-G): one entry per key carrying its
// namespaceSlug, translationKey, key-level changeType, and its value changes
// under the registered DiffValueChange field names. Cells of one key that
// span a page boundary appear in each page's group; the client reassembles
// them by (namespaceSlug, translationKey).
func diffDetailsWire(diff translations.EnvironmentDiff, details []domain.DiffValueDetail) []any {
	keyChange := make(map[string]domain.DiffChange, len(diff.Result.Keys))
	for _, summary := range diff.Result.Keys {
		keyChange[summary.NamespaceSlug+"\x00"+summary.Key] = summary.Change
	}
	out := make([]any, 0, len(details))
	for i := 0; i < len(details); {
		j := i
		for j < len(details) && details[j].NamespaceSlug == details[i].NamespaceSlug && details[j].Key == details[i].Key {
			j++
		}
		values := make([]any, 0, j-i)
		for _, detail := range details[i:j] {
			values = append(values, map[string]any{
				"locale":              detail.Locale,
				"changeType":          diffChangeTypeWire(detail.Change),
				"sourceValue":         diffValueStateWire(detail.Source),
				"targetValue":         diffValueStateWire(detail.Target),
				"sourceValueRevision": diffValueRevisionWire(diff.SourceValueRevisions, detail, detail.Source),
				"targetValueRevision": diffValueRevisionWire(diff.TargetValueRevisions, detail, detail.Target),
			})
		}
		namespace, key := details[i].NamespaceSlug, details[i].Key
		out = append(out, map[string]any{
			"namespaceSlug":  namespace,
			"translationKey": key,
			"changeType":     diffChangeTypeWire(keyChange[namespace+"\x00"+key]),
			"values":         values,
		})
		i = j
	}
	return out
}

// diffReviewKeySummaryWire renders one key-level summary under the
// registered review key-summary field names (R-G/R-F).
func diffReviewKeySummaryWire(summary domain.DiffKeySummary) map[string]any {
	return map[string]any{
		"namespaceSlug":   summary.NamespaceSlug,
		"translationKey":  summary.Key,
		"changeType":      diffChangeTypeWire(summary.Change),
		"createdValues":   summary.CreatedValues,
		"modifiedValues":  summary.ModifiedValues,
		"deletedValues":   summary.DeletedValues,
		"missingValues":   summary.MissingValues,
		"unchangedValues": summary.UnchangedValues,
	}
}

// acquirePreviewControls runs the R-O (SEC-004) overload gates shared by the
// preview route and the receipt-bound review routes: the P3-008 export
// concurrency semaphore is acquired FIRST (before validation) so a saturated
// server sheds load immediately with 503 overloaded + Retry-After, and the
// configured export timeout bounds the whole handler invocation. It returns
// the (possibly deadline-bound) request and a release function.
func (h *Handler) acquirePreviewControls(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	return h.acquireOverloadControls(w, r, true)
}

// acquireApplyControls runs the overload gates of the copy-apply write
// mutation: the SAME concurrency semaphore and (separately) the same
// per-subject rate bucket as the preview routes, but WITHOUT the export
// timeout component (coordinator ruling O-1, recorded in ADR-0055 §24): a
// read-calibrated timeout can cancel a long write apply mid-transaction.
// An apply-specific timeout, if ever desired, must be separately configured
// with a default accommodating the DFF-006 budget (>= 10s wall) — simplest:
// no apply timeout by default.
func (h *Handler) acquireApplyControls(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	return h.acquireOverloadControls(w, r, false)
}

// acquireOverloadControls is the shared semaphore gate; withTimeout selects
// whether the configured export timeout also bounds the invocation (true for
// the read-heavy preview/review routes, false for the copy-apply write).
func (h *Handler) acquireOverloadControls(w http.ResponseWriter, r *http.Request, withTimeout bool) (*http.Request, func(), bool) {
	if h.exportSemaphore != nil {
		if !h.exportSemaphore.Acquire() {
			h.errors.write(w, http.StatusServiceUnavailable, CodeOverloaded, staticMessage(CodeOverloaded), true, h.effectiveRetryAfterSeconds())
			return r, func() {}, false
		}
	}
	release := func() {
		if h.exportSemaphore != nil {
			h.exportSemaphore.Release()
		}
	}
	if withTimeout && h.exportTimeout > 0 {
		ctx, cancel := h.exportTimeoutCtx(r.Context())
		return r.WithContext(ctx), func() { cancel(); release() }, true
	}
	return r, release, true
}

// checkPreviewRateLimit runs the R-O per-subject rate bucket after
// authorization (the subject is only known then) and before any storage
// access; an exhausted bucket answers 429 rate_limited + Retry-After.
func (h *Handler) checkPreviewRateLimit(w http.ResponseWriter, actor translations.Actor) bool {
	if h.exportRateLimit != nil {
		if !h.exportRateLimit.Allow(actor.Subject.String()) {
			h.errors.write(w, http.StatusTooManyRequests, CodeRateLimited, staticMessage(CodeRateLimited), true, h.effectiveRetryAfterSeconds())
			return false
		}
	}
	return true
}

// handleDiffPreview serves POST on RouteDiffPreview (OpenAPI operationId
// previewDiff): the idempotency-integrated preview issuance that returns the
// summary counts, the first paginated page of value-level details, and the
// opaque receipt under ONE snapshot identity (DFF-004, API-008).
//
// All input validation — the closed query set, the media type, the bounded
// STRICT body decode (R-D: duplicate names, invalid UTF-8, surrogates,
// unknown fields, and missing/empty required revision fields are rejected
// before the idempotency lookup), the slug shapes, the DFF-001 distinctness
// rule, the revision shapes, the order value, and the cursor shape plus query
// binding (R-N: BEFORE authorization) — runs before any gate so malformed
// input answers 400 validation_failed for every caller (ADR-0030 round-1 F1).
// Authorization is the diff gate (content.read at whole-environment scope on
// BOTH sides, fail-closed). The wire answer follows the registered
// DiffPreview response contract (R-G): a committed first execution renders
// the diff-preview document with the registered DiffSummary/DiffDetail
// shapes; a completed replay renders the idempotent-replay-v1 envelope with
// the original status and the bounded non-secret summary — never the raw
// receipt token; a recorded first-execution failure renders the structured
// error envelope with Idempotency-Replayed: false. A cursor continuation
// REQUIREs the X-I18N-Receipt capability of the review session (R-F).
func (h *Handler) handleDiffPreview(w http.ResponseWriter, r *http.Request) {
	var ok bool
	r, release, ok := h.acquirePreviewControls(w, r)
	if !ok {
		return
	}
	defer release()
	query := r.URL.Query()
	for name, values := range query {
		if !previewQueryParams[name] || len(values) > 1 || values[0] == "" {
			h.writeValidationError(w)
			return
		}
	}
	limit := 0
	limitSet := false
	limitRaw := ""
	if raw := query.Get("limit"); raw != "" {
		limitSet = true
		// m3: keep the EXACT wire spelling — the registered envelope
		// algorithm hashes target.query as exact string values, so
		// ?limit=007 and ?limit=7 must produce different payload hashes.
		limitRaw = raw
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > translations.MaxDiffPageSize {
			h.writeValidationError(w)
			return
		}
		limit = parsed
	}
	order := query.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		h.writeValidationError(w)
		return
	}
	cursor := query.Get("cursor")

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		h.errors.write(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, staticMessage(CodeUnsupportedMediaType), false, 0)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPreviewBodyBytes+1))
	if err != nil {
		h.writeValidationError(w)
		return
	}
	if len(raw) > maxPreviewBodyBytes {
		// m2: a wire body over its size limit is the registered 413
		// payload_too_large — the same mapping the single-value and
		// bulk-upsert body limits use — not 400 validation_failed.
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return
	}
	// R-D: strict decode and schema validation BEFORE any gate and before
	// the idempotency lookup.
	body, ok := strictDecodeDiffPreviewRequest(raw)
	if !ok {
		h.writeValidationError(w)
		return
	}
	if domain.ValidateSlug(r.PathValue("applicationSlug")) != nil ||
		domain.ValidateSlug(body.sourceEnvironmentSlug) != nil ||
		domain.ValidateSlug(body.targetEnvironmentSlug) != nil ||
		body.sourceEnvironmentSlug == body.targetEnvironmentSlug {
		h.writeValidationError(w)
		return
	}
	if body.namespaceSlug != "" && domain.ValidateSlug(body.namespaceSlug) != nil {
		h.writeValidationError(w)
		return
	}
	cmd := translations.DiffCommand{
		ApplicationSlug:       r.PathValue("applicationSlug"),
		SourceEnvironmentSlug: body.sourceEnvironmentSlug,
		TargetEnvironmentSlug: body.targetEnvironmentSlug,
		NamespaceSlug:         body.namespaceSlug,
		Order:                 order,
	}
	// R-N: cursor validation BEFORE authorization — a malformed or foreign
	// cursor answers 400 for every caller, never a grant-dependent 403/404.
	// The preview route is receipt-bound family (ruling D-3): the presented
	// X-I18N-Receipt selects the family rule — a cursor continuation must
	// bind that exact receipt, and a receipt-bound cursor presented without
	// the header is rejected here grant-independently.
	if err := translations.ValidateDiffCursor(cursor, translations.DiffKindValues, cmd, r.Header.Get("X-I18N-Receipt")); err != nil {
		h.writeValidationError(w)
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	// R-O: per-subject rate limit after authorization, before storage access.
	if !h.checkPreviewRateLimit(w, req.actor) {
		return
	}
	result, err := h.service.PreviewDiff(req.ctx, req.actor, translations.PreviewDiffCommand{
		ApplicationSlug:               cmd.ApplicationSlug,
		SourceEnvironmentSlug:         cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug:         cmd.TargetEnvironmentSlug,
		NamespaceSlug:                 body.namespaceSlug,
		Order:                         order,
		IdempotencyKey:                r.Header.Get("Idempotency-Key"),
		ExpectedSourceContentRevision: body.sourceContentRevision,
		ExpectedTargetContentRevision: body.targetContentRevision,
		ExpectedStructureRevision:     body.structureRevision,
		Limit:                         limit,
		LimitSet:                      limitSet,
		LimitRaw:                      limitRaw,
		Cursor:                        cursor,
		ReceiptToken:                  r.Header.Get("X-I18N-Receipt"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writePreviewOutcome(w, result)
}

// writePreviewOutcome renders one preview outcome per the registered
// DiffPreview response contract (R-G: the registered DiffSummary/DiffDetail
// shapes; first execution, recorded failure, or replay).
func (h *Handler) writePreviewOutcome(w http.ResponseWriter, result translations.PreviewDiffResult) {
	if result.Replayed {
		h.writePreviewReplayEnvelope(w, result)
		return
	}
	if result.Status >= 400 {
		// A recorded first-execution failure: the structured error envelope
		// with the mapped contract code and Idempotency-Replayed: false.
		ce := mapServiceCode(result.Code)
		setReplayHeaders(w, false, result.Record)
		h.errors.write(w, result.Status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds)
		return
	}
	diff := result.Diff
	var nextCursor any
	if result.NextCursor != "" {
		nextCursor = result.NextCursor
	}
	envelope := map[string]any{
		"schemaVersion":         1,
		"kind":                  "diff-preview",
		"receipt":               result.Receipt.Token,
		"issuedAt":              formatAPITimestamp(result.Receipt.Record.IssuedAt),
		"expiresAt":             formatAPITimestamp(result.Receipt.Record.ExpiresAt),
		"validitySeconds":       int(receipts.Validity / time.Second),
		"sourceContentRevision": diff.SourceVector.ContentRevision,
		"targetContentRevision": diff.TargetVector.ContentRevision,
		"structureRevision":     diff.TargetVector.StructureRevision,
		"changeSetHash":         diff.ChangeSetHash,
		"summary":               diffSummaryWire(diff.Result),
		"details":               diffDetailsWire(diff, result.Details),
		"nextCursor":            nextCursor,
	}
	setReplayHeaders(w, false, result.Record)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// writePreviewReplayEnvelope renders the idempotent-replay-v1 envelope for a
// replayed preview: the original status and the byte-identical bounded
// non-secret summary — never the raw receipt token (API-008, ADR-0016).
func (h *Handler) writePreviewReplayEnvelope(w http.ResponseWriter, result translations.PreviewDiffResult) {
	summary, err := canonical.Parse(result.Summary)
	if err != nil {
		h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	completedAt := formatAPITimestamp(h.errors.now())
	if result.Record.CompletedAt != nil {
		completedAt = formatAPITimestamp(*result.Record.CompletedAt)
	}
	setReplayHeaders(w, true, result.Record)
	envelope := map[string]any{
		"schemaVersion":  1,
		"kind":           "idempotent-replay",
		"operation":      result.Operation,
		"originalStatus": result.Status,
		"summary":        summary,
		"record": map[string]any{
			"idempotencyKey": result.Record.IdempotencyKey,
			"payloadHash":    result.Record.PayloadHash,
			"completedAt":    completedAt,
			"expiresAt":      formatAPITimestamp(result.Record.ExpiresAt),
		},
		"resultExpired": false,
	}
	if result.Status >= 400 {
		failure := map[string]any{
			"code":      mapRecordedCode(result.Code),
			"retryable": result.Record.FailureRetryable,
		}
		if result.Record.FailureRetryAfter > 0 {
			failure["retryAfterSeconds"] = result.Record.FailureRetryAfter
		}
		envelope["failure"] = failure
	}
	h.errors.writeCanonicalJSON(w, result.Status, envelope)
}

// ---- receipt-bound review presentation routes (coordinator ruling R-F) ----

// parseReviewQuery extracts and validates the closed query set of one
// receipt-bound review request (grant-independent 400 before any gate): the
// ordered pair (source, target — required, distinct, valid slugs), the
// optional namespaceSlug filter, and on the page routes limit/cursor/order.
// R-N: the cursor shape plus query binding is validated here, BEFORE
// authorization.
func (h *Handler) parseReviewQuery(w http.ResponseWriter, r *http.Request, paged bool) (translations.DiffCommand, string, int, bool) {
	allowed := reviewExportQueryParams
	if paged {
		allowed = reviewPageQueryParams
	}
	query := r.URL.Query()
	for name, values := range query {
		if !allowed[name] || len(values) > 1 || values[0] == "" {
			h.writeValidationError(w)
			return translations.DiffCommand{}, "", 0, false
		}
	}
	cmd := translations.DiffCommand{
		ApplicationSlug:       r.PathValue("applicationSlug"),
		SourceEnvironmentSlug: query.Get("source"),
		TargetEnvironmentSlug: query.Get("target"),
		NamespaceSlug:         query.Get("namespaceSlug"),
		Order:                 query.Get("order"),
	}
	if domain.ValidateSlug(cmd.ApplicationSlug) != nil ||
		domain.ValidateSlug(cmd.SourceEnvironmentSlug) != nil ||
		domain.ValidateSlug(cmd.TargetEnvironmentSlug) != nil ||
		cmd.SourceEnvironmentSlug == cmd.TargetEnvironmentSlug {
		h.writeValidationError(w)
		return translations.DiffCommand{}, "", 0, false
	}
	if cmd.NamespaceSlug != "" && domain.ValidateSlug(cmd.NamespaceSlug) != nil {
		h.writeValidationError(w)
		return translations.DiffCommand{}, "", 0, false
	}
	if cmd.Order != "" && cmd.Order != "asc" && cmd.Order != "desc" {
		h.writeValidationError(w)
		return translations.DiffCommand{}, "", 0, false
	}
	cursor := query.Get("cursor")
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > translations.MaxDiffPageSize {
			h.writeValidationError(w)
			return translations.DiffCommand{}, "", 0, false
		}
		limit = parsed
	}
	return cmd, cursor, limit, true
}

// reviewRequestCommand assembles the service command of one receipt-bound
// review request, carrying the REQUIRED X-I18N-Receipt capability (R-F). The
// Operation is set EXPLICITLY to the route family's expected receipt-bound
// operation (P4-006 fix round ruling G-4, recorded in ADR-0055): the
// diffs:preview review routes expect previewDiff-bound receipts, so the
// read-only Check binding is built with previewDiff and a receipt bound to
// any other operation fails 409 receipt_stale. No copy route calls these
// review presentations — copy-preview continuations validate through the
// copy flow's own checkCopyReviewReceiptForCursor against the plan binding
// (applyPreviousCopy by construction) — so previewDiff is the only value
// this route family ever passes.
func reviewRequestCommand(cmd translations.DiffCommand, cursor string, limit int, r *http.Request) translations.PreviewReviewCommand {
	return translations.PreviewReviewCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
		NamespaceSlug:         cmd.NamespaceSlug,
		Order:                 cmd.Order,
		Limit:                 limit,
		Cursor:                cursor,
		ReceiptToken:          r.Header.Get("X-I18N-Receipt"),
		Operation:             receipts.OperationPreviewDiff,
	}
}

// writeReviewSnapshotIdentity adds the bound-snapshot identity fields shared
// by every receipt-bound review response (R-F): the revisions and change-set
// hash of the snapshot the receipt check proved current.
func writeReviewSnapshotIdentity(envelope map[string]any, diff translations.EnvironmentDiff) {
	envelope["sourceContentRevision"] = diff.SourceVector.ContentRevision
	envelope["targetContentRevision"] = diff.TargetVector.ContentRevision
	envelope["structureRevision"] = diff.TargetVector.StructureRevision
	envelope["changeSetHash"] = diff.ChangeSetHash
}

// handlePreviewDiffValues serves GET on RouteDiffPreviewValues (OpenAPI
// operationId previewDiffValues): one receipt-bound paginated page of the
// value-level delta details of the review session (R-F).
func (h *Handler) handlePreviewDiffValues(w http.ResponseWriter, r *http.Request) {
	h.handleReviewPage(w, r, translations.DiffKindValues)
}

// handlePreviewDiffKeys serves GET on RouteDiffPreviewKeys (OpenAPI
// operationId previewDiffKeys): one receipt-bound paginated page of the
// key-level summaries of the review session (R-F).
func (h *Handler) handlePreviewDiffKeys(w http.ResponseWriter, r *http.Request) {
	h.handleReviewPage(w, r, translations.DiffKindKeys)
}

// handleReviewPage runs one receipt-bound review page request end to end
// (R-F): the R-O overload controls, grant-independent validation with the
// cursor validated BEFORE authorization (R-N), the diff-gate authorization,
// the per-subject rate bucket, and the service read that REQUIREs the
// X-I18N-Receipt capability, validates it read-only via Check (enforcing the
// fixed 15-minute window — expired → 409 receipt_expired), and paginates
// within the receipt's bound snapshot (the cursor binds the receipt identity
// and expiry).
func (h *Handler) handleReviewPage(w http.ResponseWriter, r *http.Request, kind string) {
	var ok bool
	r, release, ok := h.acquirePreviewControls(w, r)
	if !ok {
		return
	}
	defer release()
	if !h.requireNoRequestBody(w, r) {
		return
	}
	cmd, cursor, limit, ok := h.parseReviewQuery(w, r, true)
	if !ok {
		return
	}
	// R-N: cursor validation BEFORE authorization. The review routes are
	// receipt-bound family (ruling D-3): a presented cursor must bind the
	// presented X-I18N-Receipt — a receipt-less P4-002 cursor or a cursor
	// issued under a different receipt is rejected here, grant-
	// independently.
	if err := translations.ValidateDiffCursor(cursor, kind, cmd, r.Header.Get("X-I18N-Receipt")); err != nil {
		h.writeValidationError(w)
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	if !h.checkPreviewRateLimit(w, req.actor) {
		return
	}
	reviewCmd := reviewRequestCommand(cmd, cursor, limit, r)
	if kind == translations.DiffKindValues {
		page, err := h.service.PreviewDiffValues(req.ctx, req.actor, reviewCmd)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		var nextCursor any
		if page.NextCursor != "" {
			nextCursor = page.NextCursor
		}
		envelope := map[string]any{
			"schemaVersion": 1,
			"kind":          "diff-preview-value-page",
			"application":   cmd.ApplicationSlug,
			"source":        cmd.SourceEnvironmentSlug,
			"target":        cmd.TargetEnvironmentSlug,
			"items":         diffDetailsWire(page.Diff, page.Values),
			"nextCursor":    nextCursor,
		}
		if cmd.NamespaceSlug != "" {
			envelope["namespaceSlug"] = cmd.NamespaceSlug
		}
		writeReviewSnapshotIdentity(envelope, page.Diff)
		h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
		return
	}
	page, err := h.service.PreviewDiffKeys(req.ctx, req.actor, reviewCmd)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(page.Keys))
	for _, summary := range page.Keys {
		items = append(items, diffReviewKeySummaryWire(summary))
	}
	var nextCursor any
	if page.NextCursor != "" {
		nextCursor = page.NextCursor
	}
	envelope := map[string]any{
		"schemaVersion": 1,
		"kind":          "diff-preview-key-page",
		"application":   cmd.ApplicationSlug,
		"source":        cmd.SourceEnvironmentSlug,
		"target":        cmd.TargetEnvironmentSlug,
		"items":         items,
		"nextCursor":    nextCursor,
	}
	if cmd.NamespaceSlug != "" {
		envelope["namespaceSlug"] = cmd.NamespaceSlug
	}
	writeReviewSnapshotIdentity(envelope, page.Diff)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// handlePreviewDiffExport serves GET on RouteDiffPreviewExport (OpenAPI
// operationId previewDiffExport): the receipt-bound FULL diff export of the
// review session (R-F) — the full-export-with-receipt presentation. The
// X-I18N-Receipt capability is REQUIRED, validated read-only via Check with
// the fixed 15-minute window enforced, and the export renders the receipt's
// bound snapshot.
func (h *Handler) handlePreviewDiffExport(w http.ResponseWriter, r *http.Request) {
	var ok bool
	r, release, ok := h.acquirePreviewControls(w, r)
	if !ok {
		return
	}
	defer release()
	if !h.requireNoRequestBody(w, r) {
		return
	}
	cmd, _, _, ok := h.parseReviewQuery(w, r, false)
	if !ok {
		return
	}
	req := &diffRequest{cmd: cmd}
	if !h.resolveAndAuthorizeDiff(w, r, req) {
		return
	}
	if !h.checkPreviewRateLimit(w, req.actor) {
		return
	}
	diff, err := h.service.PreviewDiffExport(req.ctx, req.actor, reviewRequestCommand(cmd, "", 0, r))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	keys := make([]any, 0, len(diff.Result.Keys))
	for _, summary := range diff.Result.Keys {
		keys = append(keys, diffReviewKeySummaryWire(summary))
	}
	envelope := map[string]any{
		"schemaVersion": 1,
		"kind":          "diff-preview-export",
		"application":   diff.Application,
		"source":        diff.SourceEnvironment,
		"target":        diff.TargetEnvironment,
		"locales":       diff.Locales,
		"namespaces":    diff.Namespaces,
		"summary":       diffSummaryWire(diff.Result),
		"details":       diffDetailsWire(diff, diff.Result.Values),
		"keys":          keys,
	}
	writeReviewSnapshotIdentity(envelope, diff)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}
