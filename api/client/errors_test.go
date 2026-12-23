package client

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestErrorExitCodeMapping(t *testing.T) {
	cases := []struct {
		name string
		err  *Error
		want int
	}{
		{name: "local network", err: NewLocalError(CodeLocalNetworkError, "down", nil), want: ExitNetworkError},
		{name: "local invalid argument", err: NewLocalError(CodeLocalInvalidArgument, "bad", nil), want: ExitUsage},
		{name: "local invalid response", err: NewLocalError(CodeLocalInvalidResponse, "bad envelope", nil), want: ExitServerError},
		{name: "local internal (exit 1 reachable)", err: NewLocalError(CodeLocalInternalError, "bug", nil), want: ExitError},
		{name: "400", err: &Error{Status: 400, Code: CodeValidationFailed}, want: ExitValidationFailed},
		{name: "401", err: &Error{Status: 401, Code: CodeAuthenticationRequired}, want: ExitUnauthenticated},
		{name: "403", err: &Error{Status: 403, Code: CodePermissionDenied}, want: ExitPermissionDenied},
		{name: "404", err: &Error{Status: 404, Code: CodeResourceNotFound}, want: ExitNotFound},
		{name: "409", err: &Error{Status: 409, Code: CodeRevisionConflict}, want: ExitConflict},
		{name: "409 payload mismatch", err: &Error{Status: 409, Code: CodeIdempotencyPayloadMismatch}, want: ExitConflict},
		{name: "410", err: &Error{Status: 410, Code: CodeIdempotencyKeyExpired}, want: ExitGone},
		{name: "412 precondition failed", err: &Error{Status: 412, Code: "precondition_failed"}, want: ExitConflict},
		{name: "413 payload too large", err: &Error{Status: 413, Code: CodePayloadTooLarge}, want: ExitValidationFailed},
		{name: "413 value too large", err: &Error{Status: 413, Code: CodeValueTooLarge}, want: ExitValidationFailed},
		{name: "415 unsupported media type", err: &Error{Status: 415, Code: "unsupported_media_type"}, want: ExitValidationFailed},
		{name: "429", err: &Error{Status: 429, Code: CodeRateLimited}, want: ExitRateLimited},
		{name: "500", err: &Error{Status: 500, Code: CodeInternalError}, want: ExitServerError},
		{name: "503", err: &Error{Status: 503, Code: CodeDatabaseUnavailable}, want: ExitServerError},
		{name: "unclassified 418", err: &Error{Status: 418, Code: "teapot"}, want: ExitError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.ExitCode(); got != tc.want {
				t.Fatalf("ExitCode() = %d, want %d", got, tc.want)
			}
		})
	}
}

// Round-3 MAJOR-2: invalid_response is a client-local contract violation that
// ALWAYS maps to exit 10 (docs/contract/error-codes-v1.json), regardless of the
// HTTP status carried for debugging context. Previously ExitCode() switched on
// status BEFORE code, so a status-carrying invalid_response exited by its HTTP
// status (SPA-404→5, malformed 400→8, 401→3, 403→4, 409→6, 429→9) instead of
// the contracted 10. This pins invalid_response→10 for every status.
func TestInvalidResponseAlwaysExitsServerError(t *testing.T) {
	for _, status := range []int{0, 200, 400, 401, 403, 404, 409, 412, 413, 415, 429, 500, 503} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			err := &Error{Status: status, Code: CodeLocalInvalidResponse, Message: "bad envelope"}
			if got := err.ExitCode(); got != ExitServerError {
				t.Errorf("invalid_response(status=%d) ExitCode() = %d, want %d", status, got, ExitServerError)
			}
		})
	}
	// And via decodeErrorEnvelope, which preserves the HTTP status on
	// unparseable/contradictory bodies — the exact path that mis-exited before.
	for _, status := range []int{400, 401, 403, 404, 409, 429, 500} {
		t.Run(fmt.Sprintf("decode_status_%d", status), func(t *testing.T) {
			err := decodeErrorEnvelope(status, []byte(`not json`))
			if err.Code != CodeLocalInvalidResponse {
				t.Fatalf("decodeErrorEnvelope(%d) code = %q, want invalid_response", status, err.Code)
			}
			if got := err.ExitCode(); got != ExitServerError {
				t.Errorf("decodeErrorEnvelope(%d) ExitCode() = %d, want %d", status, got, ExitServerError)
			}
		})
	}
}

// Round-3 QUALITY minor 3: pin the round-2 NEW-m3 retryable derivation —
// NewLocalError must set Retryable to agree with docs/contract/error-codes-v1.json
// (network_error→true; invalid_argument/invalid_response/cli_internal_error→false).
func TestNewLocalErrorRetryableMatchesRegistry(t *testing.T) {
	cases := []struct {
		code      string
		retryable bool
	}{
		{CodeLocalNetworkError, true},
		{CodeLocalInvalidArgument, false},
		{CodeLocalInvalidResponse, false},
		{CodeLocalInternalError, false},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			err := NewLocalError(tc.code, "m", nil)
			if err.Retryable != tc.retryable {
				t.Errorf("NewLocalError(%q).Retryable = %t, want %t (registry agreement)", tc.code, err.Retryable, tc.retryable)
			}
		})
	}
}

