// Package translationapi implements the canonical REST translation endpoints
// of implementation plan P2-009 (requirements API-001, API-006, API-008,
// AUTH-003): the resource-oriented HTTP/JSON surface under /v1 that mounts the
// P2-007/P2-008 internal/translations service behind the P2-005 reqscope
// fail-closed middleware.
//
// # Scope
//
// The package owns the HTTP wire contract for the published translation
// endpoints (see internal/translations.Operations):
//
//   - Canonical request decoding (path parameters, structured query filters,
//     the Idempotency-Key header, the canonical value-write body) and
//     canonical response encoding (translation resources, cursor-paginated
//     cell pages, and the mutation-result-v1 / idempotent-replay-v1
//     envelopes).
//   - Structured errors in the contract error envelope
//     (application/vnd.i18n.error+json; schema=1), with the service's
//     internal code namespace mapped onto the normative registry in
//     docs/contract/error-codes-v1.json (ADR-0026).
//   - Action-specific authorization through the reqscope Enforcer gates
//     (ADR-0035 section 4): direct writes fail wholly with 403
//     (AuthorizeDirect), single-resource reads answer 404 under the
//     anti-enumeration policy (AuthorizeSingle), and application resolution
//     applies the cross-application API-key bind at resolution time
//     (ResolveApplication).
//   - The API-008 wire behavior: ULID keys scoped by subject+operation+
//     application with the canonical payload hash are executed by the
//     service; this package renders the recorded first outcome
//     (mutation-result-v1 on success, the structured error with
//     Idempotency-Replayed: false on a recorded failure) and the replay
//     (idempotent-replay-v1 with Idempotency-Replayed: true), per the
//     OpenAPI x-api008-replay-contract rule.
//   - The AUTH-003 write/read independence rule on the wire: content.write
//     does NOT imply content.read, so a write-only caller never receives
//     translation value content — including the latest value a 409
//     value_version_conflict carries for explicit resolution (RT-001),
//     which is presented only when the caller also holds content.read.
//
// The package deliberately does NOT implement: the translation domain
// semantics (internal/translations), the authorization engine
// (internal/authz), the idempotency primitive (internal/idempotency), the
// fail-closed middleware (internal/reqscope), CSRF enforcement (the mounting
// composition root wraps cookie-authenticated mutations with the P1-003
// identity.Handler.RequireCSRF per ADR-0035 section 7; API-key bearer
// requests do not use the browser CSRF flow), or the cmd/server mounting
// (P2-014).
//
// # Dependencies
//
// The package depends on the standard library (net/http), internal/translations
// (the service under mount), internal/reqscope (the gates), internal/authz
// (subject/action types), internal/domain (the input validators and sentinel
// errors), internal/idempotency (the contract error type), and
// internal/canonical (the canonical JSON codec). It imports no concrete
// database adapter and no driver (tests/architecture enforces the internal/api
// layering rule) and runs unchanged on SQLite and PostgreSQL (ARC-003).
package translationapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/translations"
)

// Contract media types (ADR-0010, docs/contract/schemas).
const (
	// errorMediaType is the structured error envelope media type.
	errorMediaType = "application/vnd.i18n.error+json; schema=1"
	// mutationMediaType is the canonical mutation-result / idempotent-replay
	// envelope media type (canonical.JSONMediaType).
	mutationMediaType = canonical.JSONMediaType
)

