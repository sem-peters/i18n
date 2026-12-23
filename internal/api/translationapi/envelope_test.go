package translationapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/translations"
)

// TestStaticMessage pins the fixed client-facing message table: every
// registered code has a non-empty fixed message, an unknown code fails closed
// to the internal-error message, and no message echoes raw error text.
func TestStaticMessage(t *testing.T) {
	codes := []string{
		CodeValidationFailed, CodeResourceNotFound, CodePermissionDenied,
		CodeRevisionConflict, CodeValueTooLarge, CodeDatabaseUnavailable,
		CodeInvalidJSON, CodeInvalidIdempotencyKey, CodeIdempotencyPayloadMismatch,
		CodeIdempotencyKeyExpired, CodeIdempotencyWaitTimeout,
		CodeIdempotencyRecoveryRequired, CodeIdempotencyClockSkew,
		CodeInvalidIdempotencySubject, CodeInvalidIdempotencyScope, CodeInvalidIdempotencyPayload,
	}
	for _, code := range codes {
		message := staticMessage(code)
		if message == "" {
			t.Errorf("staticMessage(%q) is empty", code)
		}
		if message == messageInternalError {
			t.Errorf("staticMessage(%q) fell through to the internal-error message", code)
		}
	}
	// The three invalid-idempotency-scope codes deliberately share one
	// client-facing message (the same condition); distinct conditions keep
	// distinct messages.
	if staticMessage(CodeInvalidIdempotencySubject) != staticMessage(CodeInvalidIdempotencyScope) {
		t.Errorf("the invalid-idempotency-scope codes must share one message")
	}
	if staticMessage(CodeValidationFailed) == staticMessage(CodeResourceNotFound) {
		t.Errorf("distinct conditions must keep distinct messages")
	}
	if got := staticMessage("some_unregistered_code"); got != messageInternalError {
		t.Errorf("staticMessage(unknown) = %q, want the internal-error message", got)
	}
}

// TestMapServiceCode pins the service-namespace → contract-registry mapping
// table (the anti-enumeration generic codes) and the fail-closed default.
func TestMapServiceCode(t *testing.T) {
	cases := []struct {
		code       string
		wantStatus int
		wantCode   string
	}{
		{translations.CodePermissionDenied, http.StatusForbidden, CodePermissionDenied},
		{translations.CodeApplicationNotFound, http.StatusNotFound, CodeResourceNotFound},
		{translations.CodeEnvironmentNotFound, http.StatusNotFound, CodeResourceNotFound},
		{translations.CodeNamespaceNotFound, http.StatusNotFound, CodeResourceNotFound},
		{translations.CodeLanguageNotFound, http.StatusNotFound, CodeResourceNotFound},
		{translations.CodeTranslationKeyNotFound, http.StatusNotFound, CodeResourceNotFound},
		{translations.CodeInvalidArgument, http.StatusBadRequest, CodeValidationFailed},
		{translations.CodeInvalidTranslationKey, http.StatusBadRequest, CodeValidationFailed},
		{translations.CodeInvalidTranslationValue, http.StatusBadRequest, CodeValidationFailed},
		{translations.CodeTranslationValueTooLarge, http.StatusRequestEntityTooLarge, CodeValueTooLarge},
		{translations.CodeValueVersionConflict, http.StatusConflict, CodeRevisionConflict},
		// P4-004 fix round ruling m6: the copy-plan in-snapshot predecessor
		// re-verification failure maps onto the registered 409
		// revision_conflict with its copy-specific fixed message.
		{translations.CodeCopyPredecessorChanged, http.StatusConflict, CodeRevisionConflict},
		{translations.CodeInternalError, http.StatusInternalServerError, CodeInternalError},
		// Idempotency contract codes pass through with their registered status.
		{CodeInvalidIdempotencyKey, http.StatusBadRequest, CodeInvalidIdempotencyKey},
		{CodeIdempotencyClockSkew, http.StatusBadRequest, CodeIdempotencyClockSkew},
		{CodeIdempotencyPayloadMismatch, http.StatusConflict, CodeIdempotencyPayloadMismatch},
		{CodeIdempotencyKeyExpired, http.StatusGone, CodeIdempotencyKeyExpired},
		{CodeIdempotencyWaitTimeout, http.StatusServiceUnavailable, CodeIdempotencyWaitTimeout},
		{CodeIdempotencyRecoveryRequired, http.StatusServiceUnavailable, CodeIdempotencyRecoveryRequired},
		// Unknown service codes fail closed to the generic 500.
		{"some_future_service_code", http.StatusInternalServerError, CodeInternalError},
	}
	for _, tc := range cases {
		got := mapServiceCode(tc.code)
		if got.Status != tc.wantStatus || got.Code != tc.wantCode {
			t.Errorf("mapServiceCode(%q) = %d/%q, want %d/%q",
				tc.code, got.Status, got.Code, tc.wantStatus, tc.wantCode)
		}
		if got.Message == "" {
			t.Errorf("mapServiceCode(%q) produced an empty message", tc.code)
		}
	}
	// The wait-timeout pass-through is the one retryable mapped code.
	if !mapServiceCode(CodeIdempotencyWaitTimeout).Retryable {
		t.Errorf("mapServiceCode(%q) is not retryable", CodeIdempotencyWaitTimeout)
	}
	if mapServiceCode(CodeIdempotencyPayloadMismatch).Retryable {
		t.Errorf("mapServiceCode(%q) must not be retryable", CodeIdempotencyPayloadMismatch)
	}
}

