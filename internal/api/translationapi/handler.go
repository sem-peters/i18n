package translationapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/translations"
)

// maxValueBodyBytes bounds one single-value write request body. P2-009
// round-1 (quality minor 3 / ux minor 7): the bound must admit every VALID
// value in its worst-case JSON string encoding — each of the DOM-013 1 MiB
// value bytes can escape to a 6-byte \u00XX sequence — plus the envelope
// fields, so the bound is 6× the value limit plus slack. A body beyond it
// cannot contain a valid value and is a 413 payload_too_large before any
// parsing; a valid 1 MiB value of control characters (≈6 MiB escaped) now
// parses and validates instead of being wrongly rejected.
const maxValueBodyBytes = 6*domain.MaxTranslationValueBytes + 64*1024

// Handler is the canonical translation HTTP surface (P2-009). It mounts the
// internal/translations service behind the reqscope fail-closed gates and
// renders the contract envelopes. The zero value is not usable; construct one
// with NewHandler.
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
	service  *translations.Service
	enforcer *reqscope.Enforcer
	errors   *errorWriter
	// exportValidators caches export representation validators by revision
	// vector so conditional export polls can answer 304 without re-reading or
	// re-marshaling content (P3-001 round-1 MAJOR-4). The zero value is ready
	// to use; see export.go.
	exportValidators exportValidatorCache

	// P3-008 bulk overload controls (SEC-004, PERF-002). Nil fields disable
	// the corresponding control (the zero-value Handler behaves exactly as
	// before P3-008); the composition root wires them from configuration.
	// exportSemaphore bounds concurrent export materializations; a saturated
	// semaphore answers 503 overloaded with Retry-After.
	exportSemaphore *overload.Semaphore
	// exportRateLimit is the per-subject export token bucket; an exhausted
	// bucket answers 429 rate_limited with Retry-After.
	exportRateLimit *overload.BucketManager
	// writeRateLimit is the per-subject bulk upsert token bucket.
	writeRateLimit *overload.BucketManager
	// exportTimeout bounds one export handler invocation; zero disables the
	// timeout.
	exportTimeout time.Duration
	// exportTimeoutContext builds the deadline-bound request context of the
	// export timeout gate. Nil selects the production default
	// (context.WithTimeout); tests inject a controllable deadline through
	// WithExportTimeoutContext (P4-003 round-D close-out seam: real-time
	// context deadlines cannot be proven deterministically under the
	// no-wall-clock test rule). The write-timeout gate is unaffected.
	exportTimeoutContext func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc)
	// writeTimeout bounds one bulk upsert handler invocation; zero disables
	// the timeout.
	writeTimeout time.Duration
	// maxBulkBodyBytes bounds one bulk upsert request body on the wire; zero
	// selects the package default (maxBulkUpsertBodyBytes).
	maxBulkBodyBytes int64
	// maxExactReplaceBodyBytes bounds one exact-replace desired-payload
	// request body on the wire (P4-007, DFF-006 bounded memory); zero selects
	// the normative ceiling (translations.MaxExactReplaceBodyBytes).
	// Configuration may lower the cap but never raise it above the ceiling.
	maxExactReplaceBodyBytes int64
	// exactReplaceBodySemaphore is the P4-007 fix-round (ruling M-1) DEDICATED
	// small concurrency bound for exact-replace body-buffering work — the wire
	// read plus the single-pass parse, the window where the raw body and the
	// staged representation coexist. It is deliberately NOT the export
	// semaphore: the export semaphore may still bound the operation count,
	// while this bound caps how many large bodies are buffered and parsed
	// concurrently (bounded memory = payload size × a small proven constant ×
	// this slot count). A saturated semaphore answers 503 overloaded with
	// Retry-After. Nil disables the control; NewHandler installs the default
	// (defaultExactReplaceBodyConcurrency slots) so every composition root
	// gets the DFF-006 enforcement without extra wiring.
	exactReplaceBodySemaphore *overload.Semaphore
	// retryAfterSeconds is the Retry-After hint emitted on 429/503 overload
	// responses; zero selects the package default.
	retryAfterSeconds int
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

// WithExportConcurrencyLimit sets the P3-008 export concurrency semaphore
// (SEC-004). A saturated semaphore answers 503 overloaded with Retry-After.
// A nil semaphore disables the control.
func WithExportConcurrencyLimit(sem *overload.Semaphore) Option {
	return func(h *Handler) {
		h.exportSemaphore = sem
	}
}

// WithExportRateLimit sets the P3-008 per-subject export token bucket
// (SEC-004). An exhausted bucket answers 429 rate_limited with Retry-After.
// A nil manager disables the control.
func WithExportRateLimit(mgr *overload.BucketManager) Option {
	return func(h *Handler) {
		h.exportRateLimit = mgr
	}
}

// WithWriteRateLimit sets the P3-008 per-subject bulk upsert token bucket
// (SEC-004). An exhausted bucket answers 429 rate_limited with Retry-After.
// A nil manager disables the control.
func WithWriteRateLimit(mgr *overload.BucketManager) Option {
	return func(h *Handler) {
		h.writeRateLimit = mgr
	}
}

// WithExportTimeout sets the P3-008 export handler timeout (SEC-004). Zero
// disables the timeout.
func WithExportTimeout(timeout time.Duration) Option {
	return func(h *Handler) {
		h.exportTimeout = timeout
	}
}

// WithExportTimeoutContext overrides the deadline-context constructor of the
// export timeout gate (SEC-004). The production default is
// context.WithTimeout; tests inject a controllable deadline so the gate can
// be proven deterministically under the no-wall-clock rule (P4-003 round-D
// close-out: real-time context deadlines are not deterministically testable
// at suite scope). Nil keeps the production default. The write-timeout gate
// (bulk upsert) is unaffected.
func WithExportTimeoutContext(build func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc)) Option {
	return func(h *Handler) {
		if build != nil {
			h.exportTimeoutContext = build
		}
	}
}

// exportTimeoutCtx builds the deadline-bound request context of one
// export/preview handler invocation under the export timeout gate, through
// the injected constructor when present and the production default
// (context.WithTimeout) otherwise.
func (h *Handler) exportTimeoutCtx(parent context.Context) (context.Context, context.CancelFunc) {
	build := h.exportTimeoutContext
	if build == nil {
		build = context.WithTimeout
	}
	return build(parent, h.exportTimeout)
}

// WithWriteTimeout sets the P3-008 bulk upsert handler timeout (SEC-004).
// Zero disables the timeout.
func WithWriteTimeout(timeout time.Duration) Option {
	return func(h *Handler) {
		h.writeTimeout = timeout
	}
}

// WithMaxBulkBodyBytes sets the P3-008 configurable bulk upsert wire body
// limit (SEC-004). Zero selects the package default (maxBulkUpsertBodyBytes).
func WithMaxBulkBodyBytes(limit int64) Option {
	return func(h *Handler) {
		h.maxBulkBodyBytes = limit
	}
}

// WithMaxExactReplaceBodyBytes sets the P4-007 configurable exact-replace
// desired-payload wire body limit (DFF-006 bounded memory; ADR-0056). Zero
// selects the normative ceiling (translations.MaxExactReplaceBodyBytes); a
// value above the ceiling is clamped down — configuration may lower the cap to
// shed load earlier but never weaken the normative bound.
func WithMaxExactReplaceBodyBytes(limit int64) Option {
	return func(h *Handler) {
		h.maxExactReplaceBodyBytes = limit
	}
}