// Contract error codes this package emits. Every code is registered in
// docs/contract/error-codes-v1.json (ADR-0010); this package adds no new
// codes. The service's internal code namespace is mapped onto these registry
// codes by mapServiceCode (see the mapping table there).
const (
	// P4-007 fix round (quality minor 5): the registered contract codes that
	// the exact-replace flows share with the service layer are defined ONCE
	// in the translations package and aliased here — two sources of truth for
	// registered codes could diverge silently (lesson 1: codes must match
	// docs/contract/error-codes-v1.json). The alias keeps every pre-existing
	// call site unchanged while the string literal lives in exactly one place.
	CodeValidationFailed    = translations.CodeValidationFailed
	CodeResourceNotFound    = "resource_not_found"
	CodePermissionDenied    = "permission_denied"
	CodeRevisionConflict    = "revision_conflict"
	CodeValueTooLarge       = "value_too_large"
	CodeInternalError       = "internal_error"
	CodeDatabaseUnavailable = "database_unavailable"
	CodeInvalidJSON         = translations.CodeInvalidJSON
	// P3-005 round-1 minor: NDJSON framing errors (missing final LF, CRLF,
	// blank line, non-canonical record) use the registry's invalid_ndjson
	// code, distinct from invalid_json (malformed JSON syntax) and
	// validation_failed (semantic schema violations).
	CodeInvalidNDJSON               = translations.CodeInvalidNDJSON
	CodeInvalidIdempotencyKey       = "invalid_idempotency_key"
	CodeIdempotencyPayloadMismatch  = "idempotency_payload_mismatch"
	CodeIdempotencyKeyExpired       = "idempotency_key_expired"
	CodeIdempotencyWaitTimeout      = "idempotency_wait_timeout"
	CodeIdempotencyRecoveryRequired = "idempotency_recovery_required"
	// P2-009 round-1 (quality minor 5 / tests minor 7): named constants for
	// the remaining registered codes instead of magic strings at the call
	// sites. All are registered in docs/contract/error-codes-v1.json.
	CodePayloadTooLarge           = "payload_too_large"
	CodeIdempotencyClockSkew      = "idempotency_clock_skew"
	CodeInvalidIdempotencySubject = "invalid_idempotency_subject"
	CodeInvalidIdempotencyScope   = "invalid_idempotency_scope"
	CodeInvalidIdempotencyPayload = "invalid_idempotency_payload"
	// P3-005: bulk upsert contract codes (registered in
	// docs/contract/error-codes-v1.json).
	CodeBulkLimitExceeded    = "bulk_limit_exceeded"
	CodeUnsupportedMediaType = "unsupported_media_type"
	// P3-002: disk-backed snapshot materialization bound violations map onto
	// these ALREADY-REGISTERED codes (no new code is added):
	// CodePayloadTooLarge (above) for one export exceeding its per-file bound,
	// and CodeOverloaded for aggregate temporary-storage / open-file saturation.
	CodeOverloaded = "overloaded"
	// P3-008: the per-subject token bucket exhaustion maps onto the
	// ALREADY-REGISTERED rate_limited code (429, retryable, Retry-After
	// required per docs/contract/error-codes-v1.json).
	CodeRateLimited = "rate_limited"
	// The receipt-flow contract codes the service propagates directly in
	// receipt flows (ValidatePreviewReceipt / CheckPreviewReceipt / preview
	// issuance rejections carry the receipts package's registry codes through
	// the service layer). All are registered in
	// docs/contract/error-codes-v1.json; this package adds no new codes.
	CodeInvalidReceipt      = "invalid_receipt"
	CodeReceiptStale        = "receipt_stale"
	CodeReceiptExpired      = "receipt_expired"
	CodeReceiptHashMismatch = "receipt_hash_mismatch"
	// P4-007: the exact-replace desired-state contract codes the service
	// propagates directly (the strict parser's classified rejections). All
	// are registered in docs/contract/error-codes-v1.json; this package adds
	// no new codes. P4-007 fix round (quality minor 5): aliased to the single
	// definition in the translations package.
	CodeDesiredStateIncomplete = translations.CodeDesiredStateIncomplete
	CodeUnknownField           = translations.CodeUnknownField
	CodeDuplicateKey           = translations.CodeDuplicateKey
	CodeInvalidCanonicalJSON   = translations.CodeInvalidCanonicalJSON
)

// Fixed error-envelope messages. They are package constants so every call
// site emits byte-identical text for the same condition and messages never
// echo request paths, slugs, credentials, or translation value content
// (mirroring the reqscope and identity layers; P2-001 review round 1 F1:
// raw error text can embed driver/SQL details and must never reach the
// client).
const (
	messageValidationFailed    = "the request is not valid"
	messageResourceNotFound    = "the requested resource was not found"
	messagePermissionDenied    = "the subject lacks the required grant"
	messageRevisionConflict    = "the value was modified by another writer; fetch the latest value and retry with a fresh idempotency key"
	messageValueTooLarge       = "the translation value exceeds the 1 MiB limit"
	messageInternalError       = "the request could not be completed"
	messageDatabaseUnavailable = "the database is temporarily unavailable; retry shortly"
	messageInvalidJSON         = "the request body is not valid JSON"
	// messageDiffSnapshotChanged is the fixed client-facing text for a
	// stale diff presentation cursor (P4-002; wire code revision_conflict).
	messageDiffSnapshotChanged = "the diff snapshot changed since this page was issued; restart the review from the first page"
	// messageCopyPredecessorChanged is the fixed client-facing text for the
	// copy-planning predecessor re-verification rejection (P4-004 fix round
	// ruling m6; wire code revision_conflict — the registered code, with a
	// copy-specific fixed message naming the recovery).
	messageCopyPredecessorChanged = "the environment order changed since this review began; restart the copy review with a fresh preview"
	// messageCopySnapshotChanged is the fixed client-facing text for a
	// stale copy-preview basis (P4-006 fix round ruling ux-1, recorded in
	// ADR-0055; wire code revision_conflict): the declared review basis or
	// a bound revision no longer matches the planned copy state. Unlike the
	// diff-specific message, it names the truthful recovery for a FIRST-page
	// copy preview, where no page was ever issued — request a fresh copy
	// preview.
	messageCopySnapshotChanged = "the copy snapshot changed since this preview was issued; request a fresh copy preview"
	// messageExactReplaceSnapshotChanged is the fixed client-facing text for
	// an exact-replace target-content staleness rejection (P4-007, recorded
	// in ADR-0056; wire code revision_conflict): the declared review basis or
	// a bound target content revision no longer matches the planned
	// exact-replace state — emitted by the preview (any bound counter) and by
	// the apply (target content revision mismatches; structure mismatches
	// classify receipt_stale per the registered golden matrix). Like the
	// copy-specific message, it names the truthful recovery for a FIRST-page
	// preview, where no page was ever issued — request a fresh exact-replace
	// preview.
	messageExactReplaceSnapshotChanged = "the exact-replace snapshot changed since this preview was issued; request a fresh exact-replace preview"
)