// TestMapRecordedCode pins the recorded-outcome code mapping: the replay
// envelope's failure.code carries the registry code while the recorded summary
// keeps the service code byte-identical.
func TestMapRecordedCode(t *testing.T) {
	if got := mapRecordedCode(translations.CodeValueVersionConflict); got != CodeRevisionConflict {
		t.Errorf("mapRecordedCode(value_version_conflict) = %q, want %q", got, CodeRevisionConflict)
	}
	if got := mapRecordedCode(translations.CodeTranslationKeyNotFound); got != CodeResourceNotFound {
		t.Errorf("mapRecordedCode(translation_key_not_found) = %q, want %q", got, CodeResourceNotFound)
	}
	if got := mapRecordedCode("some_future_service_code"); got != CodeInternalError {
		t.Errorf("mapRecordedCode(unknown) = %q, want the fail-closed %q", got, CodeInternalError)
	}
}

// TestMapError pins the inspection order of the error mapper, which is
// load-bearing for the wire contract.
func TestMapError(t *testing.T) {
	t.Run("value-too-large sentinel wins first", func(t *testing.T) {
		// The service's pre-execution validation collapses the sentinel into
		// invalid_translation_value; the wrapped cause is the only place the
		// 413 distinction survives, so it must be checked before the service
		// code mapping.
		err := &translations.Error{
			Status: http.StatusBadRequest,
			Code:   translations.CodeInvalidTranslationValue,
			Err:    fmt.Errorf("value: %w", domain.ErrTranslationValueTooLarge),
		}
		got := mapError(err, 0)
		if got.Status != http.StatusRequestEntityTooLarge || got.Code != CodeValueTooLarge {
			t.Errorf("mapError(wrapped too-large) = %d/%q, want 413/%q", got.Status, got.Code, CodeValueTooLarge)
		}
	})

	t.Run("bare value-too-large sentinel", func(t *testing.T) {
		got := mapError(fmt.Errorf("store: %w", domain.ErrTranslationValueTooLarge), 0)
		if got.Status != http.StatusRequestEntityTooLarge || got.Code != CodeValueTooLarge {
			t.Errorf("mapError(sentinel) = %d/%q, want 413/%q", got.Status, got.Code, CodeValueTooLarge)
		}
	})

	t.Run("idempotency error carries status code and retry-after", func(t *testing.T) {
		err := &idempotency.Error{
			Status:            http.StatusServiceUnavailable,
			Code:              CodeIdempotencyWaitTimeout,
			RetryAfterSeconds: 7,
			Err:               errors.New("wait timeout"),
		}
		got := mapError(err, 0)
		if got.Status != http.StatusServiceUnavailable || got.Code != CodeIdempotencyWaitTimeout {
			t.Errorf("mapError(idempotency wait) = %d/%q", got.Status, got.Code)
		}
		if !got.Retryable || got.RetryAfterSeconds != 7 {
			t.Errorf("mapError(idempotency wait) retryable/retryAfter = %v/%d, want true/7",
				got.Retryable, got.RetryAfterSeconds)
		}
	})

	t.Run("idempotency error wrapped in a service error still maps by idempotency code", func(t *testing.T) {
		// The service wraps primitive rejections inside a *translations.Error
		// that preserves status/code but not Retry-After; the mapper must read
		// the idempotency error first.
		err := &translations.Error{
			Status: http.StatusConflict,
			Code:   CodeIdempotencyPayloadMismatch,
			Err: &idempotency.Error{
				Status: http.StatusConflict,
				Code:   CodeIdempotencyPayloadMismatch,
				Err:    errors.New("payload mismatch"),
			},
		}
		got := mapError(err, 0)
		if got.Status != http.StatusConflict || got.Code != CodeIdempotencyPayloadMismatch {
			t.Errorf("mapError(wrapped idempotency) = %d/%q, want 409/%q",
				got.Status, got.Code, CodeIdempotencyPayloadMismatch)
		}
	})

	t.Run("service error maps through the registry table", func(t *testing.T) {
		err := &translations.Error{
			Status: http.StatusConflict,
			Code:   translations.CodeValueVersionConflict,
			Err:    errors.New("conflict"),
		}
		got := mapError(err, 0)
		if got.Status != http.StatusConflict || got.Code != CodeRevisionConflict {
			t.Errorf("mapError(service conflict) = %d/%q, want 409/%q", got.Status, got.Code, CodeRevisionConflict)
		}
	})

	t.Run("service-wrapped storage sentinel maps to 503 (F4 regression pin)", func(t *testing.T) {
		// P2-009 round-1 F4: the service wraps every handler error in a
		// *translations.Error; the storage sentinel survives only in the
		// wrapped chain. The mapper must check the sentinels BEFORE the
		// service-code branch or this surfaces as 500 internal_error.
		err := &translations.Error{
			Status: http.StatusInternalServerError,
			Code:   translations.CodeInternalError,
			Err:    fmt.Errorf("put translation value: %w", fmt.Errorf("store: %w", domain.ErrStorageUnavailable)),
		}
		got := mapError(err, 0)
		if got.Status != http.StatusServiceUnavailable || got.Code != CodeDatabaseUnavailable {
			t.Errorf("mapError(service-wrapped storage) = %d/%q, want 503/%q (F4)",
				got.Status, got.Code, CodeDatabaseUnavailable)
		}
		if !got.Retryable || got.RetryAfterSeconds != databaseUnavailableRetryAfterSeconds {
			t.Errorf("mapError(service-wrapped storage) retryable/retryAfter = %v/%d, want true/%d",
				got.Retryable, got.RetryAfterSeconds, databaseUnavailableRetryAfterSeconds)
		}
	})

	t.Run("idempotency error wins over a joined storage cause", func(t *testing.T) {
		// A primitive rejection that joins a storage cause (recovery_required)
		// is more specific than the generic 503 and must keep its own code.
		err := &idempotency.Error{
			Status: http.StatusServiceUnavailable,
			Code:   CodeIdempotencyRecoveryRequired,
			Err:    errors.Join(errors.New("recovery required"), fmt.Errorf("store: %w", domain.ErrStorageUnavailable)),
		}
		got := mapError(err, 0)
		if got.Status != http.StatusServiceUnavailable || got.Code != CodeIdempotencyRecoveryRequired {
			t.Errorf("mapError(joined recovery) = %d/%q, want 503/%q", got.Status, got.Code, CodeIdempotencyRecoveryRequired)
		}
	})

	t.Run("storage unavailable sentinels map to retryable 503", func(t *testing.T) {
		for name, err := range map[string]error{
			"domain":       fmt.Errorf("store: %w", domain.ErrStorageUnavailable),
			"idempotency":  fmt.Errorf("store: %w", idempotency.ErrStorageUnavailable),
			"wrapped-both": fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", domain.ErrStorageUnavailable)),
		} {
			got := mapError(err, 0)
			if got.Status != http.StatusServiceUnavailable || got.Code != CodeDatabaseUnavailable {
				t.Errorf("%s: mapError = %d/%q, want 503/%q", name, got.Status, got.Code, CodeDatabaseUnavailable)
			}
			if !got.Retryable || got.RetryAfterSeconds != databaseUnavailableRetryAfterSeconds {
				t.Errorf("%s: retryable/retryAfter = %v/%d, want true/%d",
					name, got.Retryable, got.RetryAfterSeconds, databaseUnavailableRetryAfterSeconds)
			}
		}
	})

	t.Run("unknown error fails closed to 500", func(t *testing.T) {
		got := mapError(errors.New("driver: relation \"secrets\" does not exist"), 0)
		if got.Status != http.StatusInternalServerError || got.Code != CodeInternalError {
			t.Errorf("mapError(unknown) = %d/%q, want 500/%q", got.Status, got.Code, CodeInternalError)
		}
		if strings.Contains(got.Message, "secrets") {
			t.Errorf("mapError(unknown) message %q leaks raw error text", got.Message)
		}
	})

	// P3-008 round-1 TESTS: a handler timeout (context.DeadlineExceeded)
	// maps to a retryable 503 overloaded with the CONFIGURED Retry-After,
	// not a 500 internal_error.
	t.Run("context deadline exceeded maps to 503 overloaded with configured retry-after", func(t *testing.T) {
		got := mapError(context.DeadlineExceeded, 42)
		if got.Status != http.StatusServiceUnavailable || got.Code != CodeOverloaded {
			t.Errorf("mapError(DeadlineExceeded) = %d/%q, want 503/%q", got.Status, got.Code, CodeOverloaded)
		}
		if !got.Retryable || got.RetryAfterSeconds != 42 {
			t.Errorf("mapError(DeadlineExceeded) retryable/retryAfter = %v/%d, want true/42",
				got.Retryable, got.RetryAfterSeconds)
		}
	})

	t.Run("wrapped context deadline exceeded maps to 503 overloaded", func(t *testing.T) {
		err := &translations.Error{
			Status: http.StatusInternalServerError,
			Code:   translations.CodeInternalError,
			Err:    fmt.Errorf("export: %w", context.DeadlineExceeded),
		}
		got := mapError(err, 17)
		if got.Status != http.StatusServiceUnavailable || got.Code != CodeOverloaded {
			t.Errorf("mapError(wrapped DeadlineExceeded) = %d/%q, want 503/%q", got.Status, got.Code, CodeOverloaded)
		}
		if !got.Retryable || got.RetryAfterSeconds != 17 {
			t.Errorf("mapError(wrapped DeadlineExceeded) retryable/retryAfter = %v/%d, want true/17",
				got.Retryable, got.RetryAfterSeconds)
		}
	})

	// P3-008 round-1 UX D3: snapshot-storage saturation honors the SAME
	// configured retryAfterSeconds as every other 503 overloaded path
	// (previously hardcoded databaseUnavailableRetryAfterSeconds=5).
	t.Run("snapshot storage saturation uses configured retry-after", func(t *testing.T) {
		for name, err := range map[string]error{
			"storage-exceeded": fmt.Errorf("materialize: %w", snapshotfile.ErrStorageExceeded),
			"too-many-open":    fmt.Errorf("materialize: %w", snapshotfile.ErrTooManyOpenFiles),
			"service-wrapped":  &translations.Error{Status: 503, Code: translations.CodeInternalError, Err: fmt.Errorf("materialize: %w", snapshotfile.ErrStorageExceeded)},
		} {
			got := mapError(err, 29)
			if got.Status != http.StatusServiceUnavailable || got.Code != CodeOverloaded {
				t.Errorf("%s: mapError = %d/%q, want 503/%q", name, got.Status, got.Code, CodeOverloaded)
			}
			if !got.Retryable || got.RetryAfterSeconds != 29 {
				t.Errorf("%s: retryable/retryAfter = %v/%d, want true/29 (configured, not hardcoded 5)",
					name, got.Retryable, got.RetryAfterSeconds)
			}
		}
	})

	t.Run("snapshot file too large maps to 413 without retry-after", func(t *testing.T) {
		got := mapError(fmt.Errorf("materialize: %w", snapshotfile.ErrFileTooLarge), 29)
		if got.Status != http.StatusRequestEntityTooLarge || got.Code != CodePayloadTooLarge {
			t.Errorf("mapError(ErrFileTooLarge) = %d/%q, want 413/%q", got.Status, got.Code, CodePayloadTooLarge)
		}
		if got.RetryAfterSeconds != 0 {
			t.Errorf("mapError(ErrFileTooLarge) retryAfter = %d, want 0 (413 is not retryable)", got.RetryAfterSeconds)
		}
	})
}