func TestDecodeErrorEnvelopeValid(t *testing.T) {
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"the requested resource was not found","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	err := decodeErrorEnvelope(404, body)
	if err.Status != 404 {
		t.Errorf("Status = %d, want 404", err.Status)
	}
	if err.Code != CodeResourceNotFound {
		t.Errorf("Code = %q, want %q", err.Code, CodeResourceNotFound)
	}
	if err.RequestID != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("RequestID = %q", err.RequestID)
	}
	if err.Retryable {
		t.Error("Retryable = true, want false")
	}
}

func TestDecodeErrorEnvelopeWithRetryAfter(t *testing.T) {
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":503,"code":"database_unavailable","message":"the database is temporarily unavailable; retry shortly","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":true,"retryAfterSeconds":5,"details":[]}}`)
	err := decodeErrorEnvelope(503, body)
	if !err.Retryable {
		t.Error("Retryable = false, want true")
	}
	if err.RetryAfterSeconds != 5 {
		t.Errorf("RetryAfterSeconds = %d, want 5", err.RetryAfterSeconds)
	}
	if got := err.ExitCode(); got != ExitServerError {
		t.Errorf("ExitCode() = %d, want %d", got, ExitServerError)
	}
}

func TestDecodeErrorEnvelopeMalformedFailsClosed(t *testing.T) {
	for _, body := range []string{
		`not json`,
		`{"schemaVersion":2,"kind":"error","error":{}}`,
		`{"schemaVersion":1,"kind":"other","error":{}}`,
		`{"unexpected":"shape"}`,
	} {
		err := decodeErrorEnvelope(500, []byte(body))
		if err.Code != CodeLocalInvalidResponse {
			t.Errorf("body %q: Code = %q, want %q", body, err.Code, CodeLocalInvalidResponse)
		}
	}
}

// Round-1 (Quality minor 3): the embedded envelope status is cross-checked
// against the HTTP response status; a contradiction fails closed.
func TestDecodeErrorEnvelopeStatusContradictionFailsClosed(t *testing.T) {
	// The envelope claims 404 but the HTTP status is 500.
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"x","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	err := decodeErrorEnvelope(500, body)
	if err.Code != CodeLocalInvalidResponse {
		t.Errorf("contradictory status: Code = %q, want %q", err.Code, CodeLocalInvalidResponse)
	}
	if err.Status != 500 {
		t.Errorf("contradictory status: Status = %d, want the HTTP status 500", err.Status)
	}
	// Agreement parses normally.
	err = decodeErrorEnvelope(404, body)
	if err.Code != CodeResourceNotFound {
		t.Errorf("agreeing status: Code = %q, want %q", err.Code, CodeResourceNotFound)
	}
}

func TestClassifyMutationResponseFirstSuccess(t *testing.T) {
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Idempotency-Replayed": []string{"false"}},
	}
	body := []byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"putTranslationValue","result":{"resourceType":"translation-value","resourceId":"app/env/ns/key/en","state":"written"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}`)
	result, replayed, err := ClassifyMutationResponse(resp, body)
	if err != nil {
		t.Fatalf("ClassifyMutationResponse: %v", err)
	}
	if replayed {
		t.Error("replayed = true, want false")
	}
	envelope, ok := result.(*MutationResultEnvelope)
	if !ok {
		t.Fatalf("result type = %T, want *MutationResultEnvelope", result)
	}
	if envelope.Operation != OperationPutValue {
		t.Errorf("Operation = %q, want %q", envelope.Operation, OperationPutValue)
	}
	if envelope.Idempotency.Replayed {
		t.Error("Idempotency.Replayed = true, want false")
	}
}

func TestClassifyMutationResponsePreRecordRejection(t *testing.T) {
	// Case 1: error envelope with NO Idempotency-Replayed header.
	resp := &http.Response{StatusCode: 400, Header: http.Header{}}
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":400,"code":"invalid_idempotency_key","message":"Idempotency-Key is required and must be a canonical uppercase ULID","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	_, replayed, err := ClassifyMutationResponse(resp, body)
	if replayed {
		t.Error("replayed = true, want false")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeInvalidIdempotencyKey {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeInvalidIdempotencyKey)
	}
	if clientErr.Replayed {
		t.Error("Replayed = true, want false")
	}
	if got := clientErr.ExitCode(); got != ExitValidationFailed {
		t.Errorf("ExitCode() = %d, want %d", got, ExitValidationFailed)
	}
}

func TestClassifyMutationResponseRecordedFailureFirstExecution(t *testing.T) {
	// Case 3: error envelope at the recorded status with
	// Idempotency-Replayed: false.
	resp := &http.Response{
		StatusCode: 409,
		Header:     http.Header{"Idempotency-Replayed": []string{"false"}},
	}
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"revision_conflict","message":"the value was modified by another writer; fetch the latest value and retry with a fresh idempotency key","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	_, replayed, err := ClassifyMutationResponse(resp, body)
	if replayed {
		t.Error("replayed = true, want false")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeRevisionConflict {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeRevisionConflict)
	}
	if !IsConflict(err) {
		t.Error("IsConflict = false, want true")
	}
}

func TestClassifyMutationResponseReplaySuccess(t *testing.T) {
	// Case 4a: idempotent-replay envelope with originalStatus < 400.
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Idempotency-Replayed": []string{"true"}},
	}
	body := []byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"putTranslationKey","originalStatus":200,"summary":{"resourceType":"translation-key","resourceId":"app/env/ns/key","state":"present"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}`)
	result, replayed, err := ClassifyMutationResponse(resp, body)
	if err != nil {
		t.Fatalf("ClassifyMutationResponse: %v", err)
	}
	if !replayed {
		t.Error("replayed = false, want true")
	}
	envelope, ok := result.(*IdempotentReplayEnvelope)
	if !ok {
		t.Fatalf("result type = %T, want *IdempotentReplayEnvelope", result)
	}
	if envelope.OriginalStatus != 200 {
		t.Errorf("OriginalStatus = %d, want 200", envelope.OriginalStatus)
	}
}

