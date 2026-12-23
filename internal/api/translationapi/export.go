package translationapi

import (
	"compress/gzip"
	"context"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/translations"
)

// P3-001 revisioned snapshot export handlers (API-002, DOM-011): the wire
// surface for GET exportEnvironment and GET exportNamespace. The handlers
// mount the internal/translations ExportSnapshot read behind the reqscope
// fail-closed gates and render the canonical snapshot representations with
// their revision-vector headers, exact-byte ETags, and conditional-request
// behavior.
//
// Contract points implemented here (api/openapi/v1/openapi.json Snapshot and
// SnapshotNotModified responses, ADR-0019 section 5):
//
//   - Content negotiation selects exactly the two versioned canonical media
//     types (API-006): application/vnd.i18n.canonical+json; schema=1 and
//     application/vnd.i18n.canonical+ndjson; schema=1. A missing Accept or a
//     wildcard selects canonical JSON. The convenience locale-JSON format is
//     P3-004 scope and deliberately not served here.
//   - Every 200 and 304 carries Content-Revision, Structure-Revision,
//     Export-Structure-Hash, ETag, and Vary: Accept, Accept-Encoding, all
//     describing the SAME snapshot the body bytes encode.
//   - The uncompressed representation uses the strong exact-byte ETag
//     algorithm v1 (canonical.ComputeETag) over the ACTUAL response bytes;
//     gzip uses the corresponding weak ETag (W/"v1-<hex>") with
//     Content-Encoding: gzip. The representation hash covers the
//     uncompressed bytes, so both variants share one base tag and HTTP weak
//     comparison (canonical.ConditionalStatus) governs If-None-Match in both.
//   - A stale validator answers 200 with the new coherent body and revision
//     headers; the current validator may answer 304 with no payload. Because
//     the body embeds structureRevision, an environment-only reorder changes
//     the exact bytes (and therefore the ETag) while leaving
//     exportStructureHash unchanged — the ADR-0019 section 5 rule.
//
// Authorization follows AUTH-009's direct-fetch rule through the reqscope
// direct gate: an export is never silently narrowed, and denial answers 403
// (never the anti-enumeration 404 reserved for single-resource lookups). A
// complete-environment export authorizes content.read at whole-environment
// scope, which namespace-scoped grants never satisfy; a namespace export
// authorizes at that namespace.

// CodeSchemaVersionUnsupported is the registered 400 code for an Accept
// range that names a canonical media type at an unsupported schema version
// (docs/contract/error-codes-v1.json). It is declared here rather than in
// envelope.go because only the export negotiation emits it.
const CodeSchemaVersionUnsupported = "schema_version_unsupported"

// messageSchemaVersionUnsupported is the fixed client-facing text for
// CodeSchemaVersionUnsupported (raw error text never reaches the client).
const messageSchemaVersionUnsupported = "the requested canonical schema version is not supported"

// exportFormat is one negotiable canonical snapshot representation.
type exportFormat struct {
	// name is the ETag algorithm-v1 format input (canonical.ComputeETag).
	name string
	// mediaType is the exact response Content-Type, parameters included.
	mediaType string
	// baseType is the parameter-free media type matched during negotiation.
	baseType string
}

var (
	exportFormatJSON = exportFormat{
		name:      string(translations.ExportFormatJSON),
		mediaType: canonical.JSONMediaType,
		baseType:  "application/vnd.i18n.canonical+json",
	}
	exportFormatNDJSON = exportFormat{
		name:      string(translations.ExportFormatNDJSON),
		mediaType: canonical.NDJSONMediaType,
		baseType:  "application/vnd.i18n.canonical+ndjson",
	}
	// exportFormatLocaleJSON is the P3-004 per-locale nested JSON convenience
	// format (API-007). It is NOT selected through Accept negotiation on the
	// canonical export routes — it is served only by the dedicated per-locale
	// routes (translations.RouteLocaleExport,
	// translations.RouteNamespaceLocaleExport), which always answer
	// application/json. The format name is the ETag algorithm-v1 input
	// reserved in canonical.ComputeETag (ADR-0046 section 4).
	exportFormatLocaleJSON = exportFormat{
		name:      string(translations.ExportFormatLocaleJSON),
		mediaType: translations.LocaleJSONMediaType,
		baseType:  "application/json",
	}
)