// TestErrorWriterWrite pins the error-v1 envelope shape on the wire:
// schemaVersion 1, kind "error", the fixed message, a 26-char requestId, an
// empty (non-null) details array, the error media type, no-store, nosniff, and
// Retry-After only when a hint is given.
func TestErrorWriterWrite(t *testing.T) {
	fixedID := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	writer := newErrorWriter()
	writer.newRequestID = func() (string, error) { return fixedID, nil }

	recorder := httptest.NewRecorder()
	writer.write(recorder, http.StatusConflict, CodeRevisionConflict, messageRevisionConflict, false, 0)

	if recorder.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != errorMediaType {
		t.Errorf("Content-Type = %q, want %q", got, errorMediaType)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want absent without a hint", got)
	}

	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (body %s)", err, recorder.Body.String())
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		t.Errorf("schemaVersion/kind = %d/%q, want 1/error", envelope.SchemaVersion, envelope.Kind)
	}
	if envelope.Error.Status != http.StatusConflict || envelope.Error.Code != CodeRevisionConflict {
		t.Errorf("error status/code = %d/%q", envelope.Error.Status, envelope.Error.Code)
	}
	if envelope.Error.Message != messageRevisionConflict {
		t.Errorf("error message = %q", envelope.Error.Message)
	}
	if envelope.Error.RequestID != fixedID {
		t.Errorf("requestId = %q, want the injected %q", envelope.Error.RequestID, fixedID)
	}
	if envelope.Error.Retryable {
		t.Errorf("retryable = true, want false")
	}
	if envelope.Error.Details == nil || len(envelope.Error.Details) != 0 {
		t.Errorf("details = %v, want a non-nil empty array", envelope.Error.Details)
	}
	// The details field must serialize as [] (not null) on the wire.
	if !strings.Contains(recorder.Body.String(), `"details":[]`) {
		t.Errorf("body %s does not carry an empty details array", recorder.Body.String())
	}
}

