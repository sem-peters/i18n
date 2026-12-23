package translationapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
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
	// authorized diff computation and stays inside the service).
	if paged {
		if err := translations.ValidateDiffCursor(cursor, kind, cmd); err != nil {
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