// databaseUnavailableRetryAfterSeconds is the conservative Retry-After hint
// for 503 database_unavailable responses (ADR-0026 D2), matching the identity
// and reqscope layers.
const databaseUnavailableRetryAfterSeconds = 5

// errorEnvelope is the structured error contract
// (docs/contract/schemas/error-v1.schema.json), identical in shape to the
// identity HTTP layer's and the reqscope middleware's envelope so every /v1
// error response is uniform.
type errorEnvelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	Kind          string    `json:"kind"`
	Error         errorBody `json:"error"`
}

// errorBody is the error object inside the envelope. Details is emitted as an
// empty array on every path except the P4-007 DFF-007 completeness family
// (fix-round ruling: the offending key/locale is the client's own payload, so
// a populated {field, reason, message} detail leaks nothing about server
// state), matching the identity layer's pre-existing envelope shape
// (ADR-0035 section 7). P2-009 round-1 (ux minor 1): the element type is the
// error-v1 schema's closed {field, reason, message} object — not a bare
// string — so a populated detail validates against
// docs/contract/schemas/error-v1.schema.json instead of violating its items
// schema. The wire shape is unchanged while the array is empty.
type errorBody struct {
	Status            int           `json:"status"`
	Code              string        `json:"code"`
	Message           string        `json:"message"`
	RequestID         string        `json:"requestId"`
	Retryable         bool          `json:"retryable"`
	RetryAfterSeconds int           `json:"retryAfterSeconds,omitempty"`
	Details           []errorDetail `json:"details"`
}

