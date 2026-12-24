package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Deterministic CLI exit codes (CLT-004). Every command maps its outcome onto
// exactly one of these codes so scripts and agents can branch on stable
// values; the mapping from contract error to exit code lives in ExitCode.
const (
	ExitOK               = 0  // success (including idempotent replays of success)
	ExitError            = 1  // unclassified or client-internal failure
	ExitUsage            = 2  // invalid command-line arguments (client-side)
	ExitUnauthenticated  = 3  // 401 authentication_required / authentication_failed
	ExitPermissionDenied = 4  // 403 permission_denied / insecure_transport
	ExitNotFound         = 5  // 404 resource_not_found
	ExitConflict         = 6  // 409 revision_conflict / idempotency_payload_mismatch / 412 precondition_failed
	ExitGone             = 7  // 410 idempotency_key_expired
	ExitValidationFailed = 8  // 400 validation_failed / 413 payload_too_large / 415 unsupported_media_type
	ExitRateLimited      = 9  // 429 rate_limited
	ExitServerError      = 10 // 5xx internal_error / database_unavailable / invalid_response
	ExitNetworkError     = 11 // transport failure (no HTTP response)
	// ExitRefreshFailedAfterApply (P4-009 fix round H-2): the apply LANDED
	// (its result document is on stdout with the ULID key) but the post-apply
	// snapshot refresh failed. Distinct from every failure code so an agent
	// never misreads a landed apply as a failed one; the recovery is retrying
	// the refresh, never re-applying with a fresh key.
	ExitRefreshFailedAfterApply = 12
	// ExitOutcomeUncertain (P4-009 fix round H-3): a transport failure during
	// an apply send — the outcome is unknown (the apply may have landed). The
	// recovery is retrying with the SAME --idempotency-key (API-008 replay),
	// never a fresh key.
	ExitOutcomeUncertain = 13
)

// Client-local error codes for failures with no HTTP response. These are
// registered in docs/contract/error-codes-v1.json with scope "cli-local" and
// governed on the wire by docs/contract/schemas/cli-error-v1.schema.json
// (ADR-0039 round 1, MAJOR-6): they never appear in a server /v1 response.
const (
	// CodeLocalInvalidArgument is a client-side usage failure (bad flag,
	// bad grammar, missing required input). Maps to ExitUsage.
	CodeLocalInvalidArgument = "invalid_argument"
	// CodeLocalNetworkError is a transport failure: no HTTP response was
	// received. Maps to ExitNetworkError.
	CodeLocalNetworkError = "network_error"
	// CodeLocalInvalidResponse is a server response that violated the
	// contract (unparseable or contradictory envelope). Maps to
	// ExitServerError.
	CodeLocalInvalidResponse = "invalid_response"
	// CodeLocalInternalError is an unexpected client-side failure. Maps to
	// ExitError.
	CodeLocalInternalError = "cli_internal_error"
	// CodeLocalOutcomeUncertain (P4-009 fix round H-3) is a transport failure
	// during an apply send: no HTTP response was received, so the apply's
	// outcome is unknown (it may have landed). Maps to ExitOutcomeUncertain;
	// the message carries the ULID key and the same-key-retry guidance.
	CodeLocalOutcomeUncertain = "outcome_uncertain"
	// CodeLocalRefreshFailedAfterApply (P4-009 fix round H-2) is a post-apply
	// snapshot-refresh failure AFTER the apply landed (its result document is
	// already on stdout). Maps to ExitRefreshFailedAfterApply; the message
	// carries the ULID key and the retry-the-refresh guidance.
	CodeLocalRefreshFailedAfterApply = "refresh_failed_after_apply"
)

// Error is one classified client error. It covers both contract error
// envelopes (a parsed error-v1 response relayed from the server) and local
// failures (transport errors, malformed success responses, client-side
// validation).
type Error struct {
	// Status is the HTTP status code; 0 for local failures with no HTTP
	// response (transport errors, client-side validation).
	Status int
	// Code is the contract registry code (docs/contract/error-codes-v1.json)
	// for server responses, or a client-local code (CodeLocal*) for local
	// failures.
	Code string
	// Message is the client-facing message. For server relays it is the
	// server's fixed message; for local failures it is fixed text that never
	// echoes secrets, credentials, or translation value content.
	Message string
	// RequestID is the server-generated request correlation ULID; empty for
	// local failures.
	RequestID string
	// Retryable reports whether the failure is retryable.
	Retryable bool
	// RetryAfterSeconds is the server's Retry-After hint; 0 when absent.
	RetryAfterSeconds int
	// Details carries the structured error details (usually empty).
	Details []ErrorDetail
	// Replayed reports whether the response was an API-008 idempotent replay
	// of a recorded failure (Idempotency-Replayed: true).
	Replayed bool
	// err is the wrapped underlying cause for local failures.
	err error
}