// exportValidatorKey identifies one cached representation validator
// (P3-001 round-1 MAJOR-4). The revision vector alone does not identify a
// body across application incarnations: deleting and recreating an
// application resets its revisions, so an old incarnation's vector can
// recur with different bytes. The application ID (the incarnation) is
// therefore part of the key. Within one incarnation the key is exact:
//
//   - structureRevision is monotonic per application row and advances on
//     every environment, namespace, and locale structure change (DOM-011),
//     so it never repeats within an incarnation;
//   - contentRevision is monotonic per environment row (environment export)
//     or per (environment, namespace) row (namespace export) and advances on
//     every actual content change in the declared scope, so within one
//     structureRevision window it never repeats with different bytes;
//   - exportStructureHash pins the exact ordered locale list and declared
//     namespace set the body embeds;
//   - format pins the representation codec (the representation hash covers
//     the uncompressed bytes, so gzip and identity share one entry);
//   - locale pins the P3-004 per-locale projection target ("" for the
//     canonical formats, which are not locale-projected). Without it, two
//     locales of the same scope would share one cache entry despite
//     producing different bytes.
//
// A cache hit therefore always stands for byte-identical body content, and
// the cached ETag is exactly the one the full read path would compute.
type exportValidatorKey struct {
	applicationID       string
	environmentSlug     string
	namespaceSlug       string
	locale              string
	format              string
	contentRevision     string
	structureRevision   string
	exportStructureHash string
}

// exportValidatorCacheCapacity bounds the validator cache. 256 entries covers
// many concurrently polled export scopes; eviction is FIFO and only ever
// costs a recomputed ETag on the next poll, never a wrong answer.
const exportValidatorCacheCapacity = 256

// exportValidatorCache maps a revision vector (+ scope + format) to the ETag
// the full read path computed for it (P3-001 round-1 MAJOR-4). It answers
// conditional requests whose vector is unchanged from a cached entry without
// re-reading or re-marshaling any content: the vector read is a handful of
// indexed queries, while the full path re-reads every key and value and
// re-marshals the entire body — a 304 previously cost ~95% of a 200.
//
// The zero value is ready to use. All methods are safe for concurrent use.
type exportValidatorCache struct {
	mu      sync.Mutex
	entries map[exportValidatorKey]canonical.ETag
	order   []exportValidatorKey
}

// get returns the cached ETag for key, if present.
func (c *exportValidatorCache) get(key exportValidatorKey) (canonical.ETag, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	etag, ok := c.entries[key]
	return etag, ok
}

// put records the ETag the full read path computed for key, evicting the
// oldest entry when the cache is at capacity.
func (c *exportValidatorCache) put(key exportValidatorKey, etag canonical.ETag) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[exportValidatorKey]canonical.ETag, exportValidatorCacheCapacity)
	}
	if _, exists := c.entries[key]; !exists {
		if len(c.order) >= exportValidatorCacheCapacity {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
		c.order = append(c.order, key)
	}
	c.entries[key] = etag
}

// newExportValidatorKey builds the cache key for one export scope and
// revision vector. Both the conditional short-circuit and the full read path
// build keys through this helper so they can never disagree. locale is the
// P3-004 per-locale projection target ("" for canonical formats).
func newExportValidatorKey(applicationID, environmentSlug, namespaceSlug, locale, format string, vector canonical.RevisionVector) exportValidatorKey {
	return exportValidatorKey{
		applicationID:       applicationID,
		environmentSlug:     environmentSlug,
		namespaceSlug:       namespaceSlug,
		locale:              locale,
		format:              format,
		contentRevision:     vector.ContentRevision,
		structureRevision:   vector.StructureRevision,
		exportStructureHash: vector.ExportStructureHash,
	}
}

