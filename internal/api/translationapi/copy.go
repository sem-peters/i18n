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
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/translations"
)

// P4-006 atomic copy HTTP surface (DFF-003, DFF-004, DFF-005, DFF-006,
// RT-003, API-008, AUTH-003): the wire handlers for the two registered copy
// operationIds — POST copy-previous:preview (previewPreviousCopy) and POST
// copy-previous:apply (applyPreviousCopy) — mounted on the registered route
// templates. The handlers mirror the P4-003 diff-preview route patterns:
// the R-O overload controls, grant-independent strict decode BEFORE any gate
// and before the idempotency lookup (R-D), the closed query sets, the edge
// authorization gate on the caller-named target, the per-subject rate bucket,
// and the registered response shapes (CopyPreview / mutation-result-v1 /
// idempotent-replay-v1).
//
// The complete authorization lives in the service (the source environment is
// server-resolved — the registered wire contract carries no client source
// selector — so the edge gate authorizes the caller-named target read and the
// service re-authorizes both sides for the preview and the full AUTH-003 copy
// row for the apply, before any content read and before the idempotency
// primitive; recorded decision D-18 in ADR-0055).

// copyPreviewBody is the strictly decoded registered CopyPreviewRequest body.
type copyPreviewBody struct {
	sourceContentRevision string
	targetContentRevision string
	structureRevision     string
}

// strictDecodeCopyPreviewRequest strictly parses and schema-validates the
// registered CopyPreviewRequest body (R-D) BEFORE any gate and before the
// idempotency lookup: canonical.Parse applies the strict UTF-8/JSON syntax,
// duplicate-object-name, surrogate, and safe-number checks, and the schema
// validation below enforces the registered contract — additionalProperties:
// false (unknown fields rejected), every field a string, all three revision
// fields present, non-empty, and revision-shaped (the registered REQUIRED
// set). Every rejection is the registered 400 validation_failed,
// grant-independent.
func strictDecodeCopyPreviewRequest(raw []byte) (copyPreviewBody, bool) {
	value, err := canonical.Parse(raw)
	if err != nil {
		return copyPreviewBody{}, false
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return copyPreviewBody{}, false
	}
	var body copyPreviewBody
	for name, field := range object {
		text, ok := field.(string)
		if !ok {
			// Every registered field is a string; numbers, booleans, nulls,
			// arrays, and nested objects are schema-invalid.
			return copyPreviewBody{}, false
		}
		switch name {
		case "sourceContentRevision":
			body.sourceContentRevision = text
		case "targetContentRevision":
			body.targetContentRevision = text
		case "structureRevision":
			body.structureRevision = text
		default:
			// additionalProperties: false — unknown fields are rejected.
			return copyPreviewBody{}, false
		}
	}
	// The registered-required fields are REQUIRED on the wire.
	if body.sourceContentRevision == "" || body.targetContentRevision == "" || body.structureRevision == "" {
		return copyPreviewBody{}, false
	}
	for _, revision := range []string{body.sourceContentRevision, body.targetContentRevision, body.structureRevision} {
		if len(revision) > 20 || !revisionPattern.MatchString(revision) {
			return copyPreviewBody{}, false
		}
	}
	return body, true
}

// copyApplyBody is the strictly decoded registered copy-apply-v1 body.
type copyApplyBody struct {
	sourceContentRevision string
	targetContentRevision string
	structureRevision     string
	changeSetHash         string
}