// errorDetail is one structured error detail (error-v1 schema items:
// additionalProperties:false, required field/reason/message).
type errorDetail struct {
	Field   string `json:"field"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// errorWriter emits contract error envelopes with a fresh request ID. The
// clock and request-ID generator are constructor-injected so tests control
// them (the same seam the reqscope errorWriter exposes).
type errorWriter struct {
	now          func() time.Time
	newRequestID func() (string, error)
}

func newErrorWriter() *errorWriter {
	w := &errorWriter{now: func() time.Time { return time.Now().UTC() }}
	w.newRequestID = func() (string, error) { return newRequestULID(w.now()) }
	return w
}

// write emits the structured error envelope with a fresh request ID.
// retryAfterSeconds > 0 sets Retry-After and the envelope field (ADR-0012).
// P2-009 round-1 (perf nits): the envelope is marshaled once and written in a
// single Write call rather than encoding straight onto the ResponseWriter.
func (w *errorWriter) write(rw http.ResponseWriter, status int, code, message string, retryable bool, retryAfterSeconds int) {
	w.writeDetailed(rw, status, code, message, retryable, retryAfterSeconds, nil)
}

// writeDetailed emits the structured error envelope with optional structured
// details (P4-007 fix round: the error-v1 {field, reason, message} details,
// populated ONLY for the DFF-007 completeness family — the offending
// key/locale/namespace is the caller's own payload, so naming it leaks
// nothing about server state; authorization and existence rejections keep
// the generic anti-enumeration pattern and pass nil). A nil/empty details
// slice renders the pre-existing always-empty details array, so the wire
// shape is unchanged for every other error path.
func (w *errorWriter) writeDetailed(rw http.ResponseWriter, status int, code, message string, retryable bool, retryAfterSeconds int, details []translations.ErrorDetail) {
	requestID, err := w.newRequestID()
	if err != nil {
		requestID = "00000000000000000000000000"
	}
	if retryAfterSeconds > 0 {
		rw.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Type", errorMediaType)
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.WriteHeader(status)
	wireDetails := make([]errorDetail, 0, len(details))
	for _, d := range details {
		wireDetails = append(wireDetails, errorDetail{Field: d.Field, Reason: d.Reason, Message: d.Message})
	}
	body, err := json.Marshal(errorEnvelope{
		SchemaVersion: 1,
		Kind:          "error",
		Error: errorBody{
			Status:            status,
			Code:              code,
			Message:           message,
			RequestID:         requestID,
			Retryable:         retryable,
			RetryAfterSeconds: retryAfterSeconds,
			Details:           wireDetails,
		},
	})
	if err != nil {
		// The envelope is a fixed flat struct of strings and ints, so a
		// marshal failure is a programmer error; fail closed with an empty
		// body rather than a partial write.
		return
	}
	_, _ = rw.Write(append(body, '\n'))
}

// contractError is one mapped contract error response: the registry status
// and code, the fixed client message, the retry metadata, and any structured
// wire details (P4-007 fix round: populated ONLY for the DFF-007 completeness
// family, whose subject is the caller's own payload — authz/existence paths
// stay generic per the anti-enumeration pattern).
type contractError struct {
	Status            int
	Code              string
	Message           string
	Retryable         bool
	RetryAfterSeconds int
	Details           []translations.ErrorDetail
}

// staticMessage returns the fixed client-facing message for one contract
// error code. Raw error text is never sent to the client.
func staticMessage(code string) string {
	switch code {
	case CodeValidationFailed:
		return messageValidationFailed
	case CodeResourceNotFound:
		return messageResourceNotFound
	case CodePermissionDenied:
		return messagePermissionDenied
	case CodeRevisionConflict:
		return messageRevisionConflict
	case CodeValueTooLarge:
		return messageValueTooLarge
	case CodeDatabaseUnavailable:
		return messageDatabaseUnavailable
	case CodeInvalidJSON:
		return messageInvalidJSON
	case CodeInvalidNDJSON:
		return "the request body is not valid canonical NDJSON framing"
	case CodeDesiredStateIncomplete:
		// P4-007: the DFF-007 completeness rejection — the desired payload
		// omitted a required application namespace or locale.
		return "the desired state is incomplete: every application namespace and locale must be present"
	case CodeUnknownField:
		return "the request body contains an unknown field"
	case CodeDuplicateKey:
		return "the request body contains a duplicate key, namespace, locale, or record identity"
	case CodeInvalidCanonicalJSON:
		return "the request body is valid JSON but not the required canonical form"
	case CodeInvalidIdempotencyKey:
		// P2-009 round-1 (ux minor 6): the message covers the ABSENT header
		// as well as a malformed one — the previous text ("is not a canonical
		// uppercase ULID") was misleading when the header was missing entirely.
		return "Idempotency-Key is required and must be a canonical uppercase ULID"
	case CodeIdempotencyPayloadMismatch:
		return "the idempotency key was already used with a different payload"
	case CodeIdempotencyKeyExpired:
		return "the idempotency key has expired"
	case CodeIdempotencyWaitTimeout:
		return "the original operation is still running; retry shortly"
	case CodeIdempotencyRecoveryRequired:
		return "the original operation outcome is uncertain; reconcile before retrying"
	case CodeIdempotencyClockSkew:
		return "the idempotency key timestamp is outside the accepted clock skew"
	case CodeInvalidIdempotencySubject, CodeInvalidIdempotencyScope, CodeInvalidIdempotencyPayload:
		return "the idempotency scope is not valid for this operation"
	case CodeBulkLimitExceeded:
		// P3-008 round-1 UX D2: the limits are configurable
		// (overload.write.maxValues / overload.write.maxDecodedBytes), so the
		// message references the configured limits rather than hardcoding the
		// DOM-013 default values — an operator who lowers maxValues to 500
		// must not have clients told their 600-item batch "exceeds the
		// 10,000-value limit".
		return "the bulk upsert exceeds the configured value-count or decoded-size limit"
	case CodePayloadTooLarge:
		// P3-002: also emitted when a disk-backed export snapshot exceeds the
		// configured per-file temporary-storage bound.
		return "the payload exceeds the configured size limit"
	case CodeOverloaded:
		// P3-002: aggregate snapshot temporary-storage or open-file saturation.
		return "the server is overloaded; retry shortly"
	case CodeRateLimited:
		// P3-008: per-subject token bucket exhaustion.
		return "the request rate limit is exceeded; retry after the indicated delay"
	case CodeUnsupportedMediaType:
		return "the request media type is not accepted; use the versioned canonical JSON or NDJSON media type"
	case CodeInvalidReceipt:
		return "the receipt token is not valid"
	case CodeReceiptStale:
		return "the receipt no longer matches the current state; request a fresh preview"
	case CodeReceiptExpired:
		return "the receipt has expired; request a fresh preview"
	case CodeReceiptHashMismatch:
		return "the receipt does not match the presented payload; request a fresh preview"
	default:
		return messageInternalError
	}
}

// mapError maps any error onto the contract error response. The inspection
// order is load-bearing and mirrors the identity logout handler's
// writeIdempotencyError:
//
//  1. The DOM-013 value-size sentinel is checked FIRST because the service's
//     pre-execution validation collapses it into invalid_translation_value;
//     the wrapped cause is the only place the too-large distinction survives,
//     and the registry maps it to 413 value_too_large.
//  2. An *idempotency.Error carries the registered code, status, and
//     Retry-After directly (the service wraps it inside a *translations.Error
//     that preserves status/code but not Retry-After), so it is read before
//     the generic mappings. It wins over the storage-sentinel check because a
//     primitive rejection (e.g. idempotency_recovery_required joining a
//     storage cause) is more specific than a generic 503.
//  3. A context.DeadlineExceeded (handler timeout from the P3-008
//     WithExportTimeout/WithWriteTimeout contexts) maps to a retryable 503
//     overloaded with the configured Retry-After — checked BEFORE the
//     storage-unavailable sentinels because a deadline firing during a
//     database operation wraps the context error inside a storage-error
//     chain, and the timeout is the root cause (P3-008 round-1 TESTS).
//  4. Either storage-unavailable sentinel — domain, idempotency, or
//     receipts — maps to a retryable 503
//     database_unavailable (ADR-0026 D2) via errors.Is on the WHOLE wrapped
//     chain — checked BEFORE the *translations.Error branch (P2-009 round-1
//     F4): the service wraps every handler error in a *translations.Error,
//     so a service-code-first order made this branch unreachable for
//     service-originated infrastructure failures and they surfaced as 500
//     internal_error instead of the mandated 503.
//  5. A raw *receipts.Error carries its registered status/code directly —
//     defense in depth for any path that leaks the primitive's error
//     unwrapped.
//  6. A *translations.Error maps its service-namespace code onto the
//     registry via mapServiceCode (which also passes through the
//     receipt-flow registry codes the service propagates directly).
//  7. Anything else is a 500.
//
// P3-008 round-1: mapError takes the handler's configured retryAfterSeconds
// so that every 503 overloaded path (snapshot-storage saturation, handler
// timeout via context.DeadlineExceeded) honors the SAME configured
// Retry-After value (UX D3: previously snapshot saturation hardcoded
// databaseUnavailableRetryAfterSeconds=5 while semaphore saturation honored
// the configured value — same status+code, two behaviors). The
// database_unavailable 503 keeps its own conservative fixed hint
// (databaseUnavailableRetryAfterSeconds) because it signals a different
// failure domain (storage connectivity, not overload shedding).
func mapError(err error, retryAfterSeconds int) contractError {
	if errors.Is(err, domain.ErrTranslationValueTooLarge) {
		return contractError{Status: http.StatusRequestEntityTooLarge, Code: CodeValueTooLarge, Message: messageValueTooLarge}
	}
	// P3-005: the DOM-013 bulk-limit sentinel maps to 413 bulk_limit_exceeded,
	// checked alongside the value-size sentinel because the service's
	// pre-execution validation collapses it into bulk_limit_exceeded and the
	// wrapped cause is the only place the 413 distinction survives.
	if errors.Is(err, domain.ErrBulkUpsertLimitExceeded) {
		return contractError{Status: http.StatusRequestEntityTooLarge, Code: CodeBulkLimitExceeded, Message: staticMessage(CodeBulkLimitExceeded)}
	}
	var idemErr *idempotency.Error
	if errors.As(err, &idemErr) {
		return contractError{
			Status:            idemErr.Status,
			Code:              idemErr.Code,
			Message:           staticMessage(idemErr.Code),
			Retryable:         idemErr.Code == CodeIdempotencyWaitTimeout,
			RetryAfterSeconds: idemErr.RetryAfterSeconds,
		}
	}
	// P3-008 round-1 TESTS: a handler timeout (context.DeadlineExceeded from
	// the WithExportTimeout/WithWriteTimeout context) maps to a retryable 503
	// overloaded with the configured Retry-After — NOT a 500 internal_error
	// and NOT a 503 database_unavailable. The check MUST come BEFORE the
	// storage-unavailable sentinels: when a deadline fires during a database
	// operation, the driver wraps the context error inside a storage-error
	// chain, and the timeout is the ROOT CAUSE (the storage error is a
	// symptom). Checking storage first would misreport an overload-shedding
	// timeout as a database connectivity failure.
	if errors.Is(err, context.DeadlineExceeded) {
		return contractError{
			Status: http.StatusServiceUnavailable, Code: CodeOverloaded,
			Message: staticMessage(CodeOverloaded), Retryable: true, RetryAfterSeconds: retryAfterSeconds,
		}
	}
	if errors.Is(err, domain.ErrStorageUnavailable) || errors.Is(err, idempotency.ErrStorageUnavailable) || errors.Is(err, receipts.ErrStorageUnavailable) {
		return contractError{
			Status: http.StatusServiceUnavailable, Code: CodeDatabaseUnavailable,
			Message: messageDatabaseUnavailable, Retryable: true, RetryAfterSeconds: databaseUnavailableRetryAfterSeconds,
		}
	}
	// P3-002 (API-003, SEC-004): disk-backed snapshot materialization bound
	// violations, inspected on the whole wrapped chain BEFORE the generic
	// *translations.Error branch (the service wraps them, so a service-code-first
	// order would hide them) — the same sentinel-first pattern as the storage
	// sentinels above. A single export exceeding the configured per-file bound
	// is a 413 payload_too_large (retrying cannot shrink the export); aggregate
	// temporary-storage or open-file saturation is a retryable 503 overloaded.
	// Both codes are already registered in docs/contract/error-codes-v1.json;
	// this adds no new code.
	if errors.Is(err, snapshotfile.ErrFileTooLarge) {
		return contractError{
			Status: http.StatusRequestEntityTooLarge, Code: CodePayloadTooLarge,
			Message: staticMessage(CodePayloadTooLarge),
		}
	}
	if errors.Is(err, snapshotfile.ErrStorageExceeded) || errors.Is(err, snapshotfile.ErrTooManyOpenFiles) {
		// P3-008 round-1 UX D3: snapshot-storage saturation honors the SAME
		// configured retryAfterSeconds as every other 503 overloaded path.
		return contractError{
			Status: http.StatusServiceUnavailable, Code: CodeOverloaded,
			Message: staticMessage(CodeOverloaded), Retryable: true, RetryAfterSeconds: retryAfterSeconds,
		}
	}
	// A raw *receipts.Error that reaches the HTTP layer unwrapped carries its
	// registered status and code directly
	// (the service normally wraps receipt rejections into a *translations.Error
	// preserving status/code, so this branch is defense in depth for any path
	// that leaks the primitive's error). It is checked AFTER the storage
	// sentinels so an infrastructure failure inside a receipt flow still maps
	// to 503 database_unavailable.
	var receiptErr *receipts.Error
	if errors.As(err, &receiptErr) {
		return contractError{
			Status:  receiptErr.Status,
			Code:    receiptErr.Code,
			Message: staticMessage(receiptErr.Code),
		}
	}
	var svcErr *translations.Error
	if errors.As(err, &svcErr) {
		ce := mapServiceCode(svcErr.Code)
		// P4-007 fix round: carry the service's structured wire details
		// through (populated only by the DFF-007 completeness family — the
		// caller's own payload; every other path leaves them nil).
		ce.Details = svcErr.Details
		return ce
	}
	return contractError{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: messageInternalError}
}

// mapServiceCode maps one translations service-namespace code onto the
// normative contract registry (docs/contract/error-codes-v1.json). The
// registry deliberately uses GENERIC codes — one resource_not_found for every
// missing-resource sentinel, one validation_failed for every input sentinel,
// one revision_conflict for the optimistic-concurrency conflict — so the wire
// response never reveals which specific resource or rule fired (anti-
// enumeration) and clients handle a small stable code set. The service's
// finer-grained codes remain the service-level contract asserted by the
// P2-007/P2-008 suites; this mapping is the HTTP layer's contract
// responsibility (P2-009). Recorded outcomes keep their recorded HTTP status;
// the code string changes. P2-009 round-1 (ux minor 8): the statuses agree
// for every code the service can now RECORD — translation_value_too_large is
// classified known=false (413 is not in the x-api008 recordableStatuses), so
// the one historical disagreement (service 400 vs registry 413) can no longer
// reach a recorded outcome.
func mapServiceCode(code string) contractError {
	switch code {
	case translations.CodePermissionDenied:
		return contractError{Status: http.StatusForbidden, Code: CodePermissionDenied, Message: messagePermissionDenied}
	case translations.CodeApplicationNotFound,
		translations.CodeEnvironmentNotFound,
		translations.CodeNamespaceNotFound,
		translations.CodeLanguageNotFound,
		translations.CodeTranslationKeyNotFound:
		return contractError{Status: http.StatusNotFound, Code: CodeResourceNotFound, Message: messageResourceNotFound}
	case translations.CodeInvalidArgument,
		translations.CodeInvalidTranslationKey,
		translations.CodeInvalidTranslationValue:
		return contractError{Status: http.StatusBadRequest, Code: CodeValidationFailed, Message: messageValidationFailed}
	case translations.CodeTranslationValueTooLarge:
		return contractError{Status: http.StatusRequestEntityTooLarge, Code: CodeValueTooLarge, Message: messageValueTooLarge}
	case translations.CodeBulkUpsertLimitExceeded:
		return contractError{Status: http.StatusRequestEntityTooLarge, Code: CodeBulkLimitExceeded, Message: staticMessage(CodeBulkLimitExceeded)}
	case translations.CodeValueVersionConflict:
		return contractError{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: messageRevisionConflict}
	case translations.CodeDiffSnapshotChanged:
		// P4-002: a diff presentation cursor whose bound snapshot
		// fingerprint (revision vectors plus change-set hash) no longer
		// matches the fresh state maps onto the ALREADY-REGISTERED
		// revision_conflict code (409 — "a value, content, or structure
		// revision no longer matches"); no new contract code is added
		// (ADR-0052). The fixed message names the diff-specific recovery:
		// restart the review from the first page.
		return contractError{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: messageDiffSnapshotChanged}
	case translations.CodeCopyPredecessorChanged:
		// P4-004 fix round ruling m6: the copy plan's in-snapshot predecessor
		// re-verification failed — the environment order changed since the
		// caller's view (a concurrent reorder) — maps onto the
		// ALREADY-REGISTERED revision_conflict code (409); no new contract
		// code is added (ADR-0054). The fixed message names the copy-specific
		// recovery: restart the copy review with a fresh preview.
		return contractError{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: messageCopyPredecessorChanged}
	case translations.CodeCopySnapshotChanged:
		// P4-006 fix round ruling ux-1: a copy preview whose declared basis
		// or bound revisions no longer match the planned copy state maps
		// onto the ALREADY-REGISTERED revision_conflict code (409); no new
		// contract code is added (ADR-0055). The fixed message names the
		// copy-specific recovery — request a fresh copy preview — which is
		// truthful even on a first page where no page was ever issued (the
		// diff-specific message is not).
		return contractError{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: messageCopySnapshotChanged}
	case translations.CodeExactReplaceSnapshotChanged:
		// P4-007: an exact-replace preview or apply whose declared basis or
		// bound TARGET CONTENT revisions no longer match the planned
		// exact-replace state maps onto the ALREADY-REGISTERED
		// revision_conflict code (409); no new contract code is added
		// (ADR-0056, the P4-006 ux-1 pattern; the registered golden apply
		// matrix classifies a target content revision mismatch as
		// revision_conflict and a structure revision mismatch as
		// receipt_stale). The fixed message names the exact-replace-specific
		// recovery — request a fresh exact-replace preview — truthful even on
		// a first page.
		return contractError{Status: http.StatusConflict, Code: CodeRevisionConflict, Message: messageExactReplaceSnapshotChanged}
	case translations.CodeDesiredStateIncomplete:
		// P4-007: the DFF-007 completeness rejection propagates its
		// registered code with its registered status.
		return contractError{Status: http.StatusBadRequest, Code: CodeDesiredStateIncomplete, Message: staticMessage(CodeDesiredStateIncomplete)}
	case translations.CodeUnknownField:
		return contractError{Status: http.StatusBadRequest, Code: CodeUnknownField, Message: staticMessage(CodeUnknownField)}
	case translations.CodeDuplicateKey:
		return contractError{Status: http.StatusBadRequest, Code: CodeDuplicateKey, Message: staticMessage(CodeDuplicateKey)}
	case translations.CodeInvalidJSON:
		return contractError{Status: http.StatusBadRequest, Code: CodeInvalidJSON, Message: messageInvalidJSON}
	case translations.CodeInvalidCanonicalJSON:
		return contractError{Status: http.StatusBadRequest, Code: CodeInvalidCanonicalJSON, Message: staticMessage(CodeInvalidCanonicalJSON)}
	case translations.CodeInvalidNDJSON:
		return contractError{Status: http.StatusBadRequest, Code: CodeInvalidNDJSON, Message: staticMessage(CodeInvalidNDJSON)}
	case CodePayloadTooLarge:
		// P4-007: the exact-replace desired-payload body ceiling rejection
		// propagates the registered 413 payload_too_large.
		return contractError{Status: http.StatusRequestEntityTooLarge, Code: CodePayloadTooLarge, Message: staticMessage(CodePayloadTooLarge)}
	case CodeUnsupportedMediaType:
		// P4-007: the exact-replace media-type rejection propagates the
		// registered 415 unsupported_media_type.
		return contractError{Status: http.StatusUnsupportedMediaType, Code: CodeUnsupportedMediaType, Message: staticMessage(CodeUnsupportedMediaType)}
	case translations.CodeInternalError:
		return contractError{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: messageInternalError}
	case CodeInvalidReceipt:
		// The receipt-flow registry codes the service propagates directly
		// (the receipts package's contract
		// errors carry their registered status/code through the service
		// layer). Each maps to its registered status with a fixed message.
		return contractError{Status: http.StatusBadRequest, Code: CodeInvalidReceipt, Message: staticMessage(CodeInvalidReceipt)}
	case CodeReceiptStale:
		return contractError{Status: http.StatusConflict, Code: CodeReceiptStale, Message: staticMessage(CodeReceiptStale)}
	case CodeReceiptExpired:
		return contractError{Status: http.StatusConflict, Code: CodeReceiptExpired, Message: staticMessage(CodeReceiptExpired)}
	case CodeReceiptHashMismatch:
		return contractError{Status: http.StatusConflict, Code: CodeReceiptHashMismatch, Message: staticMessage(CodeReceiptHashMismatch)}
	case CodeValidationFailed:
		// The service emits the registry's validation_failed directly for
		// receipt-issuance rejections (P4-003 fix-round ruling 2); pass it
		// through with its registered status instead of collapsing to 500.
		return contractError{Status: http.StatusBadRequest, Code: CodeValidationFailed, Message: messageValidationFailed}
	default:
		// Idempotency contract codes reach here only when they were not
		// wrapped in an *idempotency.Error (defensive); they are already
		// registered, so pass them through with a status derived from the
		// code rather than inventing a new one.
		if status, ok := registeredIdempotencyStatus(code); ok {
			return contractError{Status: status, Code: code, Message: staticMessage(code), Retryable: code == CodeIdempotencyWaitTimeout}
		}
		return contractError{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: messageInternalError}
	}
}

// registeredIdempotencyStatus reports the registered HTTP status for the
// idempotency contract codes that can surface through the service, so a
// pass-through never invents a status.
func registeredIdempotencyStatus(code string) (int, bool) {
	switch code {
	case CodeInvalidIdempotencyKey, CodeIdempotencyClockSkew, CodeInvalidIdempotencySubject, CodeInvalidIdempotencyScope, CodeInvalidIdempotencyPayload:
		return http.StatusBadRequest, true
	case CodeIdempotencyPayloadMismatch:
		return http.StatusConflict, true
	case CodeIdempotencyKeyExpired:
		return http.StatusGone, true
	case CodeIdempotencyWaitTimeout, CodeIdempotencyRecoveryRequired:
		return http.StatusServiceUnavailable, true
	default:
		return 0, false
	}
}

// mapRecordedCode maps a RECORDED outcome's service-namespace failure code
// onto the contract registry code for the replay envelope's failure.code and
// the first-execution error envelope. The recorded HTTP status is preserved
// and only the code string is mapped; per mapServiceCode's note, every code
// the service can record now carries agreeing service/registry statuses
// (P2-009 round-1 ux minor 8). The recorded summary itself is replayed
// byte-identical (API-008), so its state field retains the service-level
// code — a documented distinction between the bounded summary's state and the
// contract error code. Unknown service codes fail closed to internal_error
// through mapServiceCode's default branch (P2-009 round-1 quality minor 4:
// the former extra conditional was dead logic — it returned the same value
// mapServiceCode already produced).
func mapRecordedCode(code string) string {
	return mapServiceCode(code).Code
}

// writeCanonicalJSON emits a response body in the canonical JSON media type
// using the shared canonical marshaler. The payload must already be in the
// map[string]any / []any / scalar form the canonical codec accepts (the
// canonical marshaler deliberately rejects arbitrary structs, so envelopes
// are built as maps at the call site — the same contract the identity
// logout handler's canonicalLogoutValue conversion satisfies).
func (w *errorWriter) writeCanonicalJSON(rw http.ResponseWriter, status int, payload map[string]any) {
	raw, err := canonical.Marshal(payload)
	if err != nil {
		w.write(rw, http.StatusInternalServerError, CodeInternalError, messageInternalError, false, 0)
		return
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Type", mutationMediaType)
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.WriteHeader(status)
	// P2-009 round-1 (perf nits): one Write call — the trailing newline is
	// appended to the marshaled bytes instead of a second Write.
	_, _ = rw.Write(append(raw, '\n'))
}

// formatAPITimestamp renders a timestamp for the wire: millisecond-precision
// UTC, matching the common-v1.schema.json timestamp pattern (storage keeps
// RFC3339Nano; only the wire format is millisecond-precision). It mirrors the
// identity package's formatAPITimestamp.
func formatAPITimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