// exactReplaceBodyLimit returns the effective exact-replace wire body cap:
// the configured value clamped to the normative ceiling, or the ceiling when
// unconfigured.
func (h *Handler) exactReplaceBodyLimit() int64 {
	limit := h.maxExactReplaceBodyBytes
	if limit <= 0 || limit > translations.MaxExactReplaceBodyBytes {
		return translations.MaxExactReplaceBodyBytes
	}
	return limit
}

// defaultExactReplaceBodyConcurrency is the P4-007 fix-round (ruling M-1)
// default dedicated concurrency bound for exact-replace body-buffering work:
// 4 slots — small enough that 4 concurrent (64 MiB wire body + staged
// representation) windows stay a small fraction of the PERF-004 reference
// node's memory, large enough not to serialize legitimate traffic.
const defaultExactReplaceBodyConcurrency = 4

// WithExactReplaceBodyConcurrencyLimit sets the dedicated concurrency bound
// for exact-replace body-buffering work (P4-007 fix-round ruling M-1,
// ADR-0056): the semaphore bounding the wire-read + single-pass-parse window
// of the two exact-replace routes. A saturated bound answers 503 overloaded
// with Retry-After. A nil semaphore disables the control (not recommended:
// this bound is the DFF-006 bounded-memory enforcement point for body
// buffering). Without this option NewHandler installs the default
// (defaultExactReplaceBodyConcurrency slots), so every composition root gets
// the enforcement without extra wiring; production wiring may substitute a
// configured semaphore exactly like WithExportConcurrencyLimit.
func WithExactReplaceBodyConcurrencyLimit(sem *overload.Semaphore) Option {
	return func(h *Handler) {
		h.exactReplaceBodySemaphore = sem
	}
}

// WithRetryAfterSeconds sets the P3-008 Retry-After hint emitted on 429
// rate_limited and 503 overloaded responses (SEC-004). Zero selects the
// package default.
func WithRetryAfterSeconds(seconds int) Option {
	return func(h *Handler) {
		h.retryAfterSeconds = seconds
	}
}

// NewHandler builds the translation HTTP surface over the service and the
// reqscope enforcer. Both are required; a nil dependency is a programmer
// error that fails at composition time.
func NewHandler(service *translations.Service, enforcer *reqscope.Enforcer, options ...Option) (*Handler, error) {
	if service == nil {
		return nil, errors.New("translationapi: handler requires a translation service")
	}
	if enforcer == nil {
		return nil, errors.New("translationapi: handler requires a reqscope enforcer")
	}
	h := &Handler{service: service, enforcer: enforcer, errors: newErrorWriter()}
	// P4-007 fix-round ruling M-1: the dedicated exact-replace body-buffering
	// bound defaults to 4 slots so every composition root gets the DFF-006
	// bounded-memory enforcement without extra wiring; options may override
	// or disable it.
	h.exactReplaceBodySemaphore = overload.NewSemaphore(defaultExactReplaceBodyConcurrency)
	for _, option := range options {
		option(h)
	}
	return h, nil
}

// Routes mounts the published translation endpoints on one ServeMux.
// The route patterns are the exported internal/translations Route* constants
// — the same strings the mutations hash into the ADR-0011 payload envelope —
// so the mounted route and the hashed route template are identical by
// construction. The composition root wraps the returned handler with the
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

// RegisterRoutes registers the published translation endpoints on the
// provided ServeMux. It is the composition-root mounting seam added in P2-014;
// Routes delegates to it so the route registration has a single source of
// truth. The patterns are byte-identical to what Routes() registered before
// the refactor, so existing mounted-routes tests are unaffected.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT "+translations.RouteKey, h.handlePutKey)
	mux.HandleFunc("GET "+translations.RouteKey, h.handleGetKey)
	mux.HandleFunc("DELETE "+translations.RouteKey, h.handleDeleteKey)
	mux.HandleFunc("PUT "+translations.RouteKeyValue, h.handlePutValue)
	mux.HandleFunc("GET "+translations.RouteKeyValue, h.handleGetValue)
	mux.HandleFunc("DELETE "+translations.RouteKeyValue, h.handleDeleteValue)
	mux.HandleFunc("GET "+translations.RouteKeys, h.handleListCells)
	// P3-005: the atomic canonical bulk upsert endpoint (API-004, API-006).
	mux.HandleFunc("POST "+translations.RouteBulkUpsert, h.handleBulkUpsert)
	// P3-001: the revisioned snapshot export endpoints (API-002, DOM-011).
	// The Go 1.22 "GET" patterns also match HEAD, which the export handlers
	// answer with identical headers and no body.
	mux.HandleFunc("GET "+translations.RouteEnvironmentExport, h.handleExportEnvironment)
	mux.HandleFunc("GET "+translations.RouteNamespaceExport, h.handleExportNamespace)
	// P3-004: the per-locale nested JSON convenience export endpoints
	// (API-007). Same GET/HEAD semantics as the canonical exports.
	mux.HandleFunc("GET "+translations.RouteLocaleExport, h.handleExportLocale)
	mux.HandleFunc("GET "+translations.RouteNamespaceLocaleExport, h.handleExportNamespaceLocale)
	// P4-002: the directional diff presentation endpoints (DFF-002,
	// API-001) — summary counts, paginated value details, key summaries,
	// and the full diff export, all under one snapshot identity.
	mux.HandleFunc("GET "+translations.RouteDiffSummary, h.handleDiffSummary)
	mux.HandleFunc("GET "+translations.RouteDiffValues, h.handleDiffValues)
	mux.HandleFunc("GET "+translations.RouteDiffKeys, h.handleDiffKeys)
	mux.HandleFunc("GET "+translations.RouteDiffExport, h.handleDiffExport)
	// P4-003: the registered diff-preview endpoint (OpenAPI operationId
	// previewDiff) — the idempotency-integrated
	// preview issuance that returns the summary counts, the paginated
	// value details, and the opaque receipt under one snapshot identity.
	mux.HandleFunc("POST "+translations.RouteDiffPreview, h.handleDiffPreview)
	// P4-003 (ruling R-F, ADR-0053): the receipt-bound review session routes
	// — subsequent paginated value/key pages and the full export REQUIRE the
	// X-I18N-Receipt capability the preview issued.
	mux.HandleFunc("GET "+translations.RouteDiffPreviewValues, h.handlePreviewDiffValues)
	mux.HandleFunc("GET "+translations.RouteDiffPreviewKeys, h.handlePreviewDiffKeys)
	mux.HandleFunc("GET "+translations.RouteDiffPreviewExport, h.handlePreviewDiffExport)
	// P4-006: the registered copy endpoints (OpenAPI operationIds
	// previewPreviousCopy and applyPreviousCopy) — the atomic
	// previous-environment copy: the preview issuance (exclusively through
	// PlanPreviousCopy, coordinator pin 1) and the one-transaction apply with
	// in-transaction authorization revalidation (pin 5), predecessor
	// re-resolution (pin 3), receipt consumption, staged set-based writes
	// (DFF-006), and exactly one environment-replaced outbox event (RT-003).
	mux.HandleFunc("POST "+translations.RouteCopyPreviousPreview, h.handleCopyPreviousPreview)
	mux.HandleFunc("POST "+translations.RouteCopyPreviousApply, h.handleCopyPreviousApply)
	// P4-007: the registered exact-replace endpoints (OpenAPI operationIds
	// previewExactReplace and applyExactReplace) — the complete canonical
	// exact replace: the preview issuance (the desired-state payload diffed
	// against the current target under one snapshot identity, DFF-007) and
	// the R-A three-phase apply with in-transaction authorization
	// revalidation (AUTH-003 exact-replace row), bound-revision
	// revalidation, receipt consumption (desired-payload and change-set
	// hashes), staged set-based writes (DFF-006), and exactly one
	// environment-replaced outbox event (RT-003).
	mux.HandleFunc("POST "+translations.RouteExactReplacePreview, h.handleExactReplacePreview)
	mux.HandleFunc("POST "+translations.RouteExactReplaceApply, h.handleExactReplaceApply)
}

