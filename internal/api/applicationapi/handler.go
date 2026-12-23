package applicationapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/reqscope"
)

// Handler is the canonical application-creation HTTP surface (P2-013). It
// mounts the internal/applications service behind the reqscope fail-closed
// gates and renders the contract envelopes. The zero value is not usable;
// construct one with NewHandler.
//
// # Mounting contract (ADR-0035 sections 4-5, 7)
//
// The composition root wraps Routes() with reqscope.Authenticator.Middleware.
// Mounted without the Authenticator the routes fail closed: every gate
// answers 401 authentication_required when no identity is bound to the
// request context, and no package outside internal/reqscope can forge one.
// Cookie-authenticated MUTATIONS must additionally be wrapped with the P1-003
// identity.Handler.RequireCSRF by the composition root (this package
// authenticates and authorizes but does not replace CSRF); API-key bearer
// requests do not use the browser CSRF flow. The cmd/server mounting is
// P2-014 scope.
type Handler struct {
	service  *applications.Service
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

// NewHandler builds the application-creation HTTP surface over the service
// and the reqscope enforcer. Both are required; a nil dependency is a
// programmer error that fails at composition time.
func NewHandler(service *applications.Service, enforcer *reqscope.Enforcer, options ...Option) (*Handler, error) {
	if service == nil {
		return nil, errors.New("applicationapi: handler requires an applications service")
	}
	if enforcer == nil {
		return nil, errors.New("applicationapi: handler requires a reqscope enforcer")
	}
	h := &Handler{service: service, enforcer: enforcer, errors: newErrorWriter()}
	for _, option := range options {
		option(h)
	}
	return h, nil
}

// Routes mounts the published application-creation endpoint on one ServeMux.
// The route pattern is the exported internal/applications RouteApplications
// constant — the same string the mutation hashes into the ADR-0011 payload
// envelope — so the mounted route and the hashed route template are identical
// by construction. The composition root wraps the returned handler with the
// reqscope Authenticator (see the Handler mounting contract).
//
// Routes is a convenience for single-package mounting (tests, the conformance
// fixture). The production composition root registers every API package on ONE
// shared /v1 ServeMux through RegisterRoutes (P2-014), because the
// application, structure, and translation route templates interleave under
// /v1/applications/ and cannot be separated into disjoint subtrees.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

// RegisterRoutes registers the published application-creation endpoint on the
// provided ServeMux. It is the composition-root mounting seam added in P2-014;
// Routes delegates to it so the route registration has a single source of
// truth. The pattern is byte-identical to what Routes() registered before the
// refactor, so existing mounted-routes tests are unaffected.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+applications.RouteApplications, h.handleCreateApplication)
}

// writeValidationError emits the grant-independent 400 validation_failed
// envelope for malformed path/query/body input.
func (h *Handler) writeValidationError(w http.ResponseWriter) {
	h.errors.write(w, http.StatusBadRequest, CodeValidationFailed, messageValidationFailed, false, 0)
}

// requireNoQueryParams enforces the closed query contract: createApplication
// declares no query parameters in the OpenAPI document, so any query
// parameter is a 400 validation_failed for every caller, before any gate
// (grant-independent).
func (h *Handler) requireNoQueryParams(w http.ResponseWriter, r *http.Request) bool {
	if len(r.URL.Query()) > 0 {
		h.writeValidationError(w)
		return false
	}
	return true
}

// createApplicationBody is the decoded canonical application-creation body
// (the OpenAPI ApplicationCreate schema). The field set is closed:
// additionalProperties false.
type createApplicationBody struct {
	Slug               string
	DisplayName        string
	SourceLocale       string
	Languages          []applications.LanguageInput
	InitialOwnerUserID string
	Namespaces         []applications.NamespaceInput
	Environments       []applications.EnvironmentInput
}

