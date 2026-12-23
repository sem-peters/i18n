// Package structureapi implements the canonical REST application-structure
// endpoints of implementation plan P2-014 (requirements API-001, API-008,
// AUTH-003, DOM-001, DOM-004, DOM-005, DOM-006): the resource-oriented
// HTTP/JSON surface under /v1 that mounts the internal/structure service
// behind the P2-005 reqscope fail-closed middleware.
//
// # Scope
//
// The package owns the HTTP wire contract for the non-DELETE structure
// endpoints (application list/get/update; environment list/create/get/update/
// reorder; namespace list/create/get/update; language list/add/reorder/
// set-source-locale):
//
//   - Canonical request decoding (the Idempotency-Key header and the closed
//     request bodies) and canonical response encoding (the resource read
//     models and the mutation-result-v1 / idempotent-replay-v1 envelopes).
//   - Structured errors in the contract error envelope
//     (application/vnd.i18n.error+json; schema=1), with the service's
//     internal code namespace mapped onto the normative registry in
//     docs/contract/error-codes-v1.json (ADR-0026).
//   - Application-scoped authorization through the reqscope Enforcer gates
//     (ADR-0035 sections 4-5): mutations gate through AuthorizeApplication
//     (resolve + cross-application bind + the AUTH-003 management-action
//     decision); reads resolve through ResolveApplication and the service
//     enforces the any-application-access rule.
//   - The API-008 wire behavior: ULID keys scoped by subject+operation+
//     APPLICATION with the canonical payload hash are executed by the
//     service; this package renders the recorded first outcome
//     (mutation-result-v1 on success, the structured error with
//     Idempotency-Replayed: false on a recorded failure) and the replay
//     (idempotent-replay-v1 with Idempotency-Replayed: true), per the OpenAPI
//     x-api008-replay-contract rule.
//
// The package deliberately does NOT implement: the structure domain semantics
// (internal/structure), the authorization engine (internal/authz), the
// idempotency primitive (internal/idempotency), the fail-closed middleware
// (internal/reqscope), CSRF enforcement (the mounting composition root wraps
// cookie-authenticated mutations with the P1-003 identity.Handler.RequireCSRF
// per ADR-0035 section 7; API-key bearer requests do not use the browser CSRF
// flow), or the cmd/server mounting (P2-014 composition root). It activates NO
// structure DELETE or cascade route (P7-006 owns approved resource DELETE
// activation).
//
// # Dependencies
//
// The package depends on the standard library (net/http), internal/structure
// (the service under mount), internal/reqscope (the gates), internal/authz
// (subject/action types), internal/domain (the input validators and sentinel
// errors), internal/idempotency (the contract error type), and
// internal/canonical (the canonical JSON codec). It imports no concrete
// database adapter, no driver, and no database/sql (tests/architecture
// enforces the internal/api layering rule) and runs unchanged on SQLite and
// PostgreSQL (ARC-003).
package structureapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/structure"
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
// codes by mapServiceCode.
const (
	CodeValidationFailed            = "validation_failed"
	CodeResourceNotFound            = "resource_not_found"
	CodePermissionDenied            = "permission_denied"
	CodeResourceConflict            = "resource_conflict"
	CodeInternalError               = "internal_error"
	CodeDatabaseUnavailable         = "database_unavailable"
	CodeInvalidJSON                 = "invalid_json"
	CodePayloadTooLarge             = "payload_too_large"
	CodeInvalidIdempotencyKey       = "invalid_idempotency_key"
	CodeIdempotencyPayloadMismatch  = "idempotency_payload_mismatch"
	CodeIdempotencyKeyExpired       = "idempotency_key_expired"
	CodeIdempotencyWaitTimeout      = "idempotency_wait_timeout"
	CodeIdempotencyRecoveryRequired = "idempotency_recovery_required"
	CodeIdempotencyClockSkew        = "idempotency_clock_skew"
	CodeInvalidIdempotencySubject   = "invalid_idempotency_subject"
	CodeInvalidIdempotencyScope     = "invalid_idempotency_scope"
	CodeInvalidIdempotencyPayload   = "invalid_idempotency_payload"
	CodeLanguageNotInCatalog        = "language_not_in_catalog"
	CodeLocaleUseCatalogEntry       = "locale_use_catalog_entry"
)