// requestScope is the validated, resolved, and authorized target of one
// request. The path fields are populated by validatePathParams; application
// and actor are populated by resolveAndAuthorize.
type requestScope struct {
	application domain.Application
	actor       translations.Actor
	ctx         context.Context // carries the resolved application (F5) plus the request's values
	appSlug     string
	environment string
	namespace   string
	key         string
	locale      string
}

// validatePathParams extracts and validates the path parameters, returning a
// requestScope carrying the raw values. Validation runs BEFORE any
// authorization gate so malformed input answers 400 validation_failed
// regardless of the caller's grants — the grant-independent error contract of
// ADR-0030 round-1 F1. (Without this, a malformed environment slug would
// reach the engine's scope matching and default-deny to a grant-dependent
// 403 before the service's own validation could answer 400.)
func (h *Handler) validatePathParams(w http.ResponseWriter, r *http.Request, needKey, needLocale bool) (requestScope, bool) {
	scope := requestScope{
		appSlug:     r.PathValue("applicationSlug"),
		environment: r.PathValue("environmentSlug"),
		namespace:   r.PathValue("namespaceSlug"),
		key:         r.PathValue("translationKey"),
		locale:      r.PathValue("locale"),
	}
	valid := domain.ValidateSlug(scope.appSlug) == nil &&
		domain.ValidateSlug(scope.environment) == nil &&
		domain.ValidateSlug(scope.namespace) == nil
	if needKey {
		valid = valid && domain.ValidateTranslationKey(scope.key) == nil
	}
	if needLocale {
		valid = valid && domain.ValidateLocale(scope.locale) == nil
	}
	if !valid {
		h.writeValidationError(w)
		return requestScope{}, false
	}
	return scope, true
}

// resolveAndAuthorize resolves the application slug and authorizes the
// action, filling scope.application and scope.actor. Resolution applies the
// fixed 404 for unknown slugs and the cross-application API-key bind at
// resolution time (ADR-0035 section 5). Writes authorize through
// AuthorizeDirect — an AUTH-009 direct write fails wholly with 403 on denial,
// never 404. Reads authorize through AuthorizeSingle — a single-resource
// lookup answers the fixed 404 under the anti-enumeration policy, 403
// without it. On failure the contract response is already written.
func (h *Handler) resolveAndAuthorize(w http.ResponseWriter, r *http.Request, scope *requestScope, action authz.Action, write bool) bool {
	application, ok := h.enforcer.ResolveApplication(w, r, scope.appSlug)
	if !ok {
		return false
	}
	scope.application = application
	if write {
		if !h.enforcer.AuthorizeDirect(w, r, action, application.ID,
			[]reqscope.ResourceRef{{Environment: scope.environment, Namespace: scope.namespace}}) {
			return false
		}
	} else {
		if !h.enforcer.AuthorizeSingle(w, r, action, application.ID, scope.environment, scope.namespace) {
			return false
		}
	}
	return h.bindActor(w, r, scope)
}

// bindActor completes one authorized request scope: it reads the authenticated
// subject every gate already established, fills scope.actor, and carries the
// resolved application into the service calls so the service skips its
// duplicate BySlug read (P2-009 round-1 F5; the service verifies the
// carrier's slug against each command before trusting it). It is shared by
// resolveAndAuthorize, resolveAndAuthorizeBulk, and resolveAndAuthorizeExport
// (round-1 minor: the export path duplicated this boilerplate). On failure
// the contract response is already written.
func (h *Handler) bindActor(w http.ResponseWriter, r *http.Request, scope *requestScope) bool {
	subject, ok := reqscope.SubjectFromContext(r.Context())
	if !ok {
		// Defense in depth: every gate already refused a request with no
		// identity, so this must never fire after a passed gate.
		h.errors.write(w, http.StatusUnauthorized, reqscope.CodeAuthenticationRequired,
			"authentication is required", false, 0)
		return false
	}
	scope.actor = translations.Actor{Subject: subject}
	scope.ctx = translations.WithResolvedApplication(r.Context(), scope.application)
	return true
}

// writeValidationError emits the grant-independent 400 validation_failed
// envelope for malformed path/query/body input.
func (h *Handler) writeValidationError(w http.ResponseWriter) {
	h.errors.write(w, http.StatusBadRequest, CodeValidationFailed, messageValidationFailed, false, 0)
}

// requireNoQueryParams enforces the closed query contract for the operations
// that declare no query parameters in the OpenAPI document (every operation
// except listTranslationCells): any query parameter is a 400
// validation_failed for every caller, before any gate (grant-independent;
// P2-009 round-1 quality minor 7 — unknown query parameters were silently
// ignored on mutations).
func (h *Handler) requireNoQueryParams(w http.ResponseWriter, r *http.Request) bool {
	if len(r.URL.Query()) > 0 {
		h.writeValidationError(w)
		return false
	}
	return true
}

// requireNoRequestBody enforces the closed body contract for the operations
// that declare no requestBody in the OpenAPI document (every operation except
// putTranslationValue): any request-body byte is a 400 validation_failed for
// every caller, before any gate (grant-independent; P2-009 round-1 ux minor 5
// — PUT key and the DELETEs silently ignored request bodies). At most one
// byte is read, so chunked encodings (ContentLength -1) are covered too.
func (h *Handler) requireNoRequestBody(w http.ResponseWriter, r *http.Request) bool {
	var probe [1]byte
	n, err := r.Body.Read(probe[:])
	if n > 0 || (err != nil && err != io.EOF) {
		h.writeValidationError(w)
		return false
	}
	return true
}

// writeServiceError maps a pre-execution rejection (a non-nil service error:
// input validation, application resolution, authorization, or an idempotency
// primitive rejection) onto the structured error envelope. Per the OpenAPI
// x-api008-replay-contract rule these are pre-record rejections: they carry
// NO Idempotency-* replay headers.
//
// P3-008 round-1: passes the handler's configured retryAfterSeconds to
// mapError so every 503 overloaded path (snapshot saturation, handler
// timeout) honors the same configured Retry-After value.
func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	ce := mapError(err, h.effectiveRetryAfterSeconds())
	h.errors.writeDetailed(w, ce.Status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds, ce.Details)
}

// setReplayHeaders sets the API-008 replay-contract headers required on every
// recorded outcome (first execution and replay): Idempotency-Replayed,
// Idempotency-Payload-Hash, and Idempotency-Expires-At. It takes the record
// metadata directly so every recorded-outcome flow (mutations and the P4-003
// preview issuance) shares one header contract.
func setReplayHeaders(w http.ResponseWriter, replayed bool, record translations.MutationRecordMeta) {
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	w.Header().Set("Idempotency-Payload-Hash", record.PayloadHash)
	w.Header().Set("Idempotency-Expires-At", formatAPITimestamp(record.ExpiresAt))
}

// recordCompletedAt renders the record's completion instant for the envelope,
// falling back to the handler clock only defensively (every completed record
// carries CompletedAt on both the first-execution and replay paths).
func (h *Handler) recordCompletedAt(result translations.MutationResult) string {
	if result.Record.CompletedAt != nil {
		return formatAPITimestamp(*result.Record.CompletedAt)
	}
	return formatAPITimestamp(h.errors.now())
}