// decodeCreateBody reads and strictly parses the canonical
// application-creation body. Parsing uses the production canonical codec's
// strict parser (canonical.Parse), which rejects duplicate object names,
// invalid UTF-8, surrogates, and floating-point/exponent/unsafe numbers
// without requiring canonical byte order — the x-api008-ordinary-json
// pre-idempotency checks. Unknown fields are rejected (the body schema is
// closed). A malformed body is a 400; a body over the size bound is a 413.
func (h *Handler) decodeCreateBody(w http.ResponseWriter, r *http.Request) (createApplicationBody, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCreateBodyBytes+1))
	if err != nil {
		h.writeValidationError(w)
		return createApplicationBody{}, false
	}
	if len(raw) > maxCreateBodyBytes {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, messagePayloadTooLarge, false, 0)
		return createApplicationBody{}, false
	}
	parsed, err := canonical.Parse(raw)
	if err != nil {
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return createApplicationBody{}, false
	}
	object, ok := parsed.(canonical.Object)
	if !ok {
		h.writeValidationError(w)
		return createApplicationBody{}, false
	}
	var body createApplicationBody
	for name, value := range object {
		switch name {
		case "applicationSlug":
			text, ok := value.(string)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.Slug = text
		case "displayName":
			text, ok := value.(string)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.DisplayName = text
		case "sourceLocale":
			text, ok := value.(string)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.SourceLocale = text
		case "initialOwnerUserId":
			text, ok := value.(string)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.InitialOwnerUserID = text
		case "languages":
			languages, ok := h.decodeLanguages(value)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.Languages = languages
		case "namespaces":
			namespaces, ok := h.decodeNamespaces(value)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.Namespaces = namespaces
		case "environments":
			environments, ok := h.decodeEnvironments(value)
			if !ok {
				h.writeValidationError(w)
				return createApplicationBody{}, false
			}
			body.Environments = environments
		default:
			// Closed schema: unknown fields are rejected (API-006).
			h.writeValidationError(w)
			return createApplicationBody{}, false
		}
	}
	// Required fields (the OpenAPI ApplicationCreate schema): applicationSlug,
	// displayName, sourceLocale, languages.
	for _, required := range []string{"applicationSlug", "displayName", "sourceLocale", "languages"} {
		if _, present := object[required]; !present {
			h.writeValidationError(w)
			return createApplicationBody{}, false
		}
	}
	return body, true
}

// decodeLanguages decodes the languages array (LanguageInput items: locale
// required, custom required, displayName/catalogVersion optional and
// ignored — the production schema carries no per-application language
// display-name column and the Google Translate mapping is catalog-owned,
// ADR-0008).
func (h *Handler) decodeLanguages(value any) ([]applications.LanguageInput, bool) {
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	languages := make([]applications.LanguageInput, 0, len(items))
	for _, item := range items {
		object, ok := item.(canonical.Object)
		if !ok {
			return nil, false
		}
		var language applications.LanguageInput
		var haveLocale, haveCustom bool
		for name, fieldValue := range object {
			switch name {
			case "locale":
				text, ok := fieldValue.(string)
				if !ok {
					return nil, false
				}
				language.Locale = text
				haveLocale = true
			case "custom":
				flag, ok := fieldValue.(bool)
				if !ok {
					return nil, false
				}
				language.Custom = flag
				haveCustom = true
			case "displayName", "catalogVersion":
				// Optional and ignored at creation: display names resolve
				// from the catalog; the catalog version is the server's
				// immutable snapshot (ADR-0008).
			default:
				return nil, false
			}
		}
		if !haveLocale || !haveCustom {
			return nil, false
		}
		languages = append(languages, language)
	}
	return languages, true
}

// decodeNamespaces decodes the namespaces array (NamespaceInput items:
// namespaceSlug and displayName required).
func (h *Handler) decodeNamespaces(value any) ([]applications.NamespaceInput, bool) {
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	namespaces := make([]applications.NamespaceInput, 0, len(items))
	for _, item := range items {
		object, ok := item.(canonical.Object)
		if !ok {
			return nil, false
		}
		var namespace applications.NamespaceInput
		var haveSlug, haveName bool
		for name, fieldValue := range object {
			switch name {
			case "namespaceSlug":
				text, ok := fieldValue.(string)
				if !ok {
					return nil, false
				}
				namespace.Slug = text
				haveSlug = true
			case "displayName":
				text, ok := fieldValue.(string)
				if !ok {
					return nil, false
				}
				namespace.DisplayName = text
				haveName = true
			default:
				return nil, false
			}
		}
		if !haveSlug || !haveName {
			return nil, false
		}
		namespaces = append(namespaces, namespace)
	}
	return namespaces, true
}