// Fixed error-envelope messages. They are package constants so every call
// site emits byte-identical text for the same condition and messages never
// echo request paths, slugs, credentials, or user IDs (mirroring the
// reqscope and identity layers; raw error text can embed driver/SQL details
// and must never reach the client).
const (
	messageValidationFailed    = "the request is not valid"
	messageResourceNotFound    = "the requested resource was not found"
	messagePermissionDenied    = "the subject lacks the required grant"
	messageResourceConflict    = "the resource already exists"
	messageInternalError       = "the request could not be completed"
	messageDatabaseUnavailable = "the database is temporarily unavailable; retry shortly"
	messageInvalidJSON         = "the request body is not valid JSON"
	messagePayloadTooLarge     = "the request body exceeds the size limit"
)

// databaseUnavailableRetryAfterSeconds is the conservative Retry-After hint
// for 503 database_unavailable responses (ADR-0026 D2), matching the
// identity, reqscope, translationapi, and applicationapi layers.
const databaseUnavailableRetryAfterSeconds = 5

// maxStructureBodyBytes bounds one structure-mutation request body. The bound
// admits every valid structure payload in its worst-case JSON string encoding
// plus generous slack for the reorder lists; a body beyond it cannot contain
// a valid request and is a 413 payload_too_large before any parsing.
const maxStructureBodyBytes = 1 << 20 // 1 MiB

// errorEnvelope is the structured error contract
// (docs/contract/schemas/error-v1.schema.json), identical in shape to the
// identity HTTP layer's, the reqscope middleware's, and the sibling API
// packages' envelopes so every /v1 error response is uniform.
type errorEnvelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	Kind          string    `json:"kind"`
	Error         errorBody `json:"error"`
}

// errorBody is the error object inside the envelope. Details is always
// emitted as an empty array, matching the identity layer's pre-existing
// envelope shape (ADR-0035 section 7).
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
func (w *errorWriter) write(rw http.ResponseWriter, status int, code, message string, retryable bool, retryAfterSeconds int) {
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
			Details:           []errorDetail{},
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

// writeCanonicalJSON emits a response body in the canonical JSON media type
// using the shared canonical marshaler. The payload must already be in the
// map[string]any / []any / scalar form the canonical codec accepts (the
// canonical marshaler deliberately rejects arbitrary structs, so envelopes
// are built as maps at the call site).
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
	_, _ = rw.Write(append(raw, '\n'))
}

// contractError is one mapped contract error response: the registry status
// and code, the fixed client message, and the retry metadata.
type contractError struct {
	Status            int
	Code              string
	Message           string
	Retryable         bool
	RetryAfterSeconds int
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
	case CodeResourceConflict:
		return messageResourceConflict
	case CodeDatabaseUnavailable:
		return messageDatabaseUnavailable
	case CodeInvalidJSON:
		return messageInvalidJSON
	case CodePayloadTooLarge:
		return messagePayloadTooLarge
	case CodeInvalidIdempotencyKey:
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
	case CodeLanguageNotInCatalog:
		return "the language is not in the predefined catalog"
	case CodeLocaleUseCatalogEntry:
		return "the locale matches a catalog entry; add the catalog entry instead"
	default:
		return messageInternalError
	}
}