// writeMutationOutcome renders one recorded mutation outcome (a success or a
// known domain failure that reached the API-008 primitive) using the OpenAPI
// x-api008-replay-contract rule:
//
//   - First-execution success → 200 mutation-result-v1, Idempotency-Replayed:
//     false.
//   - First-execution recorded failure → the recorded status with the
//     structured error envelope (firstErrorMediaType), Idempotency-Replayed:
//     false.
//   - Replay → the original status with the idempotent-replay-v1 envelope,
//     Idempotency-Replayed: true, and the bounded failure metadata when the
//     original status is >= 400.
//
// The recorded summary is replayed byte-identical (API-008); its state field
// retains the service-level code while error.code / failure.code carry the
// mapped contract registry code (see mapServiceCode).
func (h *Handler) writeMutationOutcome(w http.ResponseWriter, operation string, result translations.MutationResult) {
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
func (h *Handler) writeFirstSuccess(w http.ResponseWriter, operation string, result translations.MutationResult) {
	summary, err := canonical.Parse(result.Summary)
	if err != nil {
		h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	setReplayHeaders(w, false, result.Record)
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
// domain outcome with status >= 400, such as a 409 value_version_conflict or
// a 404 translation_key_not_found) as the structured error envelope with the
// replay-contract headers and Idempotency-Replayed: false. The HTTP status is
// the recorded status; the code is mapped onto the contract registry (per
// mapServiceCode, every recordable code now carries agreeing statuses —
// P2-009 round-1 ux minor 8).
func (h *Handler) writeRecordedFailure(w http.ResponseWriter, result translations.MutationResult) {
	ce := mapServiceCode(result.Code)
	// writeMutationOutcome only routes Status >= 400 outcomes here, so the
	// recorded status is always a failure status (P2-009 round-1 quality
	// minor 6: the former defensive re-derivation was unreachable).
	status := result.Status
	setReplayHeaders(w, false, result.Record)
	// P4-007 round-2 (coordinator ruling D-44): the recorded summary is the
	// single persisted source of truth, so the structured details of a
	// recorded completeness rejection are extracted from it and rendered on
	// the first-execution wire exactly like the fresh path renders them (and
	// exactly like the replay envelope carries them inside its summary).
	h.errors.writeDetailed(w, status, ce.Code, ce.Message, ce.Retryable, ce.RetryAfterSeconds, detailsFromSummary(result.Summary))
}

// detailsFromSummary extracts the structured rejection details a recorded
// summary carries (P4-007 round-2, ruling D-44). It is defensive by
// construction: any parse or shape anomaly yields nil, which renders the
// pre-existing always-empty details array — the wire shape for every summary
// that carries no details is unchanged.
func detailsFromSummary(summary []byte) []translations.ErrorDetail {
	if len(summary) == 0 {
		return nil
	}
	value, err := canonical.Parse(summary)
	if err != nil {
		return nil
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return nil
	}
	raw, ok := object["details"]
	if !ok {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	details := make([]translations.ErrorDetail, 0, len(items))
	for _, item := range items {
		entry, ok := item.(canonical.Object)
		if !ok {
			return nil
		}
		field, _ := entry["field"].(string)
		reason, _ := entry["reason"].(string)
		message, _ := entry["message"].(string)
		details = append(details, translations.ErrorDetail{Field: field, Reason: reason, Message: message})
	}
	return details
}

// writeReplayEnvelope renders the idempotent-replay-v1 envelope for a replay
// of a recorded outcome, with the original status and the bounded non-secret
// summary. A recorded failure (original status >= 400) adds the failure
// object with the mapped contract code and the recorded retry metadata.
func (h *Handler) writeReplayEnvelope(w http.ResponseWriter, operation string, result translations.MutationResult) {
	summary, err := canonical.Parse(result.Summary)
	if err != nil {
		h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	setReplayHeaders(w, true, result.Record)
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

// ---- Mutation handlers (API-008 idempotency; AUTH-003 content.write) ----

// handlePutKey creates environment-local key presence (DOM-007).
func (h *Handler) handlePutKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, false)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentWrite, true) {
		return
	}
	result, err := h.service.PutKey(scope.ctx, scope.actor, translations.PutKeyCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   scope.namespace,
		Key:             scope.key,
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, translations.OperationPutKey, result)
}

// handleDeleteKey removes environment-local key presence together with every
// value under the key (DOM-010 storage effect).
func (h *Handler) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, false)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentWrite, true) {
		return
	}
	result, err := h.service.DeleteKey(scope.ctx, scope.actor, translations.DeleteKeyCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   scope.namespace,
		Key:             scope.key,
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, translations.OperationDeleteKey, result)
}

// putValueBody is the decoded canonical single-value write body. Value is the
// exact opaque UTF-8 content (DOM-008); BaseVersion is the optional
// optimistic-concurrency precondition (DOM-011, RT-001, P2-008) — nil keeps
// the unconditional write, non-nil requires the stored per-value version to
// equal it (0 requires the value to be missing).
type putValueBody struct {
	Value       string
	BaseVersion *int64
}

// decodePutValueBody reads and strictly parses the canonical single-value
// write body. Parsing uses the production canonical codec's strict parser
// (canonical.Parse), which rejects duplicate object names, invalid UTF-8,
// surrogates, and floating-point/exponent/unsafe numbers without requiring
// canonical byte order — the x-api008-ordinary-json pre-idempotency checks.
// Unknown fields are rejected (the body schema is closed). A malformed body
// is a 400; a body over the size bound is a 413.
func (h *Handler) decodePutValueBody(w http.ResponseWriter, r *http.Request) (putValueBody, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxValueBodyBytes+1))
	if err != nil {
		h.writeValidationError(w)
		return putValueBody{}, false
	}
	if len(raw) > maxValueBodyBytes {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return putValueBody{}, false
	}
	parsed, err := canonical.Parse(raw)
	if err != nil {
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return putValueBody{}, false
	}
	object, ok := parsed.(canonical.Object)
	if !ok {
		h.writeValidationError(w)
		return putValueBody{}, false
	}
	var body putValueBody
	for name, value := range object {
		switch name {
		case "value":
			text, ok := value.(string)
			if !ok {
				h.writeValidationError(w)
				return putValueBody{}, false
			}
			body.Value = text
		case "baseVersion":
			number, ok := value.(canonical.Number)
			if !ok {
				h.writeValidationError(w)
				return putValueBody{}, false
			}
			baseVersion, err := strconv.ParseInt(string(number), 10, 64)
			if err != nil || baseVersion < 0 {
				h.writeValidationError(w)
				return putValueBody{}, false
			}
			body.BaseVersion = &baseVersion
		default:
			// Closed schema: unknown fields are rejected (API-006).
			h.writeValidationError(w)
			return putValueBody{}, false
		}
	}
	// The value field is required (a missing value is expressed with the
	// delete-value operation, not a null here).
	if _, present := object["value"]; !present {
		h.writeValidationError(w)
		return putValueBody{}, false
	}
	// Grant-independent domain validation of the value bytes BEFORE the gate
	// (the same validate-before-authorize order the service applies). P2-009
	// round-1 (perf nits): the value bytes are validated twice per write —
	// here and again inside the service — deliberately: the handler pass keeps
	// the 400 grant-independent (ADR-0030 round-1 F1) and the service pass is
	// defense in depth for non-HTTP callers. The scan is O(bytes) on a
	// ≤1 MiB value; correctness of the error ordering outweighs the duplicate
	// scan.
	if err := domain.ValidateTranslationValue(body.Value); err != nil {
		if errors.Is(err, domain.ErrTranslationValueTooLarge) {
			h.errors.write(w, http.StatusRequestEntityTooLarge, CodeValueTooLarge, messageValueTooLarge, false, 0)
			return putValueBody{}, false
		}
		h.writeValidationError(w)
		return putValueBody{}, false
	}
	return body, true
}