// handleExportEnvironment serves GET (and HEAD) on RouteEnvironmentExport:
// one atomic complete-environment snapshot.
func (h *Handler) handleExportEnvironment(w http.ResponseWriter, r *http.Request) {
	h.handleExport(w, r, "")
}

// handleExportNamespace serves GET (and HEAD) on RouteNamespaceExport: one
// atomic single-namespace snapshot.
func (h *Handler) handleExportNamespace(w http.ResponseWriter, r *http.Request) {
	h.handleExport(w, r, r.PathValue("namespaceSlug"))
}

// handleExport runs one export request end to end. namespace is the selected
// namespace slug, or "" for the complete-environment export.
//
// P3-008 (SEC-004): the configurable overload controls gate the export before
// any expensive work. The concurrency semaphore is acquired FIRST (before
// validation) so a saturated server sheds load immediately with 503
// overloaded + Retry-After; the per-subject rate limit is checked after
// authorization (the subject is only known then) and answers 429
// rate_limited + Retry-After; the configured timeout bounds the handler
// invocation.
func (h *Handler) handleExport(w http.ResponseWriter, r *http.Request, namespace string) {
	// P3-008: export concurrency gate — acquire before any work so overload
	// is shed before validation, authorization, or storage access.
	if h.exportSemaphore != nil {
		if !h.exportSemaphore.Acquire() {
			h.errors.write(w, http.StatusServiceUnavailable, CodeOverloaded, staticMessage(CodeOverloaded), true, h.effectiveRetryAfterSeconds())
			return
		}
		defer h.exportSemaphore.Release()
	}
	// P3-008: export handler timeout bounds the whole invocation.
	if h.exportTimeout > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), h.exportTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	// Grant-independent path validation BEFORE any gate (ADR-0030 round-1
	// F1). The environment export route has no {namespaceSlug} wildcard, so
	// the shared validatePathParams helper (which requires a valid namespace
	// slug) does not apply; the bulk-upsert handler validates inline for the
	// same reason.
	scope := requestScope{
		appSlug:     r.PathValue("applicationSlug"),
		environment: r.PathValue("environmentSlug"),
		namespace:   namespace,
	}
	valid := domain.ValidateSlug(scope.appSlug) == nil && domain.ValidateSlug(scope.environment) == nil
	if namespace != "" {
		valid = valid && domain.ValidateSlug(namespace) == nil
	}
	if !valid {
		h.writeValidationError(w)
		return
	}
	// Content negotiation is grant-independent input validation too: an
	// unacceptable Accept or Accept-Encoding answers 400 for every caller
	// before any gate runs.
	format, ok := h.negotiateExportFormat(w, r)
	if !ok {
		return
	}
	gzipAccepted, ok := h.negotiateExportEncoding(w, r)
	if !ok {
		return
	}
	if !h.resolveAndAuthorizeExport(w, r, &scope) {
		return
	}
	// P3-008: per-subject export rate limit — checked after authorization
	// (the subject is only known then) and before any storage access.
	if h.exportRateLimit != nil {
		if !h.exportRateLimit.Allow(scope.actor.Subject.String()) {
			h.errors.write(w, http.StatusTooManyRequests, CodeRateLimited, staticMessage(CodeRateLimited), true, h.effectiveRetryAfterSeconds())
			return
		}
	}
	cmd := translations.ExportCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   namespace,
	}
	// P3-001 round-1 MAJOR-4: a conditional request first reads ONLY the
	// revision vector (a handful of indexed queries inside one short
	// repeatable-read transaction, with the same authorization and existence
	// classification as the full read). When the vector matches a cached
	// entry, the cached ETag is exactly the one the full path would compute
	// for these bytes, so a current validator answers 304 without re-reading
	// or re-marshaling any content. A stale validator — or a vector miss —
	// falls through to the full read, which answers 200 with the new coherent
	// body and repopulates the cache.
	if ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")); ifNoneMatch != "" {
		vector, err := h.service.ExportRevisionVector(scope.ctx, scope.actor, cmd)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		key := newExportValidatorKey(scope.application.ID, scope.environment, namespace, "", format.name, vector)
		if etag, cached := h.exportValidators.get(key); cached {
			if canonical.ConditionalStatus(ifNoneMatch, etag) == http.StatusNotModified {
				h.writeExportNotModified(w, vector, etag, gzipAccepted)
				return
			}
		}
	}
	// P3-002 (API-003): the full read materializes the canonical payload into
	// a bounded, access-controlled temporary file and releases the database
	// transaction before this handler streams anything, so a slow client never
	// holds a database snapshot. The handler streams the file (identity or
	// gzip) and cleans it up on every path.
	materialized, err := h.service.ExportSnapshotFile(scope.ctx, scope.actor, cmd, translations.ExportFormat(format.name))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeExportSnapshotFile(w, r, scope.application.ID, namespace, "", materialized, format, gzipAccepted)
}

