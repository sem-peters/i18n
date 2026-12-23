package structureapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/structure"
)

// Handler is the canonical application-structure HTTP surface (P2-014). It
// mounts the internal/structure service behind the reqscope fail-closed gates
// and renders the contract envelopes. The zero value is not usable;
// construct one with NewHandler.
//
// # Mounting contract (ADR-0035 sections 4-5, 7)
//
// The composition root registers Routes()/RegisterRoutes() on the shared /v1
// ServeMux and wraps the mux with reqscope.Authenticator.Middleware. Mounted
// without the Authenticator the routes fail closed: every gate answers 401
// authentication_required when no identity is bound to the request context,
// and no package outside internal/reqscope can forge one. Cookie-authenticated
// MUTATIONS must additionally be wrapped with the P1-003
// identity.Handler.RequireCSRF by the composition root (this package
// authenticates and authorizes but does not replace CSRF); API-key bearer
// requests do not use the browser CSRF flow.
type Handler struct {
	service  *structure.Service
	enforcer *reqscope.Enforcer
	errors   *errorWriter
}

// Option customizes a Handler.
type Option func(*Handler)

// WithClock overrides the time source used for error-envelope request IDs and
// defensive timestamp fallbacks (tests).
func WithClock(now func() time.Time) Option {
	return func(h *Handler) {
		if now != nil {
			h.errors.now = now
		}
	}
}

// WithRequestIDGenerator overrides the error-envelope request ID generator
// (tests).
func WithRequestIDGenerator(newID func() (string, error)) Option {
	return func(h *Handler) {
		if newID != nil {
			h.errors.newRequestID = newID
		}
	}
}

// NewHandler builds the application-structure HTTP surface over the service
// and the reqscope enforcer. Both are required; a nil dependency is a
// programmer error that fails at composition time.
func NewHandler(service *structure.Service, enforcer *reqscope.Enforcer, options ...Option) (*Handler, error) {
	if service == nil {
		return nil, errors.New("structureapi: handler requires a structure service")
	}
	if enforcer == nil {
		return nil, errors.New("structureapi: handler requires a reqscope enforcer")
	}
	h := &Handler{service: service, enforcer: enforcer, errors: newErrorWriter()}
	for _, option := range options {
		option(h)
	}
	return h, nil
}

// Routes mounts the published non-DELETE structure endpoints on one ServeMux.
// The route patterns are the exported internal/structure Route* constants —
// the same strings the mutations hash into the ADR-0011 payload envelope — so
// the mounted route and the hashed route template are identical by
// construction. The composition root wraps the returned handler with the
// reqscope Authenticator (see the Handler mounting contract).
//
// Routes is a convenience for single-package mounting (tests, the conformance
// fixture). The production composition root registers every API package on ONE
// shared /v1 ServeMux through RegisterRoutes, because the application,
// structure, and translation route templates interleave under
// /v1/applications/ and cannot be separated into disjoint subtrees.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