// handlePutValue supplies one exact opaque UTF-8 value (DOM-008), creating
// the key presence when absent, with the optional base-version
// compare-and-swap precondition (P2-008).
func (h *Handler) handlePutValue(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, true)
	if !ok {
		return
	}
	body, ok := h.decodePutValueBody(w, r)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentWrite, true) {
		return
	}
	result, err := h.service.PutValue(scope.ctx, scope.actor, translations.PutValueCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   scope.namespace,
		Key:             scope.key,
		Locale:          scope.locale,
		Value:           body.Value,
		BaseVersion:     body.BaseVersion,
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, translations.OperationPutValue, result)
}

// handleDeleteValue returns one value to missing (DOM-009) while key presence
// remains.
func (h *Handler) handleDeleteValue(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, true)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentWrite, true) {
		return
	}
	result, err := h.service.DeleteValue(scope.ctx, scope.actor, translations.DeleteValueCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   scope.namespace,
		Key:             scope.key,
		Locale:          scope.locale,
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, translations.OperationDeleteValue, result)
}

// ---- Read handlers (AUTH-003 content.read; never touch API-008) ----

// handleGetKey reads environment-local key presence (DOM-007). A missing key
// is a 404 resource_not_found (a single-resource lookup under the
// anti-enumeration policy).
func (h *Handler) handleGetKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, false)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentRead, false) {
		return
	}
	key, err := h.service.GetKey(scope.ctx, scope.actor, scope.application.Slug, scope.environment, scope.namespace, scope.key)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"schemaVersion":   1,
		"kind":            "translation-key",
		"applicationSlug": scope.application.Slug,
		"environmentSlug": scope.environment,
		"namespaceSlug":   scope.namespace,
		"translationKey":  key.Key,
		"present":         true,
	})
}

// handleGetValue reads one exact value (DOM-008). A missing value is a valid
// 200 response with value=null and valueRevision="0" (DOM-009: missing is
// distinct from a present empty string, and no fallback occurs) — it is not an
// error. This is the read path a client uses to fetch the latest value for
// explicit resolution after a 409 conflict (RT-001); because it requires
// content.read, a write-only caller never receives value content (AUTH-003:
// read is not implied by write).
func (h *Handler) handleGetValue(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, true, true)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentRead, false) {
		return
	}
	value, present, err := h.service.GetValue(scope.ctx, scope.actor, scope.application.Slug, scope.environment, scope.namespace, scope.key, scope.locale)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeValueRead(w, scope, value, present)
}

// writeValueRead renders one canonical translation-value resource. present=
// false encodes missing as value=null with valueRevision="0" (matching the
// base-version-0-requires-missing rule), distinct from a present empty string.
func (h *Handler) writeValueRead(w http.ResponseWriter, scope requestScope, value domain.TranslationValue, present bool) {
	valueRevision := "0"
	var content any
	if present {
		valueRevision = strconv.FormatInt(value.Version, 10)
		content = value.Value
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"schemaVersion":   1,
		"kind":            "translation-value",
		"applicationSlug": scope.application.Slug,
		"environmentSlug": scope.environment,
		"namespaceSlug":   scope.namespace,
		"translationKey":  scope.key,
		"locale":          scope.locale,
		"value":           content,
		"valueRevision":   valueRevision,
	})
}

// handleListCells runs the DOM-012 structured search over one namespace's
// translation grid with deterministic cursor pagination. The namespace is
// path-scoped; locale, valueState, exactKey, and keyPrefix are optional
// structured query filters. This read returns value content and therefore
// requires content.read.
func (h *Handler) handleListCells(w http.ResponseWriter, r *http.Request) {
	if !h.requireNoRequestBody(w, r) {
		return
	}
	scope, ok := h.validatePathParams(w, r, false, false)
	if !ok {
		return
	}
	filter, cursor, limit, ok := h.parseCellQuery(w, r, scope)
	if !ok {
		return
	}
	if !h.resolveAndAuthorize(w, r, &scope, authz.ActionContentRead, false) {
		return
	}
	page, err := h.service.ListCells(scope.ctx, scope.actor, scope.application.Slug, filter, cursor, limit)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeCellPage(w, page)
}

// listQueryParams is the closed set of query parameters the list-cells
// operation declares in the OpenAPI contract. Every one is a singleton:
// repeating one is rejected rather than silently first-wins (P2-009 round-1
// quality minor 7 / ux minor 2 — the contract claims "Singleton query
// parameters may not repeat", so the implementation enforces it), and any
// other query parameter is rejected as unknown (closed query schema, API-006).
var listQueryParams = map[string]bool{
	"limit": true, "cursor": true, "locale": true,
	"valueState": true, "exactKey": true, "keyPrefix": true,
}