func TestClassifyMutationResponseReplayRecordedFailure(t *testing.T) {
	// Case 4b: idempotent-replay envelope with originalStatus >= 400 and a
	// failure block.
	resp := &http.Response{
		StatusCode: 404,
		Header:     http.Header{"Idempotency-Replayed": []string{"true"}},
	}
	body := []byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"deleteTranslationKey","originalStatus":404,"summary":{"resourceType":"translation-key","state":"translation_key_not_found"},"failure":{"code":"resource_not_found","retryable":false},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00.000Z","expiresAt":"2027-01-01T00:00:00.000Z"},"resultExpired":false}`)
	_, replayed, err := ClassifyMutationResponse(resp, body)
	if !replayed {
		t.Error("replayed = false, want true")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Status != 404 {
		t.Errorf("Status = %d, want 404", clientErr.Status)
	}
	if clientErr.Code != CodeResourceNotFound {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeResourceNotFound)
	}
	if !clientErr.Replayed {
		t.Error("Replayed = false, want true")
	}
	if !IsReplayed(err) {
		t.Error("IsReplayed = false, want true")
	}
	if got := clientErr.ExitCode(); got != ExitNotFound {
		t.Errorf("ExitCode() = %d, want %d", got, ExitNotFound)
	}
}

func TestClassifyMutationResponsePayloadMismatch409(t *testing.T) {
	// A fresh payload-mismatch rejection is a pre-record rejection (no
	// Idempotency-Replayed header) with 409.
	resp := &http.Response{StatusCode: 409, Header: http.Header{}}
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"idempotency_payload_mismatch","message":"the idempotency key was already used with a different payload","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	_, replayed, err := ClassifyMutationResponse(resp, body)
	if replayed {
		t.Error("replayed = true, want false")
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeIdempotencyPayloadMismatch {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeIdempotencyPayloadMismatch)
	}
	if got := clientErr.ExitCode(); got != ExitConflict {
		t.Errorf("ExitCode() = %d, want %d", got, ExitConflict)
	}
}

func TestClassifyMutationResponseExpired410(t *testing.T) {
	resp := &http.Response{StatusCode: 410, Header: http.Header{}}
	body := []byte(`{"schemaVersion":1,"kind":"error","error":{"status":410,"code":"idempotency_key_expired","message":"the idempotency key has expired","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAV","retryable":false,"details":[]}}`)
	_, _, err := ClassifyMutationResponse(resp, body)
	if !IsExpired(err) {
		t.Fatalf("IsExpired(%v) = false, want true", err)
	}
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if got := clientErr.ExitCode(); got != ExitGone {
		t.Errorf("ExitCode() = %d, want %d", got, ExitGone)
	}
}

func TestClassifyMutationResponseMalformedEnvelopes(t *testing.T) {
	// A 2xx with a non-mutation-result body fails closed.
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Idempotency-Replayed": []string{"false"}},
	}
	_, _, err := ClassifyMutationResponse(resp, []byte(`{"kind":"other"}`))
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidResponse {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeLocalInvalidResponse)
	}

	// A replay header with a non-replay body fails closed.
	resp.Header.Set("Idempotency-Replayed", "true")
	_, _, err = ClassifyMutationResponse(resp, []byte(`{"kind":"other"}`))
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidResponse {
		t.Errorf("Code = %q, want %q", clientErr.Code, CodeLocalInvalidResponse)
	}
}

func TestErrorMessageNeverEmpty(t *testing.T) {
	err := &Error{Code: CodeInternalError, Message: "the request could not be completed", RequestID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"}
	text := err.Error()
	if text == "" {
		t.Fatal("Error() = empty string")
	}
}