// resolveAndAuthorizeExport resolves the application and authorizes the
// export through the AUTH-009 direct gate at the declared scope. On failure
// the contract response is already written.
func (h *Handler) resolveAndAuthorizeExport(w http.ResponseWriter, r *http.Request, scope *requestScope) bool {
	application, ok := h.enforcer.ResolveApplication(w, r, scope.appSlug)
	if !ok {
		return false
	}
	scope.application = application
	// One direct-gate ref at the declared scope: Namespace "" is the
	// whole-environment requirement a complete-environment export needs,
	// which namespace-scoped grants never satisfy (fail closed, never
	// narrowed); a namespace export requires exactly its namespace.
	if !h.enforcer.AuthorizeDirect(w, r, authz.ActionContentRead, application.ID,
		[]reqscope.ResourceRef{{Environment: scope.environment, Namespace: scope.namespace}}) {
		return false
	}
	return h.bindActor(w, r, scope)
}

// negotiateExportFormat selects the canonical representation from the Accept
// header. A missing header or a wildcard range selects canonical JSON; the
// highest-q supported range wins; a canonical media type at an unsupported
// schema version answers 400 schema_version_unsupported; an Accept list with
// no supported representation answers 400 validation_failed (the closed
// registry has no 406 — ADR-0043 records the choice). An explicit q=0 refusal
// of a supported type overrides a wildcard (RFC 7231 most-specific-match).
// Malformed ranges — unparseable media types, out-of-range or NaN q values —
// are skipped, never honored.
func (h *Handler) negotiateExportFormat(w http.ResponseWriter, r *http.Request) (exportFormat, bool) {
	header := strings.Join(r.Header.Values("Accept"), ",")
	if strings.TrimSpace(header) == "" {
		return exportFormatJSON, true
	}
	type ranked struct {
		format exportFormat
		q      float64
	}
	var candidates []ranked
	wildcard := false
	schemaUnsupported := false
	refused := make(map[string]bool, 2)
	for _, part := range strings.Split(header, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		q := 1.0
		if rawQ, present := params["q"]; present {
			parsed, err := strconv.ParseFloat(rawQ, 64)
			if err != nil || math.IsNaN(parsed) || parsed < 0 || parsed > 1 {
				// A q value outside [0,1] (or NaN) is malformed: the range
				// is skipped rather than honored (round-1 minor).
				continue
			}
			q = parsed
		}
		switch mediaType {
		case "*/*", "*":
			if q > 0 {
				wildcard = true
			}
		case exportFormatJSON.baseType, exportFormatNDJSON.baseType:
			if q <= 0 {
				refused[mediaType] = true
				continue
			}
			if schema, present := params["schema"]; present && schema != "1" {
				schemaUnsupported = true
				continue
			}
			format := exportFormatJSON
			if mediaType == exportFormatNDJSON.baseType {
				format = exportFormatNDJSON
			}
			candidates = append(candidates, ranked{format: format, q: q})
		default:
			// Unrecognized media ranges (including the P3-004 convenience
			// format) simply do not match; they never select a representation.
		}
	}
	if len(candidates) == 0 {
		if schemaUnsupported {
			h.errors.write(w, http.StatusBadRequest, CodeSchemaVersionUnsupported, messageSchemaVersionUnsupported, false, 0)
			return exportFormat{}, false
		}
		if wildcard && !refused[exportFormatJSON.baseType] {
			return exportFormatJSON, true
		}
		h.writeValidationError(w)
		return exportFormat{}, false
	}
	// Highest q wins; ties keep the client's listed order (stable).
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.q > best.q {
			best = candidate
		}
	}
	return best.format, true
}