// parseCellQuery extracts and validates the structured query filters
// (grant-independent 400 before the gate). The filter model is exactly the
// service's DOM-012 CellFilter; there is no arbitrary value substring or
// full-text search in v1.
func (h *Handler) parseCellQuery(w http.ResponseWriter, r *http.Request, scope requestScope) (translations.CellFilter, string, int, bool) {
	query := r.URL.Query()
	// Closed query schema: unknown parameters, repeated singletons, and
	// present-but-empty values are 400 for every caller, before any gate
	// (grant-independent). Present-but-empty is rejected rather than treated
	// as omitted because the OpenAPI contract declares minLength:1 / integer /
	// enum shapes for every declared parameter (round-2 finding D); url.Values
	// keeps present-empty keys, so the map lookup distinguishes them from
	// absent ones.
	for name, values := range query {
		if !listQueryParams[name] || len(values) > 1 || values[0] == "" {
			h.writeValidationError(w)
			return translations.CellFilter{}, "", 0, false
		}
	}
	filter := translations.CellFilter{
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   scope.namespace,
		Locale:          query.Get("locale"),
		KeyExact:        query.Get("exactKey"),
		KeyPrefix:       query.Get("keyPrefix"),
		State:           translations.CellState(query.Get("valueState")),
	}
	cursor := query.Get("cursor")
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			h.writeValidationError(w)
			return filter, "", 0, false
		}
		limit = parsed
	}
	// Grant-independent validation of the filter shapes before the gate (the
	// service re-validates identically; this keeps the HTTP error contract
	// grant-independent per ADR-0030 round-1 F1).
	if filter.Locale != "" && domain.ValidateLocale(filter.Locale) != nil {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	if filter.KeyExact != "" && domain.ValidateTranslationKey(filter.KeyExact) != nil {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	// The service's remaining filter rules are validated here too, so every
	// malformed-filter 400 is grant-independent (ADR-0030 round-1 F1): a
	// caller without grants must receive the same 400 as an authorized one,
	// never a gate 403/404 that leaks which validation rule fired.
	if filter.KeyExact != "" && filter.KeyPrefix != "" {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	if filter.KeyPrefix != "" && domain.ValidateTranslationKeyPrefix(filter.KeyPrefix) != nil {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	switch filter.State {
	case translations.CellStateAll, translations.CellStateMissing, translations.CellStateEmpty, translations.CellStateNonEmpty:
	default:
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	if limit < 0 || limit > translations.MaxCellPageSize {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	// P2-009 round-1 F2: the cursor is validated BEFORE the gate — shape and
	// query-fingerprint binding — so a malformed or query-mismatched cursor
	// answers 400 for a stranger exactly as for an authorized caller (the
	// service re-validates identically as defense in depth). The fingerprint
	// is a pure function of the presented cursor and the public query
	// parameters, so pre-gate validation discloses nothing.
	if err := translations.ValidateCellCursor(cursor, scope.appSlug, filter); err != nil {
		h.writeValidationError(w)
		return filter, "", 0, false
	}
	return filter, cursor, limit, true
}

// writeCellPage renders one deterministic page of translation grid cells.
// Missing cells encode value=null with valueRevision="0"; present empty
// strings remain present (DOM-009).
func (h *Handler) writeCellPage(w http.ResponseWriter, page translations.CellPage) {
	items := make([]any, 0, len(page.Cells))
	for _, cell := range page.Cells {
		valueRevision := "0"
		var content any
		if cell.Present {
			valueRevision = strconv.FormatInt(cell.Version, 10)
			content = cell.Value
		}
		items = append(items, map[string]any{
			"namespaceSlug":  cell.NamespaceSlug,
			"translationKey": cell.Key,
			"locale":         cell.Locale,
			"value":          content,
			"valueRevision":  valueRevision,
		})
	}
	var nextCursor any
	if page.NextCursor != "" {
		nextCursor = page.NextCursor
	}
	h.errors.writeCanonicalJSON(w, http.StatusOK, map[string]any{
		"schemaVersion": 1,
		"kind":          "translation-cell-page",
		"items":         items,
		"nextCursor":    nextCursor,
	})
}

// ---- P3-005: atomic canonical bulk upsert (API-004, API-006, API-008, DOM-013) ----

// maxBulkUpsertBodyBytes bounds one bulk upsert request body on the wire at
// 64 MiB — the published contract value (docs/contract/defaults-v1.json
// limitsBytes.bulkUpsertRawBody, ADR-0012: "Bulk upsert raw body limit 64
// MiB, decoded canonical JSON limit 32 MiB, and 10,000 values, whichever
// limit is reached first"). The three limits are independent and the first
// reached wins: a batch at exactly 32 MiB decoded whose content is
// control-character-heavy canonical-encodes to ~6× on the wire (each
// control byte escapes to a 6-byte \u00XX sequence), exceeding 64 MiB and
// being rejected 413 payload_too_large — the wire limit reached first, exactly
// as ADR-0012 prescribes. API-004's "up to DOM-013 limits" refers to the
// domain-level limits, not a guarantee of wire-level acceptance for
// worst-case-escaping content. A body beyond the wire bound is a 413
// payload_too_large before any parsing; the decoded-size validation in
// domain.ValidateBulkUpsertBatch enforces the normative 32 MiB limit on the
// parsed content. P3-005 round-1 M1 reconciled the former 6×32 MiB + 1 MiB
// implementation bound (~193 MiB) down to the published 64 MiB contract
// value; round-2 F2 corrected the prose that had falsely claimed the 64 MiB
// bound "admits every valid batch" (it does not, for high-escaping content).
const maxBulkUpsertBodyBytes = 64 << 20 // 67,108,864 bytes

// bulkUpsertTarget is the parsed target of one bulk upsert request: the
// application and environment slugs from the body's target object, which must
// match the path parameters (the path is the authoritative routing identity;
// a mismatched body target is a 400 validation_failed).
type bulkUpsertTarget struct {
	application string
	environment string
}

// handleBulkUpsert atomically upserts one bounded canonical batch (P3-005,
// API-004). It accepts exactly the two versioned canonical media types
// (API-006): application/vnd.i18n.canonical+json; schema=1 (one upsert-v1
// document) and application/vnd.i18n.canonical+ndjson; schema=1 (one header
// record followed by item records, each terminated by LF including the
// final). Any other media type is a 415 unsupported_media_type.
//
// The handler parses and validates the body grant-independently BEFORE the
// authorization gate (ADR-0030 round-1 F1: malformed input answers 400 for
// every caller), flattens the nested per-key values/baseRevisions maps into
// one domain.BulkUpsertItem per (namespace, key, locale) cell, computes the
// API-008 idempotency body representation from the raw request bytes (the
// payload hash binds the exact wire payload, so JSON and NDJSON encodings of
// the same cells are distinct idempotency payloads), and delegates to the
// service, which authorizes content.write at every distinct namespace the
// batch touches and executes through the API-008 primitive.
func (h *Handler) handleBulkUpsert(w http.ResponseWriter, r *http.Request) {
	// P3-008 (SEC-004): the configurable write timeout bounds the handler
	// invocation before any work begins.
	if h.writeTimeout > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), h.writeTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}
	if !h.requireNoQueryParams(w, r) {
		return
	}
	// Path parameters: application and environment only (the batch spans
	// namespaces; there is no namespace/key/locale path parameter).
	appSlug := r.PathValue("applicationSlug")
	environment := r.PathValue("environmentSlug")
	if domain.ValidateSlug(appSlug) != nil || domain.ValidateSlug(environment) != nil {
		h.writeValidationError(w)
		return
	}
	contentType := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)
	// API-006: only the explicitly versioned canonical media types are
	// accepted — the base media type AND the schema=1 parameter must both
	// match (a bare application/vnd.i18n.canonical+json without the version
	// parameter is a 415, not an accepted alias).
	schemaVersion := params["schema"]
	var items []domain.BulkUpsertItem
	var body idempotency.Body
	var ok bool
	switch {
	case mediaType == "application/vnd.i18n.canonical+json" && schemaVersion == "1":
		items, body, ok = h.decodeBulkUpsertJSON(w, r, appSlug, environment)
	case mediaType == "application/vnd.i18n.canonical+ndjson" && schemaVersion == "1":
		items, body, ok = h.decodeBulkUpsertNDJSON(w, r, appSlug, environment)
	default:
		h.errors.write(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, staticMessage(CodeUnsupportedMediaType), false, 0)
		return
	}
	if !ok {
		return
	}
	scope := requestScope{appSlug: appSlug, environment: environment}
	if !h.resolveAndAuthorizeBulk(w, r, &scope, items) {
		return
	}
	// P3-008: per-subject write rate limit — checked after authorization
	// (the subject is only known then) and before the service call.
	if h.writeRateLimit != nil {
		if !h.writeRateLimit.Allow(scope.actor.Subject.String()) {
			h.errors.write(w, http.StatusTooManyRequests, CodeRateLimited, staticMessage(CodeRateLimited), true, h.effectiveRetryAfterSeconds())
			return
		}
	}
	result, err := h.service.BulkUpsert(scope.ctx, scope.actor, translations.BulkUpsertCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: environment,
		Items:           items,
		Body:            body,
		IdempotencyKey:  r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeMutationOutcome(w, translations.OperationBulkUpsert, translations.MutationResult{
		Status:   result.Status,
		Summary:  result.Summary,
		Code:     result.Code,
		Replayed: result.Replayed,
		Record:   result.Record,
	})
}

// resolveAndAuthorizeBulk resolves the application and authorizes content.write
// at every distinct namespace the batch touches. It mirrors resolveAndAuthorize
// for the single-namespace mutations but loops the direct-write gate per
// namespace (the batch spans many namespaces in one environment). On failure
// the contract response is already written.
func (h *Handler) resolveAndAuthorizeBulk(w http.ResponseWriter, r *http.Request, scope *requestScope, items []domain.BulkUpsertItem) bool {
	application, ok := h.enforcer.ResolveApplication(w, r, scope.appSlug)
	if !ok {
		return false
	}
	scope.application = application
	// Collect the distinct namespaces in sorted order so the first denial is
	// deterministic. An empty batch authorizes at the environment scope.
	namespaceSet := make(map[string]struct{}, len(items))
	for _, item := range items {
		namespaceSet[item.NamespaceSlug] = struct{}{}
	}
	namespaces := make([]string, 0, len(namespaceSet))
	for namespace := range namespaceSet {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}
	refs := make([]reqscope.ResourceRef, 0, len(namespaces))
	for _, namespace := range namespaces {
		refs = append(refs, reqscope.ResourceRef{Environment: scope.environment, Namespace: namespace})
	}
	if !h.enforcer.AuthorizeDirect(w, r, authz.ActionContentWrite, application.ID, refs) {
		return false
	}
	return h.bindActor(w, r, scope)
}

// effectiveMaxBulkBodyBytes returns the configured bulk upsert wire body
// limit, falling back to the package default when unset (P3-008).
func (h *Handler) effectiveMaxBulkBodyBytes() int64 {
	if h.maxBulkBodyBytes > 0 {
		return h.maxBulkBodyBytes
	}
	return maxBulkUpsertBodyBytes
}

// effectiveRetryAfterSeconds returns the configured Retry-After hint for
// 429/503 overload responses, falling back to the package default (P3-008).
func (h *Handler) effectiveRetryAfterSeconds() int {
	if h.retryAfterSeconds > 0 {
		return h.retryAfterSeconds
	}
	// P3-008 round-1 UX D5: use the config package constant directly rather
	// than a duplicated handler-level copy — a single source of truth guarded
	// by defaults_sync_test.go against docs/contract/defaults-v1.json.
	return int(config.DefaultOverloadRetryAfterSeconds)
}

// readBulkUpsertBody reads the raw request body within the wire size bound.
// A body beyond the bound is a 413 payload_too_large. P3-008: the bound is
// the configured overload.write.maxBodyBytes (default 64 MiB).
func (h *Handler) readBulkUpsertBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	limit := h.effectiveMaxBulkBodyBytes()
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		h.writeValidationError(w)
		return nil, false
	}
	if int64(len(raw)) > limit {
		h.errors.write(w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body exceeds the size limit", false, 0)
		return nil, false
	}
	if len(raw) == 0 {
		h.writeValidationError(w)
		return nil, false
	}
	return raw, true
}

// decodeBulkUpsertJSON parses one canonical JSON upsert-v1 document. The
// document must be strict CJSONv1 (canonical.Parse rejects duplicate names,
// invalid UTF-8, and non-canonical numbers), carry schemaVersion 1 and
// kind "upsert", target the path's application and environment, and contain a
// closed items array. It returns the flattened per-cell items and the API-008
// body representation (the payload hash binds the exact wire bytes).
func (h *Handler) decodeBulkUpsertJSON(w http.ResponseWriter, r *http.Request, appSlug, environment string) ([]domain.BulkUpsertItem, idempotency.Body, bool) {
	raw, ok := h.readBulkUpsertBody(w, r)
	if !ok {
		return nil, idempotency.Body{}, false
	}
	parsed, err := canonical.Parse(raw)
	if err != nil {
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return nil, idempotency.Body{}, false
	}
	object, ok := parsed.(canonical.Object)
	if !ok {
		h.writeValidationError(w)
		return nil, idempotency.Body{}, false
	}
	items, ok := h.parseUpsertDocument(w, object, appSlug, environment)
	if !ok {
		return nil, idempotency.Body{}, false
	}
	payloadHash, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return nil, idempotency.Body{}, false
	}
	return items, idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadHash,
	}, true
}

