package translationapi

import (
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/translations"
)

// P4-007 canonical exact replace HTTP surface (DFF-007, DFF-004, DFF-005,
// DFF-006, RT-003, API-005, API-008, AUTH-003): the wire handlers for the two
// registered exact-replace operationIds — POST exact-replace:preview
// (previewExactReplace) and POST exact-replace:apply (applyExactReplace) —
// mounted on the registered route templates. The handlers mirror the P4-006
// copy route patterns: the R-O overload controls (the preview keeps the
// export timeout; the apply uses acquireApplyControls — semaphore + rate
// bucket, NO export timeout, coordinator ruling O-1 recorded in ADR-0055 §24),
// grant-independent strict parse BEFORE any gate and before the idempotency
// lookup (R-D), the closed query sets, the edge authorization gate on the
// caller-named target read (the complete authorization lives in the service),
// the per-subject rate bucket, and the registered response shapes
// (ExactReplacePreview / mutation-result-v1 / idempotent-replay-v1).
//
// Both flows carry the complete canonical desired-state payload in one of the
// two registered representations (canonical JSON or canonical NDJSON, both
// with schema=1). The strict parse is the SINGLE authoritative parser
// (translations.ParseDesiredStatePayload): it runs here before any
// authorization gate so malformed input answers its registered 400 for every
// caller, and its results (parsed state, API-008 body representation,
// desiredPayloadHash — all computed over the exact wire bytes) pass through
// the command. The wire body cap is the configured exactReplaceBodyLimit
// (default the normative ceiling translations.MaxExactReplaceBodyBytes;
// DFF-007: DOM-013's small-upsert limit does not apply, but memory stays
// bounded per DFF-006 — ADR-0056).

// exactReplaceMediaType parses the request Content-Type and returns the
// normalized base media type of the two registered desired-payload
// representations, or "" when the media type is not accepted (API-006: the
// base media type AND the schema=1 parameter must both match).
func exactReplaceMediaType(r *http.Request) string {
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if params["schema"] != "1" {
		return ""
	}
	switch mediaType {
	case idempotency.MediaTypeCanonicalJSON, idempotency.MediaTypeCanonicalNDJSON:
		return mediaType
	default:
		return ""
	}
}

// readExactReplaceBody reads the bounded desired-payload request body: at
// most the configured cap plus one byte, so an over-cap body is detected
// without unbounded memory (DFF-006). It returns the raw bytes, or false after
// writing the contract response (413 payload_too_large over the cap; 400
// validation_failed on a read failure).
func (h *Handler) readExactReplaceBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	limit := h.exactReplaceBodyLimit()
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		h.writeValidationError(w)
		return nil, false
	}
	if int64(len(raw)) > limit {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return nil, false
	}
	return raw, true
}