func (e *Error) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.err)
	}
	if e.RequestID != "" {
		return fmt.Sprintf("%s: %s (request %s)", e.Code, e.Message, e.RequestID)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap returns the wrapped cause for local failures.
func (e *Error) Unwrap() error { return e.err }

// ExitCode maps the error onto its deterministic CLI exit code (CLT-004).
func (e *Error) ExitCode() int {
	// Round-3 MAJOR-2: invalid_response is a client-local contract violation
	// that ALWAYS maps to exit 10 (docs/contract/error-codes-v1.json), regardless
	// of the HTTP status carried for debugging context. Check the code BEFORE
	// the status switch so a status-carrying invalid_response (e.g. an SPA
	// catch-all 404, or a malformed 400/401/403/409/429) cannot exit by its HTTP
	// status (5/8/3/4/6/9) instead of the contracted 10.
	if e.Code == CodeLocalInvalidResponse {
		return ExitServerError
	}
	if e.Status == 0 {
		// Local failure (no HTTP response received). CodeLocalInvalidResponse is
		// handled by the code-first check above, so it never reaches this switch
		// (round-4 minor: removed the unreachable case).
		switch e.Code {
		case CodeLocalInvalidArgument:
			return ExitUsage
		case CodeLocalNetworkError:
			return ExitNetworkError
		case CodeLocalOutcomeUncertain:
			return ExitOutcomeUncertain
		case CodeLocalRefreshFailedAfterApply:
			return ExitRefreshFailedAfterApply
		default:
			// Client-internal and unclassified local failures.
			return ExitError
		}
	}
	switch e.Status {
	case http.StatusBadRequest,
		http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType:
		return ExitValidationFailed
	case http.StatusUnauthorized:
		return ExitUnauthenticated
	case http.StatusForbidden:
		return ExitPermissionDenied
	case http.StatusNotFound:
		return ExitNotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		return ExitConflict
	case http.StatusGone:
		return ExitGone
	case http.StatusTooManyRequests:
		return ExitRateLimited
	}
	if e.Status >= 500 {
		return ExitServerError
	}
	return ExitError
}

// NewLocalError builds a client-local error (no HTTP response received). The
// retryable hint is derived from the code so it always agrees with the
// registry in docs/contract/error-codes-v1.json (round-2 NEW-m3): a transport
// failure (network_error) is retryable; usage, contract-violation, and
// internal failures are not.
func NewLocalError(code, message string, err error) *Error {
	return &Error{Code: code, Message: message, Retryable: code == CodeLocalNetworkError, err: err}
}

// WithMessage returns a copy of the error with an augmented message, preserving
// the status, code, requestId, retryable hint, details, replayed marker, and the
// wrapped cause. Callers (e.g. the login command) use it to add command-specific
// context — such as "nothing was stored" — without losing the error's
// classification or its deterministic exit code (round-3 UX minor).
func (e *Error) WithMessage(message string) *Error {
	clone := *e
	clone.Message = message
	return &clone
}

// decodeErrorEnvelope parses an error-v1 response body. It fails closed: a
// body that does not match the closed envelope shape yields a generic
// invalid-response classification rather than partially trusted content.
//
// Round-1 (Quality minor 3): the embedded envelope status is cross-checked
// against the HTTP response status. A contradiction means the response
// violated the contract, so the result is a CodeLocalInvalidResponse failure
// carrying the HTTP status (the transport-level truth) rather than trusting
// either value blindly.
func decodeErrorEnvelope(httpStatus int, body []byte) *Error {
	var envelope ErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return &Error{
			Status:  httpStatus,
			Code:    CodeLocalInvalidResponse,
			Message: "the server returned an unparseable error response",
		}
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		return &Error{
			Status:  httpStatus,
			Code:    CodeLocalInvalidResponse,
			Message: "the server returned an unrecognized error envelope",
		}
	}
	if envelope.Error.Status != httpStatus {
		return &Error{
			Status:  httpStatus,
			Code:    CodeLocalInvalidResponse,
			Message: "the server error envelope status contradicts the HTTP response status",
		}
	}
	// Round-3 Coherence minor 1 / Perf minor: the positive path must be
	// schema-strict, not merely structural. The published error-v1 schema
	// requires non-empty code and message; an envelope missing them is not a
	// valid contract response and must fail closed rather than be trusted.
	if envelope.Error.Code == "" || envelope.Error.Message == "" {
		return &Error{
			Status:  httpStatus,
			Code:    CodeLocalInvalidResponse,
			Message: "the server error envelope is missing required fields (code, message)",
		}
	}
	return &Error{
		Status:            envelope.Error.Status,
		Code:              envelope.Error.Code,
		Message:           envelope.Error.Message,
		RequestID:         envelope.Error.RequestID,
		Retryable:         envelope.Error.Retryable,
		RetryAfterSeconds: envelope.Error.RetryAfterSeconds,
		Details:           envelope.Error.Details,
	}
}