// strictDecodeCopyApplyRequest strictly parses and schema-validates the
// registered copy-apply-v1 canonical body (R-D) BEFORE any gate and before
// the idempotency lookup: canonical.Parse validates the exact CJSONv1 bytes
// (duplicate names, number profile, escapes), and the schema validation below
// enforces the registered contract — additionalProperties: false, schemaVersion
// const 1, kind const "copy-apply", the three revision fields present and
// revision-shaped, and changeSetHash present with the sha256: hex shape.
func strictDecodeCopyApplyRequest(raw []byte) (copyApplyBody, bool) {
	value, err := canonical.Parse(raw)
	if err != nil {
		return copyApplyBody{}, false
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return copyApplyBody{}, false
	}
	var body copyApplyBody
	for name, field := range object {
		switch name {
		case "schemaVersion":
			// canonical.Parse yields canonical.Number (not encoding/json's
			// json.Number — a distinct named type); the assertion must match
			// the parser's output type or every apply would be rejected at
			// strict decode (continuation decision D-22, ADR-0055).
			number, ok := field.(canonical.Number)
			if !ok || string(number) != "1" {
				return copyApplyBody{}, false
			}
		case "kind":
			text, ok := field.(string)
			if !ok || text != "copy-apply" {
				return copyApplyBody{}, false
			}
		case "sourceContentRevision", "targetContentRevision", "structureRevision":
			text, ok := field.(string)
			if !ok || text == "" || len(text) > 20 || !revisionPattern.MatchString(text) {
				return copyApplyBody{}, false
			}
			switch name {
			case "sourceContentRevision":
				body.sourceContentRevision = text
			case "targetContentRevision":
				body.targetContentRevision = text
			case "structureRevision":
				body.structureRevision = text
			}
		case "changeSetHash":
			text, ok := field.(string)
			if !ok || !canonical.ValidSha256Digest(text) {
				return copyApplyBody{}, false
			}
			body.changeSetHash = text
		default:
			// additionalProperties: false — unknown fields are rejected.
			return copyApplyBody{}, false
		}
	}
	// The registered-required fields are REQUIRED on the wire.
	if body.sourceContentRevision == "" || body.targetContentRevision == "" ||
		body.structureRevision == "" || body.changeSetHash == "" {
		return copyApplyBody{}, false
	}
	return body, true
}

// resolveAndAuthorizeCopyTarget resolves the application and authorizes the
// caller-named target environment read at the edge (the complete copy
// authorization — both sides for the preview, the AUTH-003 copy row for the
// apply — runs in the service, which resolves the server-side source; recorded
// decision D-18 in ADR-0055). It completes the request scope exactly like
// bindActor. On failure the contract response is already written.
func (h *Handler) resolveAndAuthorizeCopyTarget(w http.ResponseWriter, r *http.Request, appSlug, targetSlug string) (domain.Application, translations.Actor, context.Context, bool) {
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return domain.Application{}, translations.Actor{}, nil, false
	}
	if !h.enforcer.AuthorizeRequest(w, r, authz.Request{
		Action:        authz.ActionContentRead,
		ApplicationID: application.ID,
		Environment:   targetSlug,
	}) {
		return domain.Application{}, translations.Actor{}, nil, false
	}
	subject, ok := reqscope.SubjectFromContext(r.Context())
	if !ok {
		// Defense in depth: every gate already refused a request with no
		// identity, so this must never fire after a passed gate.
		h.errors.write(w, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired,
			"authentication is required", false, 0)
		return domain.Application{}, translations.Actor{}, nil, false
	}
	actor := translations.Actor{Subject: subject}
	ctx := translations.WithResolvedApplication(r.Context(), application)
	return application, actor, ctx, true
}