// handleExactReplacePreview serves POST on RouteExactReplacePreview (OpenAPI
// operationId previewExactReplace): the idempotency-integrated exact-replace
// preview issuance that diffs the complete canonical desired-state payload
// against the current target environment (DFF-007 over the DFF-002 semantics)
// and returns the summary counts, the first paginated page of value-level
// details, and the opaque receipt under ONE snapshot identity (DFF-004,
// DFF-007, API-008).
//
// All input validation — the closed query set, the media type, the bounded
// STRICT parse (R-D), the slug shapes, the order value — runs before any gate
// so malformed input answers its registered 400 for every caller (ADR-0030
// round-1 F1). A cursor continuation REQUIREs the X-I18N-Receipt capability of
// the review session (R-F route-family rules); the cursor shape is validated
// BEFORE authorization (R-N) against the exact-replace query identity (the
// target-slug source label — translations.ExactReplaceDiffCommand). The wire
// answer follows the registered ExactReplacePreview response contract: a
// committed first execution renders the exact-replace-preview document; a
// completed replay renders the idempotent-replay-v1 envelope with the original
// status and the bounded non-secret summary — never the raw receipt token; a
// recorded first-execution failure renders the structured error envelope with
// Idempotency-Replayed: false.
func (h *Handler) handleExactReplacePreview(w http.ResponseWriter, r *http.Request) {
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
		// Keep the EXACT wire spelling — the registered envelope algorithm
		// hashes target.query as exact string values (ruling m3).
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

	mediaType := exactReplaceMediaType(r)
	if mediaType == "" {
		h.errors.write(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, staticMessage(CodeUnsupportedMediaType), false, 0)
		return
	}
	raw, ok := h.readExactReplaceBody(w, r)
	if !ok {
		return
	}
	// R-D: the strict parse and schema validation run BEFORE any gate and
	// before the idempotency lookup, so malformed input answers its
	// registered 400 for every caller.
	parsed, err := translations.ParseDesiredStatePayload(r.Context(), mediaType, raw)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	appSlug := r.PathValue("applicationSlug")
	targetSlug := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(targetSlug) != nil {
		h.writeValidationError(w)
		return
	}
	// R-N: cursor validation BEFORE authorization — a malformed or foreign
	// cursor answers 400 for every caller, never a grant-dependent 403/404.
	// The exact-replace query identity uses the target-slug source label (the
	// flow has no source environment — ADR-0056).
	if cursor != "" {
		shapeCmd := translations.ExactReplaceDiffCommand(appSlug, targetSlug, order)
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
	result, err := h.service.PreviewExactReplace(ctx, actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       appSlug,
		TargetEnvironmentSlug: targetSlug,
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        r.Header.Get("Idempotency-Key"),
		Order:                 order,
		Limit:                 limit,
		LimitSet:              limitSet,
		LimitRaw:              limitRaw,
		Cursor:                cursor,
		ReceiptToken:          r.Header.Get("X-I18N-Receipt"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeExactReplacePreviewOutcome(w, result)
}

// writeExactReplacePreviewOutcome renders one exact-replace preview outcome
// per the registered ExactReplacePreview response contract (first execution,
// recorded failure, or replay).
func (h *Handler) writeExactReplacePreviewOutcome(w http.ResponseWriter, result translations.ExactReplacePreviewResult) {
	if result.Replayed {
		h.writeExactReplacePreviewReplayEnvelope(w, result)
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
	// The registered ExactReplacePreview shape: no source fields (exact
	// replace has no source — DFF-007); the details render through the shared
	// DiffDetail wire helper, where sourceValue is the DESIRED cell and
	// targetValue is the CURRENT cell (the desired→current direction), and
	// sourceValueRevision is null (a payload side has no stored revision —
	// truthful; ADR-0056).
	envelope := map[string]any{
		"schemaVersion":         1,
		"kind":                  "exact-replace-preview",
		"receipt":               result.Receipt.Token,
		"issuedAt":              formatAPITimestamp(result.Receipt.Record.IssuedAt),
		"expiresAt":             formatAPITimestamp(result.Receipt.Record.ExpiresAt),
		"validitySeconds":       int(receipts.Validity / time.Second),
		"targetContentRevision": diff.TargetVector.ContentRevision,
		"structureRevision":     diff.TargetVector.StructureRevision,
		"desiredPayloadHash":    plan.DesiredPayloadHash,
		"changeSetHash":         diff.ChangeSetHash,
		"summary":               diffSummaryWire(diff.Result),
		"details":               diffDetailsWire(diff, result.Details),
		"nextCursor":            nextCursor,
	}
	setReplayHeaders(w, false, result.Record)
	h.errors.writeCanonicalJSON(w, http.StatusOK, envelope)
}

// writeExactReplacePreviewReplayEnvelope renders the idempotent-replay-v1
// envelope for a replayed exact-replace preview: the original status and the
// byte-identical bounded non-secret summary — never the raw receipt token
// (API-008, ADR-0016).
func (h *Handler) writeExactReplacePreviewReplayEnvelope(w http.ResponseWriter, result translations.ExactReplacePreviewResult) {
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

// handleExactReplaceApply serves POST on RouteExactReplaceApply (OpenAPI
// operationId applyExactReplace): the atomic apply of the reviewed complete
// desired-state snapshot so the target exactly equals it, in ONE transaction
// (DFF-005), with the in-transaction authorization revalidation of the
// AUTH-003 exact-replace row (ruling G-2 abort-without-recording), the R-A
// phase-C bound-revision revalidation, receipt consumption (the presented
// body's desiredPayloadHash and the recomputed change-set hash are binding
// fields), staged set-based writes (DFF-006), and exactly one
// environment-replaced outbox event in the same transaction (RT-003).
//
// The request carries the complete canonical desired-state payload (strict
// parsed BEFORE any gate and before the idempotency lookup — R-D), the
// REQUIRED X-I18N-Receipt capability whose exact value is hashed into the
// API-008 payload hash together with the body representation (rulings R-M/R-S;
// operation applyExactReplace is in the primitive's body-carrying receipt
// set), and the REQUIRED Idempotency-Key. The wire answer follows the
// registered MutationResult response contract (mutation-result-v1 on first
// execution, idempotent-replay-v1 on replay, the structured error envelope on
// a recorded failure).
//
// Overload controls (coordinator ruling O-1, ADR-0055 §24): the apply keeps
// the concurrency semaphore and the per-subject rate bucket but does NOT
// inherit the read-calibrated export timeout — acquireApplyControls.
func (h *Handler) handleExactReplaceApply(w http.ResponseWriter, r *http.Request) {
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
	mediaType := exactReplaceMediaType(r)
	if mediaType == "" {
		h.errors.write(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, staticMessage(CodeUnsupportedMediaType), false, 0)
		return
	}
	raw, ok := h.readExactReplaceBody(w, r)
	if !ok {
		return
	}
	// R-D: the strict parse and schema validation run BEFORE any gate and
	// before the idempotency lookup.
	parsed, err := translations.ParseDesiredStatePayload(r.Context(), mediaType, raw)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	_, actor, ctx, ok := h.resolveAndAuthorizeCopyTarget(w, r, appSlug, targetSlug)
	if !ok {
		return
	}
	if !h.checkPreviewRateLimit(w, actor) {
		return
	}
	result, err := h.service.ApplyExactReplace(ctx, actor, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       appSlug,
		TargetEnvironmentSlug: targetSlug,
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        r.Header.Get("Idempotency-Key"),
		ReceiptToken:          r.Header.Get("X-I18N-Receipt"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, receipts.OperationApplyExactReplace, result.MutationResult())
}