// mapError maps any error onto the contract error response. The inspection
// order is load-bearing and mirrors the translationapi and applicationapi
// layers' mapError (ADR-0036 section 7):
//
//  1. An *idempotency.Error carries the registered code, status, and
//     Retry-After directly, so it is read before the generic mappings. It
//     wins over the storage-sentinel check because a primitive rejection is
//     more specific than a generic 503.
//  2. Either storage-unavailable sentinel maps to a retryable 503
//     database_unavailable (ADR-0026 D2) via errors.Is on the WHOLE wrapped
//     chain — checked BEFORE the *structure.Error branch: the service wraps
//     handler errors, so a service-code-first order would make this branch
//     unreachable for service-originated infrastructure failures.
//  3. An *structure.Error maps its service-namespace code onto the registry
//     via mapServiceCode.
//  4. Anything else is a 500.
func mapError(err error) contractError {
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
	if errors.Is(err, domain.ErrStorageUnavailable) || errors.Is(err, idempotency.ErrStorageUnavailable) {
		return contractError{
			Status: http.StatusServiceUnavailable, Code: CodeDatabaseUnavailable,
			Message: messageDatabaseUnavailable, Retryable: true, RetryAfterSeconds: databaseUnavailableRetryAfterSeconds,
		}
	}
	var svcErr *structure.Error
	if errors.As(err, &svcErr) {
		return mapServiceCode(svcErr.Code)
	}
	return contractError{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: messageInternalError}
}

// mapServiceCode maps one structure service-namespace code onto the normative
// contract registry (docs/contract/error-codes-v1.json). The registry
// deliberately uses GENERIC codes — one resource_not_found for every
// missing-resource sentinel, one validation_failed for every input sentinel,
// one resource_conflict for the duplicate-slug conflict — so the wire response
// never reveals which specific resource or rule fired (anti-enumeration) and
// clients handle a small stable code set. The catalog-resolution codes
// (language_not_in_catalog, locale_use_catalog_entry) are registered contract
// codes and pass through.
func mapServiceCode(code string) contractError {
	switch code {
	case structure.CodePermissionDenied:
		return contractError{Status: http.StatusForbidden, Code: CodePermissionDenied, Message: messagePermissionDenied}
	case structure.CodeApplicationNotFound,
		structure.CodeEnvironmentNotFound,
		structure.CodeNamespaceNotFound,
		structure.CodeLanguageNotFound:
		return contractError{Status: http.StatusNotFound, Code: CodeResourceNotFound, Message: messageResourceNotFound}
	case structure.CodeResourceConflict,
		structure.CodeSourceLanguageProtected:
		return contractError{Status: http.StatusConflict, Code: CodeResourceConflict, Message: messageResourceConflict}
	case structure.CodeInvalidArgument:
		return contractError{Status: http.StatusBadRequest, Code: CodeValidationFailed, Message: messageValidationFailed}
	case structure.CodeLanguageNotInCatalog:
		return contractError{Status: http.StatusBadRequest, Code: CodeLanguageNotInCatalog, Message: staticMessage(CodeLanguageNotInCatalog)}
	case structure.CodeLocaleUseCatalogEntry:
		return contractError{Status: http.StatusBadRequest, Code: CodeLocaleUseCatalogEntry, Message: staticMessage(CodeLocaleUseCatalogEntry)}
	case structure.CodeInternalError:
		return contractError{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: messageInternalError}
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
// and only the code string is mapped; the recorded summary itself is replayed
// byte-identical (API-008), so its state field retains the service-level code
// — a documented distinction between the bounded summary's state and the
// contract error code (ADR-0036 section 7).
func mapRecordedCode(code string) string {
	return mapServiceCode(code).Code
}

// formatAPITimestamp renders a timestamp for the wire: millisecond-precision
// UTC, matching the common-v1.schema.json timestamp pattern (storage keeps
// RFC3339Nano; only the wire format is millisecond-precision).
func formatAPITimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// formatRevision renders a revision for the wire: an unsigned 64-bit decimal
// integer encoded as a string, never a JSON number (common-v1.schema.json
// #$defs/revision).
func formatRevision(revision int64) string {
	return fmt.Sprintf("%d", revision)
}