// decodeBulkUpsertNDJSON parses one canonical NDJSON upsert stream: the first
// record is the upsert-ndjson-header-v1 document and every subsequent record
// is an upsert-ndjson-item-v1 document. Framing is strict (canonical.ReadNDJSON
// rejects blank lines, CRLF, missing final LF, and non-canonical records). It
// returns the flattened per-cell items and the API-008 body representation
// (the NDJSON payload hash covers the length-prefixed record stream, distinct
// from the JSON encoding of the same cells).
func (h *Handler) decodeBulkUpsertNDJSON(w http.ResponseWriter, r *http.Request, appSlug, environment string) ([]domain.BulkUpsertItem, idempotency.Body, bool) {
	raw, ok := h.readBulkUpsertBody(w, r)
	if !ok {
		return nil, idempotency.Body{}, false
	}
	var items []domain.BulkUpsertItem
	var headerSeen bool
	hashes, err := canonical.ReadNDJSON(r.Context(), bytes.NewReader(raw), 0, func(_ context.Context, index uint64, _ []byte, object canonical.Object) error {
		if index == 1 {
			// The first record is the header: schemaVersion 1, kind
			// "upsert-ndjson-header", target, expectedStructureRevision.
			if !h.parseUpsertHeader(w, object, appSlug, environment, "upsert-ndjson-header", false) {
				return errBulkUpsertValidation
			}
			headerSeen = true
			return nil
		}
		itemCells, err := h.parseUpsertItemObject(object, true)
		if err != nil {
			// B1 fix (round-1): the item callback MUST write the validation
			// response before returning the sentinel — parseUpsertItemObject
			// has no w parameter and writes nothing itself, so without this
			// write the sentinel propagates, decodeBulkUpsertNDJSON skips its
			// own error write (sentinel means "already written"), and
			// handleBulkUpsert returns without any response → net/http
			// implicitly sends 200 OK with an empty body.
			h.writeValidationError(w)
			return errBulkUpsertValidation
		}
		items = append(items, itemCells...)
		return nil
	})
	if err != nil {
		if errors.Is(err, errBulkUpsertValidation) {
			return nil, idempotency.Body{}, false
		}
		// P3-005 round-1 minor: NDJSON framing errors (missing final LF,
		// CRLF, blank line, non-canonical record bytes) use the registry's
		// invalid_ndjson code, distinct from validation_failed (semantic
		// schema violations, written inside the record callback).
		if errors.Is(err, canonical.ErrInvalidNDJSON) {
			h.errors.write(w, http.StatusBadRequest, CodeInvalidNDJSON, staticMessage(CodeInvalidNDJSON), false, 0)
			return nil, idempotency.Body{}, false
		}
		h.errors.write(w, http.StatusBadRequest, CodeInvalidJSON, messageInvalidJSON, false, 0)
		return nil, idempotency.Body{}, false
	}
	if !headerSeen {
		h.writeValidationError(w)
		return nil, idempotency.Body{}, false
	}
	recordCount := int(hashes.RecordCount) - 1 // exclude the header record
	return items, idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalNDJSON,
		SchemaVersion: 1,
		RecordCount:   &recordCount,
		PayloadSHA256: hashes.PayloadSHA256,
	}, true
}

// errBulkUpsertValidation signals that a record handler already wrote the
// error response; decodeBulkUpsertNDJSON must not write a second one. The
// header path writes through parseUpsertHeader (which takes w); the item path
// writes explicitly in the ReadNDJSON callback before returning this sentinel
// (P3-005 round-1 B1: without that write the sentinel propagated with no
// response written and net/http implicitly sent 200 OK with an empty body).
var errBulkUpsertValidation = errors.New("bulk upsert: validation response already written")