// RegisterRoutes registers every published non-DELETE structure endpoint on
// the provided ServeMux. It is the composition-root mounting seam (P2-014):
// the application, structure, and translation packages each register their
// distinct method+path patterns on one shared mux, and Go's ServeMux ranks the
// overlapping path templates by specificity. NO structure DELETE or cascade
// route is registered here — P7-006 owns approved resource DELETE activation,
// and the addendum pins P2-014 to non-DELETE endpoints only.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Applications (non-DELETE). POST /v1/applications (createApplication) is
	// owned by internal/api/applicationapi (P2-013); this package registers
	// only the read/update methods, so the two coexist on one mux.
	mux.HandleFunc("GET "+structure.RouteApplications, h.handleListApplications)
	mux.HandleFunc("GET "+structure.RouteApplication, h.handleGetApplication)
	mux.HandleFunc("PATCH "+structure.RouteApplication, h.handleUpdateApplication)
	// Environments (non-DELETE).
	mux.HandleFunc("GET "+structure.RouteEnvironments, h.handleListEnvironments)
	mux.HandleFunc("POST "+structure.RouteEnvironments, h.handleCreateEnvironment)
	mux.HandleFunc("GET "+structure.RouteEnvironment, h.handleGetEnvironment)
	mux.HandleFunc("PATCH "+structure.RouteEnvironment, h.handleUpdateEnvironment)
	mux.HandleFunc("PUT "+structure.RouteEnvironmentOrder, h.handleReorderEnvironments)
	// Languages (non-DELETE). PATCH /languages/{locale} (updateLanguage) is
	// deliberately NOT registered: the production schema carries no
	// per-application language display-name column (ADR-0008), so the operation
	// is held rather than honored with a no-op (see ADR-0040).
	mux.HandleFunc("GET "+structure.RouteLanguages, h.handleListLanguages)
	mux.HandleFunc("POST "+structure.RouteLanguages, h.handleAddLanguage)
	mux.HandleFunc("PUT "+structure.RouteLanguageOrder, h.handleReorderLanguages)
	mux.HandleFunc("PUT "+structure.RouteSourceLocale, h.handleSetSourceLocale)
	// Namespaces (non-DELETE).
	mux.HandleFunc("GET "+structure.RouteNamespaces, h.handleListNamespaces)
	mux.HandleFunc("POST "+structure.RouteNamespaces, h.handleCreateNamespace)
	mux.HandleFunc("GET "+structure.RouteNamespace, h.handleGetNamespace)
	mux.HandleFunc("PATCH "+structure.RouteNamespace, h.handleUpdateNamespace)
}

// writeValidationError emits the grant-independent 400 validation_failed
// envelope for malformed path/query/body input.
func (h *Handler) writeValidationError(w http.ResponseWriter) {
	h.errors.write(w, http.StatusBadRequest, CodeValidationFailed, messageValidationFailed, false, 0)
}

// requireNoQueryParams enforces the closed query contract: the structure
// operations declare no query parameters in the OpenAPI document, so any query
// parameter is a 400 validation_failed for every caller, before any gate
// (grant-independent).
func (h *Handler) requireNoQueryParams(w http.ResponseWriter, r *http.Request) bool {
	if len(r.URL.Query()) > 0 {
		h.writeValidationError(w)
		return false
	}
	return true
}

// requireNoRequestBody enforces the closed body contract for the read
// operations that declare no requestBody: any request-body byte is a 400
// validation_failed for every caller, before any gate (grant-independent). At
// most one byte is read, so chunked encodings (ContentLength -1) are covered.
func (h *Handler) requireNoRequestBody(w http.ResponseWriter, r *http.Request) bool {
	var probe [1]byte
	n, err := r.Body.Read(probe[:])
	if n > 0 || (err != nil && err != io.EOF) {
		h.writeValidationError(w)
		return false
	}
	return true
}

// actorFromContext builds the structure actor from the identity the
// reqscope Authenticator bound to the request. It carries the API-key home
// application so the service can apply the cross-application bind before any
// engine read. Every gate already refused a request with no identity, so the
// missing-identity branch is defense in depth.
func (h *Handler) actorFromContext(w http.ResponseWriter, r *http.Request) (structure.Actor, bool) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		h.errors.write(w, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired,
			"authentication is required", false, 0)
		return structure.Actor{}, false
	}
	return structure.Actor{Subject: identity.Subject, APIKeyApplicationID: identity.APIKeyApplicationID}, true
}

// decodeBody reads and strictly parses one canonical request body. Parsing
// uses the production canonical codec's strict parser (canonical.Parse), which
// rejects duplicate object names, invalid UTF-8, surrogates, and
// floating-point/exponent/unsafe numbers without requiring canonical byte
// order — the x-api008-ordinary-json pre-idempotency checks. A malformed body
// is a 400; a body over the size bound is a 413.
func (h *Handler) decodeBody(w http.ResponseWriter, r *http.Request) (canonical.Object, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStructureBodyBytes+1))
	if err != nil {
		h.writeValidationError(w)
		return nil, false
	}
	if len(raw) > maxStructureBodyBytes {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, messagePayloadTooLarge, false, 0)
		return nil, false
	}
	parsed, err := canonical.Parse(raw)
	if err != nil {
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return nil, false
	}
	object, ok := parsed.(canonical.Object)
	if !ok {
		h.writeValidationError(w)
		return nil, false
	}
	return object, true
}