// negotiateExportEncoding decides whether the response is gzip-coded. gzip is
// emitted only when the client explicitly lists it with q>0; a missing header,
// a wildcard, or identity alone select the identity representation. A header
// that excludes every available coding answers 400 validation_failed.
// Malformed ranges — unparseable codings, out-of-range or NaN q values — are
// skipped, never honored.
func (h *Handler) negotiateExportEncoding(w http.ResponseWriter, r *http.Request) (gzipAccepted bool, ok bool) {
	header := strings.Join(r.Header.Values("Accept-Encoding"), ",")
	if strings.TrimSpace(header) == "" {
		return false, true
	}
	gzipQ, identityQ, wildcardQ := -1.0, -1.0, -1.0
	for _, part := range strings.Split(header, ",") {
		coding, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		q := 1.0
		if rawQ, present := params["q"]; present {
			parsed, err := strconv.ParseFloat(rawQ, 64)
			if err != nil || math.IsNaN(parsed) || parsed < 0 || parsed > 1 {
				continue
			}
			q = parsed
		}
		switch strings.ToLower(coding) {
		case "gzip":
			gzipQ = q
		case "identity":
			identityQ = q
		case "*":
			wildcardQ = q
		}
	}
	if gzipQ > 0 {
		return true, true
	}
	// Identity is acceptable unless the client explicitly excluded it
	// (identity;q=0, or *;q=0 with no explicit identity entry).
	identityAcceptable := identityQ != 0 && !(identityQ < 0 && wildcardQ == 0)
	if identityAcceptable {
		return false, true
	}
	h.writeValidationError(w)
	return false, false
}

// exportVariantValidator picks the negotiated variant's validator form: the
// strong tag for the identity representation, the corresponding weak tag for
// gzip. Weak comparison makes the two forms interchangeable for If-None-Match.
func exportVariantValidator(etag canonical.ETag, gzipAccepted bool) string {
	if gzipAccepted {
		return etag.Weak
	}
	return etag.Strong
}

// writeExportRevisionHeaders sets the revision-vector headers every 200 and
// 304 export response carries, all describing the SAME snapshot.
func writeExportRevisionHeaders(header http.Header, vector canonical.RevisionVector, validator string) {
	header.Set("Content-Revision", vector.ContentRevision)
	header.Set("Structure-Revision", vector.StructureRevision)
	header.Set("Export-Structure-Hash", vector.ExportStructureHash)
	header.Set("ETag", validator)
	// Both negotiation inputs vary the representation (Accept selects the
	// format, Accept-Encoding the coding), so both are declared (round-1 UX
	// M1: previously only Accept-Encoding was emitted).
	header.Set("Vary", "Accept, Accept-Encoding")
	header.Set("X-Content-Type-Options", "nosniff")
}

// writeExportNotModified answers 304 on the conditional short-circuit path:
// the applicable variant validator and the current revision headers with no
// payload (RFC 7232); no Content-Length is sent.
func (h *Handler) writeExportNotModified(w http.ResponseWriter, vector canonical.RevisionVector, etag canonical.ETag, gzipAccepted bool) {
	writeExportRevisionHeaders(w.Header(), vector, exportVariantValidator(etag, gzipAccepted))
	w.WriteHeader(http.StatusNotModified)
}