// TestErrorWriterWriteRetryAfter pins the Retry-After header and envelope
// field when a retry hint is present, and the request-ID fallback when the
// generator fails.
func TestErrorWriterWriteRetryAfter(t *testing.T) {
	writer := newErrorWriter()
	writer.newRequestID = func() (string, error) { return "", errors.New("entropy exhausted") }

	recorder := httptest.NewRecorder()
	writer.write(recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable,
		messageDatabaseUnavailable, true, databaseUnavailableRetryAfterSeconds)

	if got := recorder.Header().Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5", got)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Error.RetryAfterSeconds != databaseUnavailableRetryAfterSeconds {
		t.Errorf("retryAfterSeconds = %d, want %d", envelope.Error.RetryAfterSeconds, databaseUnavailableRetryAfterSeconds)
	}
	if !envelope.Error.Retryable {
		t.Errorf("retryable = false, want true")
	}
	// The generator failure falls back to the nil ULID rather than failing the
	// response.
	if envelope.Error.RequestID != "00000000000000000000000000" {
		t.Errorf("requestId = %q, want the nil-ULID fallback", envelope.Error.RequestID)
	}
}

// TestWriteCanonicalJSON pins the canonical success-envelope writer: the
// canonical media type, no-store, the exact canonical bytes plus a trailing
// newline, and the fail-closed 500 when the payload cannot be canonically
// marshaled.
func TestWriteCanonicalJSON(t *testing.T) {
	writer := newErrorWriter()
	writer.newRequestID = func() (string, error) { return "01ARZ3NDEKTSV4RRFFQ69G5FAV", nil }

	recorder := httptest.NewRecorder()
	writer.writeCanonicalJSON(recorder, http.StatusOK, map[string]any{
		"schemaVersion": 1,
		"kind":          "translation-key",
		"present":       true,
	})
	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != mutationMediaType {
		t.Errorf("Content-Type = %q, want %q", got, mutationMediaType)
	}
	body := recorder.Body.String()
	if !strings.HasSuffix(body, "\n") {
		t.Errorf("body %q does not end with a newline", body)
	}
	// Canonical form: sorted keys, no insignificant whitespace.
	want := "{\"kind\":\"translation-key\",\"present\":true,\"schemaVersion\":1}\n"
	if body != want {
		t.Errorf("body = %q, want canonical %q", body, want)
	}

	// An unmarshalable payload (a nested struct the canonical codec rejects)
	// fails closed to the structured 500 rather than writing a partial body.
	bad := httptest.NewRecorder()
	writer.writeCanonicalJSON(bad, http.StatusOK, map[string]any{"bogus": struct{ X int }{X: 1}})
	if bad.Code != http.StatusInternalServerError {
		t.Errorf("unmarshalable payload status = %d, want 500", bad.Code)
	}
	if got := bad.Header().Get("Content-Type"); got != errorMediaType {
		t.Errorf("unmarshalable payload Content-Type = %q, want the error media type", got)
	}
}

// TestFormatAPITimestamp pins the wire timestamp format: millisecond-
// precision UTC matching the common-v1 schema pattern.
func TestFormatAPITimestamp(t *testing.T) {
	instant := time.Date(2026, 3, 14, 15, 9, 26, 535897932, time.FixedZone("CET", 3600))
	want := "2026-03-14T14:09:26.535Z"
	if got := formatAPITimestamp(instant); got != want {
		t.Errorf("formatAPITimestamp = %q, want %q", got, want)
	}
	// Sub-millisecond precision is truncated, not rounded, and the zone is
	// always UTC.
	truncated := time.Date(2026, 3, 14, 15, 9, 26, 535999999, time.UTC)
	if got := formatAPITimestamp(truncated); got != "2026-03-14T15:09:26.535Z" {
		t.Errorf("formatAPITimestamp(sub-ms) = %q, want millisecond truncation", got)
	}
}