// parseUpsertDocument validates one parsed upsert-v1 JSON document and flattens
// its items into per-cell domain.BulkUpsertItem values. The document shape is
// closed (additionalProperties:false in upsert-v1.schema.json): schemaVersion,
// kind, target, expectedStructureRevision, items — nothing else.
func (h *Handler) parseUpsertDocument(w http.ResponseWriter, object canonical.Object, appSlug, environment string) ([]domain.BulkUpsertItem, bool) {
	if !h.parseUpsertHeader(w, object, appSlug, environment, "upsert", true) {
		return nil, false
	}
	rawItems, ok := object["items"]
	if !ok {
		h.writeValidationError(w)
		return nil, false
	}
	itemArray, ok := rawItems.([]any)
	if !ok {
		h.writeValidationError(w)
		return nil, false
	}
	var items []domain.BulkUpsertItem
	for _, rawItem := range itemArray {
		itemObject, ok := rawItem.(canonical.Object)
		if !ok {
			h.writeValidationError(w)
			return nil, false
		}
		cells, err := h.parseUpsertItemObject(itemObject, false)
		if err != nil {
			h.writeValidationError(w)
			return nil, false
		}
		items = append(items, cells...)
	}
	return items, true
}

// parseUpsertHeader validates the header fields shared by the JSON upsert
// document and the NDJSON header record: schemaVersion 1, the expected kind
// constant, the target object matching the path parameters, and the
// expectedStructureRevision string. The allowedKinds parameter names the
// accepted kind constant ("upsert" for the JSON document,
// "upsert-ndjson-header" for the NDJSON header record); allowItems controls
// whether the items field is accepted (JSON document: yes; NDJSON header:
// no). It writes the error response and returns false on any violation.
func (h *Handler) parseUpsertHeader(w http.ResponseWriter, object canonical.Object, appSlug, environment, expectedKind string, allowItems bool) bool {
	schemaVersion, ok := object["schemaVersion"].(canonical.Number)
	if !ok || string(schemaVersion) != "1" {
		h.writeValidationError(w)
		return false
	}
	kind, ok := object["kind"].(string)
	if !ok || kind != expectedKind {
		h.writeValidationError(w)
		return false
	}
	// Closed header fields: schemaVersion, kind, target,
	// expectedStructureRevision, and (for the JSON document) items.
	for name := range object {
		switch name {
		case "schemaVersion", "kind", "target", "expectedStructureRevision":
		case "items":
			if !allowItems {
				h.writeValidationError(w)
				return false
			}
		default:
			h.writeValidationError(w)
			return false
		}
	}
	rawTarget, ok := object["target"].(canonical.Object)
	if !ok {
		h.writeValidationError(w)
		return false
	}
	for name := range rawTarget {
		if name != "application" && name != "environment" {
			h.writeValidationError(w)
			return false
		}
	}
	targetApp, ok := rawTarget["application"].(string)
	if !ok || targetApp != appSlug {
		h.writeValidationError(w)
		return false
	}
	targetEnv, ok := rawTarget["environment"].(string)
	if !ok || targetEnv != environment {
		h.writeValidationError(w)
		return false
	}
	// expectedStructureRevision is required by the contract schema and binds
	// the structure revision the client based the batch on. P3-005 parses and
	// hash-binds it (it is part of the wire body) but does not enforce it as a
	// precondition — structure-revision preconditions belong to the exact-
	// replace contract (P3-006).
	revision, ok := object["expectedStructureRevision"].(string)
	if !ok || !revisionPattern.MatchString(revision) {
		h.writeValidationError(w)
		return false
	}
	return true
}

// revisionPattern matches the common-v1 revision shape: an unsigned 64-bit
// decimal integer encoded as a string.
var revisionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// parseUpsertItemObject validates one upsert item object and flattens its
// values and baseRevisions maps into one domain.BulkUpsertItem per locale
// cell. The item shape is closed. The JSON upsert-v1 items array carries
// items with exactly {namespace, key, values, baseRevisions} — no
// schemaVersion or kind (those live on the document header). The NDJSON
// upsert-ndjson-item-v1 records additionally carry schemaVersion:1 and
// kind:"upsert-ndjson-item" (ndjsonRecord=true enforces them). The values
// and baseRevisions maps must carry exactly the same locale set (the
// contract schema requires it); a null value is a set-missing cell
// (SetMissing), a string value is an upsert cell.
func (h *Handler) parseUpsertItemObject(object canonical.Object, ndjsonRecord bool) ([]domain.BulkUpsertItem, error) {
	for name := range object {
		switch name {
		case "namespace", "key", "values", "baseRevisions":
		case "schemaVersion", "kind":
			if !ndjsonRecord {
				// JSON items carry no schemaVersion/kind (the document
				// header owns them); their presence is an unknown field.
				return nil, errBulkUpsertValidation
			}
		default:
			return nil, errBulkUpsertValidation
		}
	}
	if ndjsonRecord {
		if schemaVersion, ok := object["schemaVersion"].(canonical.Number); !ok || string(schemaVersion) != "1" {
			return nil, errBulkUpsertValidation
		}
		if kind, ok := object["kind"].(string); !ok || kind != "upsert-ndjson-item" {
			return nil, errBulkUpsertValidation
		}
	}
	namespace, ok := object["namespace"].(string)
	if !ok {
		return nil, errBulkUpsertValidation
	}
	key, ok := object["key"].(string)
	if !ok {
		return nil, errBulkUpsertValidation
	}
	values, ok := object["values"].(canonical.Object)
	if !ok || len(values) == 0 {
		return nil, errBulkUpsertValidation
	}
	baseRevisions, ok := object["baseRevisions"].(canonical.Object)
	if !ok || len(baseRevisions) == 0 {
		return nil, errBulkUpsertValidation
	}
	// The values and baseRevisions maps must carry exactly the same locale
	// set (upsert-v1.schema.json: "Exactly the same locale set as values").
	if len(values) != len(baseRevisions) {
		return nil, errBulkUpsertValidation
	}
	// Flatten in sorted locale order so the batch is deterministic.
	locales := make([]string, 0, len(values))
	for locale := range values {
		locales = append(locales, locale)
	}
	sort.Strings(locales)
	cells := make([]domain.BulkUpsertItem, 0, len(locales))
	for _, locale := range locales {
		rawValue, valuePresent := values[locale]
		rawBase, basePresent := baseRevisions[locale]
		if !valuePresent || !basePresent {
			return nil, errBulkUpsertValidation
		}
		baseRevision, ok := rawBase.(string)
		if !ok || !revisionPattern.MatchString(baseRevision) {
			return nil, errBulkUpsertValidation
		}
		// The common-v1 revision shape is an UNSIGNED 64-bit decimal string;
		// parse as uint64 and reject values beyond int64 (the domain
		// BaseVersion is int64 — a value beyond MaxInt64 can never match a
		// stored version and is a malformed request, P3-005 round-1 minor).
		baseUint, err := strconv.ParseUint(baseRevision, 10, 64)
		if err != nil || baseUint > math.MaxInt64 {
			return nil, errBulkUpsertValidation
		}
		baseVersion := int64(baseUint)
		item := domain.BulkUpsertItem{
			NamespaceSlug: namespace,
			Key:           key,
			Locale:        locale,
			BaseVersion:   &baseVersion,
		}
		if rawValue == nil {
			// Canonical null: the explicit set-missing cell (DOM-009).
			item.SetMissing = true
		} else {
			value, ok := rawValue.(string)
			if !ok {
				return nil, errBulkUpsertValidation
			}
			item.Value = value
		}
		cells = append(cells, item)
	}
	return cells, nil
}