// onlyFields reports whether the decoded object carries exactly the allowed
// field set (closed schema: unknown fields are rejected, API-006).
func onlyFields(object canonical.Object, allowed ...string) bool {
	for name := range object {
		found := false
		for _, candidate := range allowed {
			if name == candidate {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// requireStringField reads one required string field from the decoded object.
func requireStringField(object canonical.Object, name string) (string, bool) {
	value, present := object[name]
	if !present {
		return "", false
	}
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	return text, true
}

// requireStringSliceField reads one required array-of-strings field.
func requireStringSliceField(object canonical.Object, name string) ([]string, bool) {
	value, present := object[name]
	if !present {
		return nil, false
	}
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

// writeServiceError maps a pre-execution rejection (a non-nil service error:
// input validation, authorization, or an idempotency primitive rejection)
// onto the structured error envelope. Per the OpenAPI x-api008-replay-contract
// rule these are pre-record rejections: they carry NO Idempotency-* replay
// headers.
func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	ce := mapError(err)
	h.errors.write(w, ce.Status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds)
}

// setReplayHeaders sets the API-008 replay-contract headers required on every
// recorded outcome (first execution and replay): Idempotency-Replayed,
// Idempotency-Payload-Hash, and Idempotency-Expires-At.
func setReplayHeaders(w http.ResponseWriter, replayed bool, result structure.MutationResult) {
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	w.Header().Set("Idempotency-Payload-Hash", result.Record.PayloadHash)
	w.Header().Set("Idempotency-Expires-At", formatAPITimestamp(result.Record.ExpiresAt))
}

// recordCompletedAt renders the record's completion instant for the envelope,
// falling back to the handler clock only defensively (every completed record
// carries CompletedAt on both the first-execution and replay paths).
func (h *Handler) recordCompletedAt(result structure.MutationResult) string {
	if result.Record.CompletedAt != nil {
		return formatAPITimestamp(*result.Record.CompletedAt)
	}
	return formatAPITimestamp(h.errors.now())
}

// writeMutationOutcome renders one recorded mutation outcome (a success or a
// known domain failure that reached the API-008 primitive) using the OpenAPI
// x-api008-replay-contract rule:
//
//   - First-execution success → the recorded 2xx status with the
//     mutation-result-v1 envelope, Idempotency-Replayed: false.
//   - First-execution recorded failure → the recorded status with the
//     structured error envelope, Idempotency-Replayed: false.
//   - Replay → the original status with the idempotent-replay-v1 envelope,
//     Idempotency-Replayed: true, and the bounded failure metadata when the
//     original status is >= 400.
//
// The recorded summary is replayed byte-identical (API-008); its state field
// retains the service-level code while error.code / failure.code carry the
// mapped contract registry code (see mapServiceCode).
func (h *Handler) writeMutationOutcome(w http.ResponseWriter, operation string, result structure.MutationResult) {
	if result.Replayed {
		h.writeReplayEnvelope(w, operation, result)
		return
	}
	if result.Status >= 400 {
		h.writeRecordedFailure(w, result)
		return
	}
	h.writeFirstSuccess(w, operation, result)
}

// writeFirstSuccess renders the mutation-result-v1 envelope for a
// first-execution success.
func (h *Handler) writeFirstSuccess(w http.ResponseWriter, operation string, result structure.MutationResult) {
	summary, err := canonical.Parse(result.Summary)
	if err != nil {
		h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	setReplayHeaders(w, false, result)
	h.errors.writeCanonicalJSON(w, result.Status, map[string]any{
		"schemaVersion": 1,
		"kind":          "mutation-result",
		"operation":     operation,
		"result":        summary,
		"idempotency": map[string]any{
			"idempotencyKey": result.Record.IdempotencyKey,
			"payloadHash":    result.Record.PayloadHash,
			"replayed":       false,
			"completedAt":    h.recordCompletedAt(result),
			"expiresAt":      formatAPITimestamp(result.Record.ExpiresAt),
		},
		"resultExpired": false,
	})
}

// writeRecordedFailure renders a first-execution recorded failure (a known
// domain outcome with status >= 400, such as a 409 resource_conflict or a
// 404 resource_not_found) as the structured error envelope with the
// replay-contract headers and Idempotency-Replayed: false. The HTTP status is
// the recorded status; the code is mapped onto the contract registry.
func (h *Handler) writeRecordedFailure(w http.ResponseWriter, result structure.MutationResult) {
	ce := mapServiceCode(result.Code)
	status := result.Status
	setReplayHeaders(w, false, result)
	h.errors.write(w, status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds)
}

// writeReplayEnvelope renders the idempotent-replay-v1 envelope for a replay
// of a recorded outcome, with the original status and the bounded non-secret
// summary. A recorded failure (original status >= 400) adds the failure
// object with the mapped contract code and the recorded retry metadata.
func (h *Handler) writeReplayEnvelope(w http.ResponseWriter, operation string, result structure.MutationResult) {
	summary, err := canonical.Parse(result.Summary)
	if err != nil {
		h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	setReplayHeaders(w, true, result)
	envelope := map[string]any{
		"schemaVersion":  1,
		"kind":           "idempotent-replay",
		"operation":      operation,
		"originalStatus": result.Status,
		"summary":        summary,
		"record": map[string]any{
			"idempotencyKey": result.Record.IdempotencyKey,
			"payloadHash":    result.Record.PayloadHash,
			"completedAt":    h.recordCompletedAt(result),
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

// ---- read-model rendering ----

// The structure read models render as the plain resource objects the OpenAPI
// Application/Environment/Namespace/Language schemas define
// (additionalProperties:false), and the list responses render as
// {items, nextCursor, structureRevision}. The closed common-v1 revisionVector
// is deliberately NOT emitted on structure lists: it requires a full
// contentRevision/structureRevision/exportStructureHash triple, and a
// structure-metadata listing has no single truthful contentRevision —
// fabricating one would put false data on the wire (the P2-009 never-fabricate
// precedent, ADR-0036 section 6). The truthful application structure revision
// is emitted as a first-class field instead; the per-item revision metadata
// rides on each resource object. ADR-0040 records the deviation and flags the
// OpenAPI structure-list schema for contract-owner refinement.

// applicationObject renders one Application read model.
func applicationObject(view structure.ApplicationView) map[string]any {
	return map[string]any{
		"applicationSlug":   view.Application.Slug,
		"displayName":       view.Application.DisplayName,
		"sourceLocale":      view.SourceLocale,
		"structureRevision": formatRevision(view.StructureRevision),
		"createdAt":         formatAPITimestamp(view.Application.CreatedAt),
		"updatedAt":         formatAPITimestamp(view.Application.UpdatedAt),
	}
}

// environmentObject renders one Environment read model.
func environmentObject(view structure.EnvironmentView) map[string]any {
	return map[string]any{
		"environmentSlug":   view.Environment.Slug,
		"displayName":       view.Environment.DisplayName,
		"position":          view.Environment.Position,
		"contentRevision":   formatRevision(view.Environment.ContentRevision),
		"structureRevision": formatRevision(view.StructureRevision),
	}
}

// namespaceObject renders one Namespace read model.
func namespaceObject(view structure.NamespaceView) map[string]any {
	return map[string]any{
		"namespaceSlug":     view.Namespace.Slug,
		"displayName":       view.Namespace.DisplayName,
		"structureRevision": formatRevision(view.StructureRevision),
	}
}

// languageObject renders one Language read model. displayName,
// catalogVersion, and warning are nullable: the production schema carries no
// per-application language display-name column (ADR-0008), so a predefined
// catalog language's displayName is resolved from the injected ADR-0008
// catalog by the service (round-1 MAJOR-3) and a custom/unmapped language
// renders null; catalog languages resolve their mapping from the catalog
// snapshot captured at add time, and custom/unmapped languages carry the
// auto-translation warning (DOM-004).
func languageObject(view structure.LanguageView) map[string]any {
	language := view.Language
	var displayName any
	if view.DisplayName != "" {
		displayName = view.DisplayName
	}
	var googleCode any
	if language.GoogleTranslateCode != "" {
		googleCode = language.GoogleTranslateCode
	}
	var catalogVersion any
	if language.CatalogVersion != "" {
		catalogVersion = language.CatalogVersion
	}
	var warning any
	if text := language.Warning(); text != "" {
		warning = text
	}
	return map[string]any{
		"locale":                   language.Locale,
		"displayName":              displayName,
		"googleTranslateCode":      googleCode,
		"custom":                   language.Custom,
		"autoTranslationSupported": language.AutoTranslationSupported(),
		"catalogVersion":           catalogVersion,
		"warning":                  warning,
		"position":                 language.Position,
		"structureRevision":        formatRevision(view.StructureRevision),
	}
}

// ---- read handlers ----

// handleListApplications renders the cross-application collection listing.
// The service filters to the applications the caller holds any authorization
// relationship with (and binds API-key subjects to their home application), so
// no per-application existence oracle exists in the response.
func (h *Handler) handleListApplications(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	views, err := h.service.ListApplications(r.Context(), actor)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(views))
	for _, view := range views {
		items = append(items, applicationObject(view))
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"items":      items,
		"nextCursor": nil,
	})
}

// handleGetApplication renders one application read model. ResolveApplication
// applies the unknown-slug 404 and the cross-application API-key bind; the
// service enforces the any-access rule.
func (h *Handler) handleGetApplication(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	view, err := h.service.GetApplication(r.Context(), actor, application)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, applicationObject(view))
}

// handleListEnvironments renders the application's linear environment order.
func (h *Handler) handleListEnvironments(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.ListEnvironments(r.Context(), actor, application)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(result.Items))
	for _, view := range result.Items {
		items = append(items, environmentObject(view))
	}
	// The top-level structureRevision comes from the result, not the items
	// loop, so an empty collection still reports the application's real
	// revision (round-1 MAJOR-1).
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"items":             items,
		"nextCursor":        nil,
		"structureRevision": formatRevision(result.StructureRevision),
	})
}

// handleGetEnvironment renders one environment read model.
func (h *Handler) handleGetEnvironment(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	environmentSlug := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(environmentSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	view, err := h.service.GetEnvironment(r.Context(), actor, application, environmentSlug)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, environmentObject(view))
}

// handleListNamespaces renders the application's namespace set.
func (h *Handler) handleListNamespaces(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.ListNamespaces(r.Context(), actor, application)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(result.Items))
	for _, view := range result.Items {
		items = append(items, namespaceObject(view))
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"items":             items,
		"nextCursor":        nil,
		"structureRevision": formatRevision(result.StructureRevision),
	})
}

// handleGetNamespace renders one namespace read model.
func (h *Handler) handleGetNamespace(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	namespaceSlug := r.PathValue("namespaceSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(namespaceSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	view, err := h.service.GetNamespace(r.Context(), actor, application, namespaceSlug)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, namespaceObject(view))
}

// handleListLanguages renders the application's ordered language list.
func (h *Handler) handleListLanguages(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	if !h.requireNoRequestBody(w, r) {
		return
	}
	application, ok := h.enforcer.ResolveApplication(w, r, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.ListLanguages(r.Context(), actor, application)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	items := make([]any, 0, len(result.Items))
	for _, view := range result.Items {
		items = append(items, languageObject(view))
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"items":             items,
		"nextCursor":        nil,
		"structureRevision": formatRevision(result.StructureRevision),
	})
}

// ---- mutation handlers ----

// handleCreateEnvironment creates one environment (DOM-006). Authorization:
// application.manage via the AuthorizeApplication gate.
func (h *Handler) handleCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	// Closed EnvironmentInput schema: environmentSlug, displayName required;
	// position accepted but ignored (creation appends in request order,
	// DOM-006).
	if !onlyFields(object, "environmentSlug", "displayName", "position") {
		h.writeValidationError(w)
		return
	}
	slug, ok := requireStringField(object, "environmentSlug")
	if !ok {
		h.writeValidationError(w)
		return
	}
	displayName, ok := requireStringField(object, "displayName")
	if !ok {
		h.writeValidationError(w)
		return
	}
	// Grant-independent domain validation BEFORE the gate (ADR-0030 round-1
	// F1): a caller without the grant receives the same 400 as an authorized
	// caller for every malformed input.
	if domain.ValidateSlug(slug) != nil || domain.ValidateDisplayName(displayName) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.CreateEnvironment(r.Context(), actor, structure.CreateEnvironmentCommand{
		Application:    application,
		Slug:           slug,
		DisplayName:    displayName,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationCreateEnvironment, result)
}

// handleUpdateEnvironment changes one environment's display name.
// Authorization: application.manage.
func (h *Handler) handleUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	environmentSlug := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(environmentSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "displayName") {
		h.writeValidationError(w)
		return
	}
	displayName, ok := requireStringField(object, "displayName")
	if !ok || domain.ValidateDisplayName(displayName) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.UpdateEnvironment(r.Context(), actor, structure.UpdateEnvironmentCommand{
		Application:    application,
		Slug:           environmentSlug,
		DisplayName:    displayName,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationUpdateEnvironment, result)
}

// handleReorderEnvironments sets the complete linear environment order.
// Authorization: application.manage.
func (h *Handler) handleReorderEnvironments(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "environmentSlugs") {
		h.writeValidationError(w)
		return
	}
	orderedSlugs, ok := requireStringSliceField(object, "environmentSlugs")
	if !ok || len(orderedSlugs) == 0 {
		h.writeValidationError(w)
		return
	}
	// Grant-independent validation BEFORE the gate: slug grammar and
	// duplicates. Set membership against the current order is classified by
	// the service inside the transaction.
	seen := make(map[string]struct{}, len(orderedSlugs))
	for _, slug := range orderedSlugs {
		if domain.ValidateSlug(slug) != nil {
			h.writeValidationError(w)
			return
		}
		if _, duplicate := seen[slug]; duplicate {
			h.writeValidationError(w)
			return
		}
		seen[slug] = struct{}{}
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.ReorderEnvironments(r.Context(), actor, structure.ReorderEnvironmentsCommand{
		Application:    application,
		OrderedSlugs:   orderedSlugs,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationReorderEnvironments, result)
}

// handleCreateNamespace creates one namespace (DOM-005). Authorization:
// structure.manage via the AuthorizeApplication gate.
func (h *Handler) handleCreateNamespace(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "namespaceSlug", "displayName") {
		h.writeValidationError(w)
		return
	}
	slug, ok := requireStringField(object, "namespaceSlug")
	if !ok {
		h.writeValidationError(w)
		return
	}
	displayName, ok := requireStringField(object, "displayName")
	if !ok {
		h.writeValidationError(w)
		return
	}
	if domain.ValidateSlug(slug) != nil || domain.ValidateDisplayName(displayName) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionStructureManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.CreateNamespace(r.Context(), actor, structure.CreateNamespaceCommand{
		Application:    application,
		Slug:           slug,
		DisplayName:    displayName,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationCreateNamespace, result)
}

// handleUpdateNamespace changes one namespace's display name. Authorization:
// structure.manage.
func (h *Handler) handleUpdateNamespace(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	namespaceSlug := r.PathValue("namespaceSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(namespaceSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "displayName") {
		h.writeValidationError(w)
		return
	}
	displayName, ok := requireStringField(object, "displayName")
	if !ok || domain.ValidateDisplayName(displayName) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionStructureManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.UpdateNamespace(r.Context(), actor, structure.UpdateNamespaceCommand{
		Application:    application,
		Slug:           namespaceSlug,
		DisplayName:    displayName,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationUpdateNamespace, result)
}

// handleAddLanguage adds one language (DOM-004). Authorization:
// structure.manage.
func (h *Handler) handleAddLanguage(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	// Closed LanguageInput schema: locale and custom required; displayName and
	// catalogVersion accepted but ignored (display names resolve from the
	// catalog; the catalog version is server-owned, ADR-0008).
	if !onlyFields(object, "locale", "custom", "displayName", "catalogVersion") {
		h.writeValidationError(w)
		return
	}
	locale, ok := requireStringField(object, "locale")
	if !ok {
		h.writeValidationError(w)
		return
	}
	customValue, present := object["custom"]
	if !present {
		h.writeValidationError(w)
		return
	}
	custom, ok := customValue.(bool)
	if !ok {
		h.writeValidationError(w)
		return
	}
	if domain.ValidateLocale(locale) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionStructureManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.AddLanguage(r.Context(), actor, structure.AddLanguageCommand{
		Application:    application,
		Locale:         locale,
		Custom:         custom,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationAddLanguage, result)
}

// handleReorderLanguages sets the complete ordered locale list (DOM-004).
// Authorization: structure.manage.
func (h *Handler) handleReorderLanguages(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "locales") {
		h.writeValidationError(w)
		return
	}
	orderedLocales, ok := requireStringSliceField(object, "locales")
	if !ok || len(orderedLocales) == 0 {
		h.writeValidationError(w)
		return
	}
	seen := make(map[string]struct{}, len(orderedLocales))
	for _, locale := range orderedLocales {
		if domain.ValidateLocale(locale) != nil {
			h.writeValidationError(w)
			return
		}
		if _, duplicate := seen[locale]; duplicate {
			h.writeValidationError(w)
			return
		}
		seen[locale] = struct{}{}
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionStructureManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.ReorderLanguages(r.Context(), actor, structure.ReorderLanguagesCommand{
		Application:    application,
		OrderedLocales: orderedLocales,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationReorderLanguages, result)
}

// handleSetSourceLocale reassigns the default source locale (DOM-004).
// Authorization: structure.manage.
func (h *Handler) handleSetSourceLocale(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "locale") {
		h.writeValidationError(w)
		return
	}
	locale, ok := requireStringField(object, "locale")
	if !ok || domain.ValidateLocale(locale) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionStructureManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.SetSourceLocale(r.Context(), actor, structure.SetSourceLocaleCommand{
		Application:    application,
		Locale:         locale,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationSetSourceLocale, result)
}

// handleUpdateApplication changes one application's display name (DOM-002).
// Authorization: application.manage.
func (h *Handler) handleUpdateApplication(w http.ResponseWriter, r *http.Request) {
	appSlug := r.PathValue("applicationSlug")
	if domain.ValidateSlug(appSlug) != nil {
		h.writeValidationError(w)
		return
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	object, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	if !onlyFields(object, "displayName") {
		h.writeValidationError(w)
		return
	}
	displayName, ok := requireStringField(object, "displayName")
	if !ok || domain.ValidateDisplayName(displayName) != nil {
		h.writeValidationError(w)
		return
	}
	application, ok := h.enforcer.AuthorizeApplication(w, r, authz.ActionApplicationManage, appSlug)
	if !ok {
		return
	}
	actor, ok := h.actorFromContext(w, r)
	if !ok {
		return
	}
	result, err := h.service.UpdateApplication(r.Context(), actor, structure.UpdateApplicationCommand{
		Application:    application,
		DisplayName:    displayName,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, structure.OperationUpdateApplication, result)
}