// ClassifyMutationResponse classifies one mutation HTTP response into the
// API-008 four-case rendering model (ADR-0036 section 5, OpenAPI root
// x-api008-replay-contract):
//
//   - Case 1, pre-record rejection: an error-v1 envelope with NO
//     Idempotency-Replayed header → *Error (Replayed=false).
//   - Case 2, first-execution success: 2xx mutation-result-v1 with
//     Idempotency-Replayed: false → *MutationResultEnvelope, nil error.
//   - Case 3, first-execution recorded failure: error-v1 at the recorded
//     status with Idempotency-Replayed: false → *Error (Replayed=false).
//   - Case 4, replay: idempotent-replay-v1 at the original status with
//     Idempotency-Replayed: true → *IdempotentReplayEnvelope when the
//     original status is < 400, or *Error (Replayed=true) when the original
//     status is >= 400 (the failure block carries the mapped code).
//
// The returned replayed flag reports the Idempotency-Replayed header value so
// callers can distinguish first execution from replay on the success path.
func ClassifyMutationResponse(resp *http.Response, body []byte) (result any, replayed bool, err error) {
	replayedHeader := resp.Header.Get("Idempotency-Replayed")
	replayed = replayedHeader == "true"

	// Replay case: the idempotent-replay-v1 envelope at the original status.
	if replayed {
		var envelope IdempotentReplayEnvelope
		if parseErr := json.Unmarshal(body, &envelope); parseErr != nil {
			return nil, true, &Error{
				Status:  resp.StatusCode,
				Code:    CodeLocalInvalidResponse,
				Message: "the server returned an unparseable replay envelope",
			}
		}
		if envelope.SchemaVersion != 1 || envelope.Kind != "idempotent-replay" {
			return nil, true, &Error{
				Status:  resp.StatusCode,
				Code:    CodeLocalInvalidResponse,
				Message: "the server returned an unrecognized replay envelope",
			}
		}
		if envelope.OriginalStatus >= 400 {
			// Recorded-failure replay: surface the bounded failure metadata as
			// a classified error so exit-code mapping stays uniform.
			code := CodeInternalError
			message := "the original operation failed"
			retryable := false
			retryAfter := 0
			if envelope.Failure != nil {
				code = envelope.Failure.Code
				retryable = envelope.Failure.Retryable
				retryAfter = envelope.Failure.RetryAfterSeconds
			}
			return nil, true, &Error{
				Status:            envelope.OriginalStatus,
				Code:              code,
				Message:           message,
				Retryable:         retryable,
				RetryAfterSeconds: retryAfter,
				Replayed:          true,
			}
		}
		return &envelope, true, nil
	}

	// First-execution cases. A success status carries the mutation-result-v1
	// envelope; a failure status carries the error-v1 envelope (case 3, a
	// recorded failure) or a pre-record rejection (case 1) — the client does
	// not need to distinguish those two for exit-code purposes; both surface
	// as *Error with Replayed=false.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var envelope MutationResultEnvelope
		if parseErr := json.Unmarshal(body, &envelope); parseErr != nil {
			return nil, false, &Error{
				Status:  resp.StatusCode,
				Code:    CodeLocalInvalidResponse,
				Message: "the server returned an unparseable mutation-result envelope",
			}
		}
		if envelope.SchemaVersion != 1 || envelope.Kind != "mutation-result" {
			return nil, false, &Error{
				Status:  resp.StatusCode,
				Code:    CodeLocalInvalidResponse,
				Message: "the server returned an unrecognized mutation-result envelope",
			}
		}
		return &envelope, false, nil
	}
	return nil, false, decodeErrorEnvelope(resp.StatusCode, body)
}

// IsConflict reports whether the error is a 409 conflict (revision_conflict
// or idempotency_payload_mismatch), the case an agent resolves by fetching
// the latest value and retrying with a fresh idempotency key.
func IsConflict(err error) bool {
	var clientErr *Error
	if errors.As(err, &clientErr) {
		return clientErr.Status == http.StatusConflict
	}
	return false
}

// IsExpired reports whether the error is a 410 idempotency_key_expired: the
// key must never be re-executed; a fresh ULID is required.
func IsExpired(err error) bool {
	var clientErr *Error
	if errors.As(err, &clientErr) {
		return clientErr.Status == http.StatusGone
	}
	return false
}

// IsReplayed reports whether the error surfaced from an API-008 idempotent
// replay of a recorded failure.
func IsReplayed(err error) bool {
	var clientErr *Error
	if errors.As(err, &clientErr) {
		return clientErr.Replayed
	}
	return false
}