// handleCopyPreviousPreview serves POST on RouteCopyPreviousPreview (OpenAPI
// operationId previewPreviousCopy): the idempotency-integrated copy-preview
// issuance that plans the full mirror from the target's immediate predecessor
// EXCLUSIVELY through PlanPreviousCopy (coordinator pin 1), returns the
// summary counts, the first paginated page of value-level details, and the
// opaque receipt under ONE snapshot identity (DFF-003, DFF-004, API-008).
//
// All input validation — the closed query set, the media type, the bounded
// STRICT body decode (R-D), the slug shapes, the revision shapes, the order
// value — runs before any gate so malformed input answers 400
// validation_failed for every caller (ADR-0030 round-1 F1). A cursor
// continuation REQUIREs the X-I18N-Receipt capability of the review session
// (R-F route-family rules). The wire answer follows the registered
// CopyPreview response contract: a committed first execution renders the
// copy-preview document; a completed replay renders the idempotent-replay-v1
// envelope with the original status and the bounded non-secret summary —
// never the raw receipt token; a recorded first-execution failure renders the
// structured error envelope with Idempotency-Replayed: false.
func (h *Handler) handleCopyPreviousPreview(w http.ResponseWriter, r *http.Request) {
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
		// algorithm hashes target.query as exact string values.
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
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return
	}
	// R-D: strict decode and schema validation BEFORE any gate and before
	// the idempotency lookup.
	body, ok := strictDecodeCopyPreviewRequest(raw)
	if !ok {
		h.writeValidationError(w)
		return
	}
	appSlug := r.PathValue("applicationSlug")
	targetSlug := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(targetSlug) != nil {
		h.writeValidationError(w)
		return
	}
	// R-N: cursor validation BEFORE authorization — a malformed or foreign
	// cursor answers 400 for every caller, never a grant-dependent 403/404
	// (P4-006 fix round coherence minor R-N, recorded in ADR-0055; every
	// other cursor-accepting route validates the shared format pre-gate).
	// The copy route's source is SERVER-resolved, so only the shape form
	// runs here (kind/application/target/order/namespace + the receipt-family
	// rules — all pure functions of the cursor and the public query); the
	// service's full ValidateDiffCursor re-checks the source equality once
	// the predecessor is resolved.
	if cursor != "" {
		shapeCmd := translations.DiffCommand{
			ApplicationSlug:       appSlug,
			TargetEnvironmentSlug: targetSlug,
			Order:                 order,
		}
		if err := translations.ValidateDiffCursorShape(cursor, translations.DiffKindValues, shapeCmd, r.Header.Get("X-I18N-Receipt")); err != nil {
			h.writeValidationError(w)
			return
		}
	}
	_, actor, ctx, ok := h.resolveAndAuthorizeCopyTarget(w, r, appSlug, targetSlug)
	if !ok {
		return
	}
	// R-O: per-subject rate limit after authorization, before storage access.
	if !h.checkPreviewRateLimit(w, actor) {
		return
	}
	result, err := h.service.PreviewPreviousCopy(ctx, actor, translations.CopyPreviewCommand{
		ApplicationSlug:               appSlug,
		TargetEnvironmentSlug:         targetSlug,
		ExpectedSourceContentRevision: body.sourceContentRevision,
		ExpectedTargetContentRevision: body.targetContentRevision,
		ExpectedStructureRevision:     body.structureRevision,
		IdempotencyKey:                r.Header.Get("Idempotency-Key"),
		Order:                         order,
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
	h.writeCopyPreviewOutcome(w, result)
}

// writeCopyPreviewOutcome renders one copy-preview outcome per the registered
// CopyPreview response contract (first execution, recorded failure, or
// replay).
func (h *Handler) writeCopyPreviewOutcome(w http.ResponseWriter, result translations.CopyPreviewResult) {
	if result.Replayed {
		h.writeCopyPreviewReplayEnvelope(w, result)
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
	plan := result.Plan
	diff := plan.EnvironmentDiff()
	var nextCursor any
	if result.NextCursor != "" {
		nextCursor = result.NextCursor
	}
	envelope := map[string]any{
		"schemaVersion":         1,
		"kind":                  "copy-preview",
		"receipt":               result.Receipt.Token,
		"issuedAt":              formatAPITimestamp(result.Receipt.Record.IssuedAt),
		"expiresAt":             formatAPITimestamp(result.Receipt.Record.ExpiresAt),
		"validitySeconds":       int(receipts.Validity / time.Second),
		"sourceContentRevision": plan.SourceVector.ContentRevision,
		"targetContentRevision": plan.TargetVector.ContentRevision,
		"structureRevision":     plan.TargetVector.StructureRevision,
		"changeSetHash":         plan.ChangeSetHash,
		"summary":               diffSummaryWire(plan.Result),
		"details":               diffDetailsWire(diff, result.Details),
		"nextCursor":            nextCursor,
	}
	setReplayHeaders(w, false, result.Record)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// writeCopyPreviewReplayEnvelope renders the idempotent-replay-v1 envelope for
// a replayed copy preview: the original status and the byte-identical bounded
// non-secret summary — never the raw receipt token (API-008, ADR-0016).
func (h *Handler) writeCopyPreviewReplayEnvelope(w http.ResponseWriter, result translations.CopyPreviewResult) {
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

// handleCopyPreviousApply serves POST on RouteCopyPreviousApply (OpenAPI
// operationId applyPreviousCopy): the atomic apply of the reviewed
// immediate-predecessor full mirror in ONE transaction (DFF-005), with the
// in-transaction authorization revalidation (pin 5), predecessor
// re-resolution (pin 3), receipt consumption, staged set-based writes
// (DFF-006), and exactly one environment-replaced outbox event in the same
// transaction (RT-003).
//
// The request carries the registered copy-apply-v1 canonical body (strict
// decoded BEFORE any gate and before the idempotency lookup — R-D), the
// REQUIRED X-I18N-Receipt capability whose exact value is hashed into the
// API-008 payload hash together with the body (rulings R-M/R-S), and the
// REQUIRED Idempotency-Key. The wire answer follows the registered
// MutationResult response contract (mutation-result-v1 on first execution,
// idempotent-replay-v1 on replay, the structured error envelope on a recorded
// failure).
//
// Overload controls (coordinator ruling O-1, recorded in ADR-0055 §24): the
// apply keeps the concurrency semaphore and the per-subject rate bucket
// (bounding concurrent heavy writes is correct overload protection) but does
// NOT inherit the read-calibrated export timeout — acquireApplyControls.
func (h *Handler) handleCopyPreviousApply(w http.ResponseWriter, r *http.Request) {
	var ok bool
	r, release, ok := h.acquireApplyControls(w, r)
	if !ok {
		return
	}
	defer release()
	if !h.requireNoQueryParams(w, r) {
		return
	}
	appSlug := r.PathValue("applicationSlug")
	targetSlug := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(targetSlug) != nil {
		h.writeValidationError(w)
		return
	}
	// API-006: only the explicitly versioned canonical media type is accepted
	// — the base media type AND the schema=1 parameter must both match.
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/vnd.i18n.canonical+json" || params["schema"] != "1" {
		h.errors.write(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, staticMessage(CodeUnsupportedMediaType), false, 0)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPreviewBodyBytes+1))
	if err != nil {
		h.writeValidationError(w)
		return
	}
	if len(raw) > maxPreviewBodyBytes {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return
	}
	// R-D: strict decode and schema validation BEFORE any gate and before
	// the idempotency lookup.
	body, ok := strictDecodeCopyApplyRequest(raw)
	if !ok {
		h.writeValidationError(w)
		return
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		h.writeValidationError(w)
		return
	}
	_, actor, ctx, ok := h.resolveAndAuthorizeCopyTarget(w, r, appSlug, targetSlug)
	if !ok {
		return
	}
	if !h.checkPreviewRateLimit(w, actor) {
		return
	}
	result, err := h.service.ApplyPreviousCopy(ctx, actor, translations.CopyApplyCommand{
		ApplicationSlug:       appSlug,
		TargetEnvironmentSlug: targetSlug,
		SourceContentRevision: body.sourceContentRevision,
		TargetContentRevision: body.targetContentRevision,
		StructureRevision:     body.structureRevision,
		ChangeSetHash:         body.changeSetHash,
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: payloadSHA256,
		},
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		ReceiptToken:   r.Header.Get("X-I18N-Receipt"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, receipts.OperationApplyPreviousCopy, result.MutationResult())
}