// writeExportSnapshotFile streams one materialized disk-backed snapshot
// (P3-002, API-003) with its coherent revision-vector headers, exact-byte
// ETag, and conditional-request behavior. The snapshot arrived materialized
// and validated from the export service — which reads, assembles, validates,
// materializes, and computes the ETag after its read transaction has already
// committed — so this handler only streams the temporary file and cleans it
// up. Cleanup runs on EVERY path (success, error, client disconnect) via
// defer, so an abandoned materialization never leaks disk or the manager's
// bound reservations.
//
// Memory stays bounded during the transfer: the payload is streamed from the
// file through a fixed-size copy buffer (identity) or a streaming gzip writer
// (gzip), never buffered in full. The identity representation carries
// Content-Length from the materialized size; the gzip representation is
// streamed with chunked transfer coding (no Content-Length) because its
// compressed length is only known once compression completes — the
// bounded-memory trade API-003 requires.
func (h *Handler) writeExportSnapshotFile(w http.ResponseWriter, r *http.Request, applicationID, namespace, locale string, materialized *translations.MaterializedSnapshot, format exportFormat, gzipAccepted bool) {
	defer func() { _ = materialized.Cleanup() }()

	etag := materialized.ETag
	vector := materialized.Vector
	// Populate the validator cache on every full read so the next conditional
	// poll can short-circuit (P3-001 round-1 MAJOR-4). The key carries the
	// application incarnation, so a cached tag can never stand for another
	// incarnation's bytes. The ETag was computed by the service over the exact
	// materialized bytes, so it is identical to the in-memory path's validator.
	h.exportValidators.put(newExportValidatorKey(applicationID, materialized.Target.Environment, namespace, locale, format.name, vector), etag)

	validator := exportVariantValidator(etag, gzipAccepted)
	writeExportRevisionHeaders(w.Header(), vector, validator)

	if ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")); ifNoneMatch != "" {
		if canonical.ConditionalStatus(ifNoneMatch, etag) == http.StatusNotModified {
			// 304 carries the applicable validator and the current revision
			// headers with no payload (RFC 7232); no Content-Length is sent.
			w.WriteHeader(http.StatusNotModified)
			return
		}
		// A stale validator answers 200 with the new coherent body below.
	}

	header := w.Header()
	header.Set("Content-Type", format.mediaType)
	// Open the read handle BEFORE committing the status line so an open
	// failure still answers a clean 500 rather than a truncated 200. HEAD
	// runs the identical negotiation and validator computation and returns
	// the same headers with no body, so it never opens the handle.
	var reader io.ReadCloser
	if r.Method != http.MethodHead {
		var err error
		reader, err = materialized.Open()
		if err != nil {
			h.errors.write(w, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
			return
		}
		defer func() { _ = reader.Close() }()
	}
	if gzipAccepted {
		// Streamed gzip: the compressed length is unknown until compression
		// completes, so the response uses chunked transfer coding (no
		// Content-Length) and memory stays bounded by the gzip buffer.
		header.Set("Content-Encoding", "gzip")
	} else {
		header.Set("Content-Length", strconv.FormatInt(materialized.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if gzipAccepted {
		compressed := gzip.NewWriter(w)
		_, _ = io.Copy(compressed, reader)
		_ = compressed.Close()
		return
	}
	_, _ = io.Copy(w, reader)
}

// ---- P3-004 per-locale nested JSON convenience exports (API-007) ----

// handleExportLocale serves GET (and HEAD) on RouteLocaleExport: one
// locale's nested JSON projection across every namespace of the environment.
func (h *Handler) handleExportLocale(w http.ResponseWriter, r *http.Request) {
	h.handleLocaleExport(w, r, "")
}

// handleExportNamespaceLocale serves GET (and HEAD) on
// RouteNamespaceLocaleExport: one locale's nested JSON projection of a
// single namespace.
func (h *Handler) handleExportNamespaceLocale(w http.ResponseWriter, r *http.Request) {
	h.handleLocaleExport(w, r, r.PathValue("namespaceSlug"))
}

// handleLocaleExport runs one per-locale convenience export request end to
// end (P3-004, API-007). namespace is the selected namespace slug, or "" for
// the complete-environment locale export. The locale comes from the path
// segment, never a query parameter or Accept parameter.
//
// The format is FIXED to application/json (the convenience format's whole
// point is that runtime loaders consume plain JSON without vendor media
// type parsing), so there is no Accept negotiation — an Accept header is
// simply ignored on these routes. Accept-Encoding negotiation, the P3-008
// overload gates, authorization, rate limiting, revision-vector headers,
// exact-byte ETags, and conditional-request behavior are IDENTICAL to the
// canonical export path (handleExport); only the representation codec and
// the locale path segment differ.
func (h *Handler) handleLocaleExport(w http.ResponseWriter, r *http.Request, namespace string) {
	// P3-008: export concurrency gate — acquire before any work so overload
	// is shed before validation, authorization, or storage access.
	if h.exportSemaphore != nil {
		if !h.exportSemaphore.Acquire() {
			h.errors.write(w, http.StatusServiceUnavailable, CodeOverloaded, staticMessage(CodeOverloaded), true, h.effectiveRetryAfterSeconds())
			return
		}
		defer h.exportSemaphore.Release()
	}
	// P3-008: export handler timeout bounds the whole invocation.
	if h.exportTimeout > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), h.exportTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}
	if !h.requireNoQueryParams(w, r) || !h.requireNoRequestBody(w, r) {
		return
	}
	// Grant-independent path validation BEFORE any gate (ADR-0030 round-1
	// F1), including the ADR-0007 locale tag check.
	locale := r.PathValue("locale")
	scope := requestScope{
		appSlug:     r.PathValue("applicationSlug"),
		environment: r.PathValue("environmentSlug"),
		namespace:   namespace,
		locale:      locale,
	}
	valid := domain.ValidateSlug(scope.appSlug) == nil && domain.ValidateSlug(scope.environment) == nil
	if namespace != "" {
		valid = valid && domain.ValidateSlug(namespace) == nil
	}
	valid = valid && domain.ValidateLocale(locale) == nil
	if !valid {
		h.writeValidationError(w)
		return
	}
	// The convenience format is always application/json; only the content
	// CODING is negotiated.
	gzipAccepted, ok := h.negotiateExportEncoding(w, r)
	if !ok {
		return
	}
	if !h.resolveAndAuthorizeExport(w, r, &scope) {
		return
	}
	// P3-008: per-subject export rate limit — checked after authorization
	// (the subject is only known then) and before any storage access.
	if h.exportRateLimit != nil {
		if !h.exportRateLimit.Allow(scope.actor.Subject.String()) {
			h.errors.write(w, http.StatusTooManyRequests, CodeRateLimited, staticMessage(CodeRateLimited), true, h.effectiveRetryAfterSeconds())
			return
		}
	}
	cmd := translations.ExportCommand{
		ApplicationSlug: scope.application.Slug,
		EnvironmentSlug: scope.environment,
		NamespaceSlug:   namespace,
	}
	// Conditional request short-circuit through the revision-vector
	// validator cache (P3-001 round-1 MAJOR-4), with the locale as part of
	// the cache key so two locales of the same scope never share an entry.
	if ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")); ifNoneMatch != "" {
		vector, err := h.service.ExportRevisionVector(scope.ctx, scope.actor, cmd)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		key := newExportValidatorKey(scope.application.ID, scope.environment, namespace, locale, exportFormatLocaleJSON.name, vector)
		if etag, cached := h.exportValidators.get(key); cached {
			if canonical.ConditionalStatus(ifNoneMatch, etag) == http.StatusNotModified {
				h.writeExportNotModified(w, vector, etag, gzipAccepted)
				return
			}
		}
	}
	// Full read: the service reads the same consistent snapshot as the
	// canonical export, projects it onto the requested locale, and
	// materializes the nested JSON into a bounded temporary file.
	materialized, err := h.service.ExportLocaleSnapshotFile(scope.ctx, scope.actor, cmd, locale)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeExportSnapshotFile(w, r, scope.application.ID, namespace, locale, materialized, exportFormatLocaleJSON, gzipAccepted)
}