// decodeEnvironments decodes the environments array (EnvironmentInput items:
// environmentSlug and displayName required, position optional and ignored —
// initial environments append in request order, DOM-006).
func (h *Handler) decodeEnvironments(value any) ([]applications.EnvironmentInput, bool) {
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	environments := make([]applications.EnvironmentInput, 0, len(items))
	for _, item := range items {
		object, ok := item.(canonical.Object)
		if !ok {
			return nil, false
		}
		var environment applications.EnvironmentInput
		var haveSlug, haveName bool
		for name, fieldValue := range object {
			switch name {
			case "environmentSlug":
				text, ok := fieldValue.(string)
				if !ok {
					return nil, false
				}
				environment.Slug = text
				haveSlug = true
			case "displayName":
				text, ok := fieldValue.(string)
				if !ok {
					return nil, false
				}
				environment.DisplayName = text
				haveName = true
			case "position":
				// Optional and ignored at creation: initial environments
				// append in request order (DOM-006 linear order).
			default:
				return nil, false
			}
		}
		if !haveSlug || !haveName {
			return nil, false
		}
		environments = append(environments, environment)
	}
	return environments, true
}

// validateCreateBody performs the grant-independent domain validation of the
// decoded body BEFORE the authorization gate (ADR-0030 round-1 F1). The
// service re-validates identically as defense in depth for non-HTTP callers.
//
// Scope note (P2-013 round-1 quality M4): this pre-gate pass covers the
// request SHAPE only — slug/locale/display-name grammar, duplicate
// detection, item caps, and source-locale membership. Catalog resolution
// (language_not_in_catalog, locale_use_catalog_entry) exists only in the
// service and runs AFTER the authorization gate on the HTTP path, so those
// two error codes are grant-dependent (a non-admin caller receives 403
// before the catalog check fires). This is the documented residual: catalog
// resolution requires the server-side catalog, which the handler does not
// hold; moving it pre-gate would require injecting the catalog into the
// handler, duplicating the service's copy.
func (h *Handler) validateCreateBody(w http.ResponseWriter, body createApplicationBody) bool {
	if err := domain.ValidateSlug(body.Slug); err != nil {
		h.writeValidationError(w)
		return false
	}
	if err := domain.ValidateDisplayName(body.DisplayName); err != nil {
		h.writeValidationError(w)
		return false
	}
	if len(body.Languages) == 0 {
		h.writeValidationError(w)
		return false
	}
	// Item caps (P2-013 round-1 PERF MAJOR-2a): mirrored from the service's
	// validateCommand so the 400 is grant-independent on the HTTP path.
	if len(body.Languages) > applications.MaxCreateLanguages ||
		len(body.Namespaces) > applications.MaxCreateNamespaces ||
		len(body.Environments) > applications.MaxCreateEnvironments {
		h.writeValidationError(w)
		return false
	}
	seenLocales := make(map[string]struct{}, len(body.Languages))
	for _, language := range body.Languages {
		if err := domain.ValidateLocale(language.Locale); err != nil {
			h.writeValidationError(w)
			return false
		}
		if _, duplicate := seenLocales[language.Locale]; duplicate {
			h.writeValidationError(w)
			return false
		}
		seenLocales[language.Locale] = struct{}{}
	}
	if err := domain.ValidateLocale(body.SourceLocale); err != nil {
		h.writeValidationError(w)
		return false
	}
	if _, ok := seenLocales[body.SourceLocale]; !ok {
		h.writeValidationError(w)
		return false
	}
	seenNamespaces := make(map[string]struct{}, len(body.Namespaces))
	for _, namespace := range body.Namespaces {
		if err := domain.ValidateSlug(namespace.Slug); err != nil {
			h.writeValidationError(w)
			return false
		}
		if err := domain.ValidateDisplayName(namespace.DisplayName); err != nil {
			h.writeValidationError(w)
			return false
		}
		if _, duplicate := seenNamespaces[namespace.Slug]; duplicate {
			h.writeValidationError(w)
			return false
		}
		seenNamespaces[namespace.Slug] = struct{}{}
	}
	seenEnvironments := make(map[string]struct{}, len(body.Environments))
	for _, environment := range body.Environments {
		if err := domain.ValidateSlug(environment.Slug); err != nil {
			h.writeValidationError(w)
			return false
		}
		if err := domain.ValidateDisplayName(environment.DisplayName); err != nil {
			h.writeValidationError(w)
			return false
		}
		if _, duplicate := seenEnvironments[environment.Slug]; duplicate {
			h.writeValidationError(w)
			return false
		}
		seenEnvironments[environment.Slug] = struct{}{}
	}
	return true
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
func setReplayHeaders(w http.ResponseWriter, replayed bool, result applications.CreateApplicationResult) {
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	w.Header().Set("Idempotency-Payload-Hash", result.Record.PayloadHash)
	w.Header().Set("Idempotency-Expires-At", formatAPITimestamp(result.Record.ExpiresAt))
}

// recordCompletedAt renders the record's completion instant for the envelope,
// falling back to the handler clock only defensively (every completed record
// carries CompletedAt on both the first-execution and replay paths).
func (h *Handler) recordCompletedAt(result applications.CreateApplicationResult) string {
	if result.Record.CompletedAt != nil {
		return formatAPITimestamp(*result.Record.CompletedAt)
	}
	return formatAPITimestamp(h.errors.now())
}

// writeMutationOutcome renders one recorded mutation outcome (a success or a
// known domain failure that reached the API-008 primitive) using the OpenAPI
// x-api008-replay-contract rule:
//
//   - First-execution success → 201 mutation-result-v1, Idempotency-Replayed:
//     false.
//   - First-execution recorded failure → the recorded status with the
//     structured error envelope, Idempotency-Replayed: false.
//   - Replay → the original status with the idempotent-replay-v1 envelope,
//     Idempotency-Replayed: true, and the bounded failure metadata when the
//     original status is >= 400.
//
// The recorded summary is replayed byte-identical (API-008); its state field
// retains the service-level code while error.code / failure.code carry the
// mapped contract registry code (see mapServiceCode).
func (h *Handler) writeMutationOutcome(w http.ResponseWriter, operation string, result applications.CreateApplicationResult) {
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
func (h *Handler) writeFirstSuccess(w http.ResponseWriter, operation string, result applications.CreateApplicationResult) {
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
func (h *Handler) writeRecordedFailure(w http.ResponseWriter, result applications.CreateApplicationResult) {
	ce := mapServiceCode(result.Code)
	status := result.Status
	setReplayHeaders(w, false, result)
	h.errors.write(w, status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds)
}

// writeReplayEnvelope renders the idempotent-replay-v1 envelope for a replay
// of a recorded outcome, with the original status and the bounded non-secret
// summary. A recorded failure (original status >= 400) adds the failure
// object with the mapped contract code and the recorded retry metadata.
func (h *Handler) writeReplayEnvelope(w http.ResponseWriter, operation string, result applications.CreateApplicationResult) {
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

// handleCreateApplication creates one application with its full explicit
// aggregate in one transaction (DOM-003). Instance-administrator-only
// (AUTH-010, RD-002): the AuthorizeInstance gate decides application.create
// before the service is called, and the service re-authorizes as defense in
// depth. Application access administrators cannot create applications or gain
// installation-wide powers; API-key subjects never hold instance powers.
func (h *Handler) handleCreateApplication(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) {
		return
	}
	body, ok := h.decodeCreateBody(w, r)
	if !ok {
		return
	}
	// Grant-independent domain validation BEFORE the gate (ADR-0030 round-1
	// F1): a caller without the instance-administrator marker receives the
	// same 400 as an authorized caller for every malformed input, never a
	// gate 403 that leaks which validation rule fired.
	if !h.validateCreateBody(w, body) {
		return
	}
	// The AUTH-010 instance-administrator boundary: only the
	// instance-administrator marker satisfies application.create. Denial is
	// 403 permission_denied in every policy mode (instance routes are not
	// single-resource lookups, so the anti-enumeration 404 shape does not
	// apply).
	if !h.enforcer.AuthorizeInstance(w, r, authz.ActionCreateApplication) {
		return
	}
	subject, ok := reqscope.SubjectFromContext(r.Context())
	if !ok {
		// Defense in depth: every gate already refused a request with no
		// identity, so this must never fire after a passed gate.
		h.errors.write(w, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired,
			"authentication is required", false, 0)
		return
	}
	result, err := h.service.CreateApplication(r.Context(), applications.Actor{Subject: subject}, applications.CreateApplicationCommand{
		Slug:               body.Slug,
		DisplayName:        body.DisplayName,
		SourceLocale:       body.SourceLocale,
		Languages:          body.Languages,
		InitialOwnerUserID: body.InitialOwnerUserID,
		Namespaces:         body.Namespaces,
		Environments:       body.Environments,
		IdempotencyKey:     r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, applications.OperationCreateApplication, result)
}
