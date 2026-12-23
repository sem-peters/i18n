package applicationapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// newTestHandler builds a Handler carrying only the error writer — every
// method under test here renders responses or decodes input without touching
// the service or the enforcer (those seams are exercised end-to-end by the
// application_creation conformance suite).
func newTestHandler() *Handler {
	return &Handler{errors: newErrorWriter()}
}

// TestNewHandlerRequiresDependencies pins the composition-time failure on nil
// required dependencies.
func TestNewHandlerRequiresDependencies(t *testing.T) {
	if _, err := NewHandler(nil, nil); err == nil {
		t.Error("NewHandler(nil, nil) succeeded, want an error")
	}
}

// validCreateBodyJSON renders a valid minimal creation body.
func validCreateBodyJSON() string {
	return `{
		"applicationSlug": "acme",
		"displayName": "Acme Application",
		"sourceLocale": "en",
		"languages": [{"locale": "en", "custom": false}]
	}`
}

// TestDecodeCreateBody pins the closed request-body decoding: valid bodies
// parse, malformed JSON is 400 invalid_json, unknown fields are rejected,
// missing required fields are rejected, and oversized bodies are 413.
func TestDecodeCreateBody(t *testing.T) {
	handler := newTestHandler()

	t.Run("valid minimal body", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(validCreateBodyJSON()))
		recorder := httptest.NewRecorder()
		body, ok := handler.decodeCreateBody(recorder, r)
		if !ok {
			t.Fatalf("valid body rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
		if body.Slug != "acme" || body.DisplayName != "Acme Application" || body.SourceLocale != "en" {
			t.Errorf("body = %+v", body)
		}
		if len(body.Languages) != 1 || body.Languages[0].Locale != "en" || body.Languages[0].Custom {
			t.Errorf("languages = %+v", body.Languages)
		}
	})

	t.Run("valid full body", func(t *testing.T) {
		raw := `{
			"applicationSlug": "acme",
			"displayName": "Acme Application",
			"sourceLocale": "de",
			"initialOwnerUserId": "user-123",
			"languages": [
				{"locale": "en", "custom": false},
				{"locale": "de", "custom": false},
				{"locale": "x-custom", "custom": true}
			],
			"namespaces": [
				{"namespaceSlug": "app", "displayName": "Application"},
				{"namespaceSlug": "admin", "displayName": "Administration"}
			],
			"environments": [
				{"environmentSlug": "dev", "displayName": "Development"},
				{"environmentSlug": "prod", "displayName": "Production", "position": 1}
			]
		}`
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(raw))
		recorder := httptest.NewRecorder()
		body, ok := handler.decodeCreateBody(recorder, r)
		if !ok {
			t.Fatalf("valid full body rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
		if body.InitialOwnerUserID != "user-123" {
			t.Errorf("initialOwnerUserId = %q", body.InitialOwnerUserID)
		}
		if len(body.Languages) != 3 || !body.Languages[2].Custom {
			t.Errorf("languages = %+v", body.Languages)
		}
		if len(body.Namespaces) != 2 || body.Namespaces[0].Slug != "app" {
			t.Errorf("namespaces = %+v", body.Namespaces)
		}
		if len(body.Environments) != 2 || body.Environments[1].Slug != "prod" {
			t.Errorf("environments = %+v", body.Environments)
		}
	})

	t.Run("malformed JSON is 400 invalid_json", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(`{"applicationSlug": `))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("malformed JSON accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeInvalidJSON)
	})

	t.Run("non-object body is 400 validation_failed", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(`["not-an-object"]`))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("non-object body accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})

	t.Run("unknown field rejected", func(t *testing.T) {
		raw := `{"applicationSlug": "acme", "displayName": "A", "sourceLocale": "en",
			"languages": [{"locale": "en", "custom": false}], "unknownField": true}`
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(raw))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("unknown field accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})

	t.Run("missing required field rejected", func(t *testing.T) {
		for _, missing := range []string{"applicationSlug", "displayName", "sourceLocale", "languages"} {
			raw := `{"applicationSlug": "acme", "displayName": "A", "sourceLocale": "en",
				"languages": [{"locale": "en", "custom": false}]}`
			var doc map[string]any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			delete(doc, missing)
			mutated, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(string(mutated)))
			recorder := httptest.NewRecorder()
			if _, ok := handler.decodeCreateBody(recorder, r); ok {
				t.Errorf("missing %q accepted", missing)
			}
			assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
		}
	})

	t.Run("language item missing custom flag rejected", func(t *testing.T) {
		raw := `{"applicationSlug": "acme", "displayName": "A", "sourceLocale": "en",
			"languages": [{"locale": "en"}]}`
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(raw))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("language without custom flag accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})

	t.Run("language item unknown field rejected", func(t *testing.T) {
		raw := `{"applicationSlug": "acme", "displayName": "A", "sourceLocale": "en",
			"languages": [{"locale": "en", "custom": false, "googleTranslateCode": "en"}]}`
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(raw))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("language with googleTranslateCode accepted (mapping is catalog-owned)")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})

	t.Run("oversized body is 413", func(t *testing.T) {
		big := `{"applicationSlug": "acme", "displayName": "` + strings.Repeat("x", maxCreateBodyBytes) + `"}`
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", strings.NewReader(big))
		recorder := httptest.NewRecorder()
		if _, ok := handler.decodeCreateBody(recorder, r); ok {
			t.Fatal("oversized body accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusRequestEntityTooLarge, CodePayloadTooLarge)
	})
}

// TestValidateCreateBody pins the grant-independent domain validation: every
// malformed input answers 400 validation_failed before any authorization gate.
func TestValidateCreateBody(t *testing.T) {
	handler := newTestHandler()

	valid := createApplicationBody{
		Slug:         "acme",
		DisplayName:  "Acme Application",
		SourceLocale: "en",
		Languages:    []applications.LanguageInput{{Locale: "en", Custom: false}},
	}

	t.Run("valid body passes", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		if !handler.validateCreateBody(recorder, valid) {
			t.Fatalf("valid body rejected (status %d)", recorder.Code)
		}
	})

	cases := []struct {
		name   string
		mutate func(*createApplicationBody)
	}{
		{"bad slug", func(b *createApplicationBody) { b.Slug = "Acme" }},
		{"empty display name", func(b *createApplicationBody) { b.DisplayName = "" }},
		{"no languages", func(b *createApplicationBody) { b.Languages = nil }},
		{"bad locale", func(b *createApplicationBody) { b.Languages[0].Locale = "!!" }},
		{"duplicate locale", func(b *createApplicationBody) {
			b.Languages = append(b.Languages, applications.LanguageInput{Locale: "en"})
		}},
		{"source not in list", func(b *createApplicationBody) { b.SourceLocale = "de" }},
		{"bad namespace slug", func(b *createApplicationBody) {
			b.Namespaces = []applications.NamespaceInput{{Slug: "Bad", DisplayName: "N"}}
		}},
		{"duplicate namespace", func(b *createApplicationBody) {
			b.Namespaces = []applications.NamespaceInput{
				{Slug: "app", DisplayName: "A"}, {Slug: "app", DisplayName: "B"},
			}
		}},
		{"bad environment slug", func(b *createApplicationBody) {
			b.Environments = []applications.EnvironmentInput{{Slug: "Bad", DisplayName: "E"}}
		}},
		{"duplicate environment", func(b *createApplicationBody) {
			b.Environments = []applications.EnvironmentInput{
				{Slug: "dev", DisplayName: "D"}, {Slug: "dev", DisplayName: "E"},
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := valid
			body.Languages = append([]applications.LanguageInput(nil), valid.Languages...)
			body.Namespaces = append([]applications.NamespaceInput(nil), valid.Namespaces...)
			body.Environments = append([]applications.EnvironmentInput(nil), valid.Environments...)
			tc.mutate(&body)
			recorder := httptest.NewRecorder()
			if handler.validateCreateBody(recorder, body) {
				t.Fatal("invalid body accepted")
			}
			assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
		})
	}
}

// TestRequireNoQueryParams pins the closed query contract: any query
// parameter is a 400 for every caller, before any gate.
func TestRequireNoQueryParams(t *testing.T) {
	handler := newTestHandler()

	t.Run("no query params pass", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/applications", nil)
		recorder := httptest.NewRecorder()
		if !handler.requireNoQueryParams(recorder, r) {
			t.Fatal("empty query rejected")
		}
	})

	t.Run("any query param rejected", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/applications?foo=bar", nil)
		recorder := httptest.NewRecorder()
		if handler.requireNoQueryParams(recorder, r) {
			t.Fatal("query param accepted")
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest, CodeValidationFailed)
	})
}

// TestMapError pins the load-bearing inspection order: idempotency errors
// first, then storage sentinels, then service errors, then the 500 default.
func TestMapError(t *testing.T) {
	t.Run("idempotency error carries its own status and code", func(t *testing.T) {
		idemErr := idempotency.InvalidKeyError(domain.ErrInvalidSlug)
		ce := mapError(idemErr)
		if ce.Status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", ce.Status)
		}
	})

	t.Run("storage sentinel maps to 503 database_unavailable", func(t *testing.T) {
		ce := mapError(domain.ErrStorageUnavailable)
		if ce.Status != http.StatusServiceUnavailable || ce.Code != CodeDatabaseUnavailable || !ce.Retryable {
			t.Errorf("ce = %+v, want 503 database_unavailable retryable", ce)
		}
		if ce.RetryAfterSeconds != databaseUnavailableRetryAfterSeconds {
			t.Errorf("retryAfter = %d, want %d", ce.RetryAfterSeconds, databaseUnavailableRetryAfterSeconds)
		}
	})

	t.Run("service-wrapped storage sentinel still maps to 503", func(t *testing.T) {
		// The service wraps handler errors in *applications.Error; the
		// sentinel check must run BEFORE the service-code branch (the
		// P2-009 round-1 F4 lesson).
		svcErr := &applications.Error{Status: 500, Code: applications.CodeInternalError, Err: domain.ErrStorageUnavailable}
		ce := mapError(svcErr)
		if ce.Status != http.StatusServiceUnavailable || ce.Code != CodeDatabaseUnavailable {
			t.Errorf("ce = %+v, want 503 database_unavailable", ce)
		}
	})

	t.Run("service error maps via mapServiceCode", func(t *testing.T) {
		svcErr := &applications.Error{Status: 403, Code: applications.CodePermissionDenied, Err: domain.ErrInvalidSlug}
		ce := mapError(svcErr)
		if ce.Status != http.StatusForbidden || ce.Code != CodePermissionDenied {
			t.Errorf("ce = %+v, want 403 permission_denied", ce)
		}
	})

	t.Run("unknown error is 500", func(t *testing.T) {
		ce := mapError(domain.ErrInvalidSlug)
		if ce.Status != http.StatusInternalServerError || ce.Code != CodeInternalError {
			t.Errorf("ce = %+v, want 500 internal_error", ce)
		}
	})
}

// TestMapServiceCode pins the service-to-registry code mapping.
func TestMapServiceCode(t *testing.T) {
	cases := []struct {
		code       string
		wantStatus int
		wantCode   string
	}{
		{applications.CodePermissionDenied, 403, CodePermissionDenied},
		{applications.CodeUserNotFound, 404, CodeResourceNotFound},
		{applications.CodeApplicationConflict, 409, CodeResourceConflict},
		{applications.CodeInvalidArgument, 400, CodeValidationFailed},
		{applications.CodeLanguageNotInCatalog, 400, CodeLanguageNotInCatalog},
		{applications.CodeLocaleUseCatalogEntry, 400, CodeLocaleUseCatalogEntry},
		{applications.CodeInternalError, 500, CodeInternalError},
		{"totally-unknown", 500, CodeInternalError},
	}
	for _, tc := range cases {
		ce := mapServiceCode(tc.code)
		if ce.Status != tc.wantStatus || ce.Code != tc.wantCode {
			t.Errorf("mapServiceCode(%q) = %d %q, want %d %q",
				tc.code, ce.Status, ce.Code, tc.wantStatus, tc.wantCode)
		}
	}
}

// TestWriteMutationOutcomeFourCases pins the four-case API-008 rendering
// model (ADR-0036 section 5) for the application-creation endpoint.
func TestWriteMutationOutcomeFourCases(t *testing.T) {
	handler := newTestHandler()
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	completedAt := now
	expiresAt := now.Add(400 * 24 * time.Hour)
	summary := []byte(`{"resourceId":"acme","resourceType":"application","state":"created"}`)

	baseRecord := applications.MutationRecordMeta{
		IdempotencyKey: "01KDVDNA000000000000000001",
		PayloadHash:    "sha256:abcdef",
		CompletedAt:    &completedAt,
		ExpiresAt:      expiresAt,
	}

	t.Run("first-execution success renders mutation-result-v1", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeMutationOutcome(recorder, applications.OperationCreateApplication, applications.CreateApplicationResult{
			Status:  201,
			Summary: summary,
			Record:  baseRecord,
		})
		if recorder.Code != 201 {
			t.Fatalf("status = %d, want 201", recorder.Code)
		}
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
		if got := recorder.Header().Get("Idempotency-Payload-Hash"); got != "sha256:abcdef" {
			t.Errorf("Idempotency-Payload-Hash = %q", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "mutation-result" {
			t.Errorf("kind = %v, want mutation-result", envelope["kind"])
		}
		if envelope["operation"] != applications.OperationCreateApplication {
			t.Errorf("operation = %v", envelope["operation"])
		}
	})

	t.Run("first-execution recorded failure renders error envelope at recorded status", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeMutationOutcome(recorder, applications.OperationCreateApplication, applications.CreateApplicationResult{
			Status:  409,
			Summary: []byte(`{"resourceId":"acme","resourceType":"application","state":"conflict"}`),
			Code:    applications.CodeApplicationConflict,
			Record:  baseRecord,
		})
		if recorder.Code != 409 {
			t.Fatalf("status = %d, want 409", recorder.Code)
		}
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
		assertErrorEnvelope(t, recorder, 409, CodeResourceConflict)
	})

	t.Run("replay of success renders idempotent-replay-v1", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeMutationOutcome(recorder, applications.OperationCreateApplication, applications.CreateApplicationResult{
			Status:   201,
			Summary:  summary,
			Replayed: true,
			Record:   baseRecord,
		})
		if recorder.Code != 201 {
			t.Fatalf("status = %d, want 201", recorder.Code)
		}
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("Idempotency-Replayed = %q, want true", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "idempotent-replay" {
			t.Errorf("kind = %v, want idempotent-replay", envelope["kind"])
		}
		if envelope["originalStatus"] != float64(201) {
			t.Errorf("originalStatus = %v, want 201", envelope["originalStatus"])
		}
		if _, hasFailure := envelope["failure"]; hasFailure {
			t.Error("success replay carries a failure object")
		}
	})

	t.Run("replay of recorded failure carries the failure object", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		record := baseRecord
		record.FailureRetryable = false
		handler.writeMutationOutcome(recorder, applications.OperationCreateApplication, applications.CreateApplicationResult{
			Status:   409,
			Summary:  []byte(`{"resourceId":"acme","resourceType":"application","state":"conflict"}`),
			Code:     applications.CodeApplicationConflict,
			Replayed: true,
			Record:   record,
		})
		if recorder.Code != 409 {
			t.Fatalf("status = %d, want 409", recorder.Code)
		}
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("Idempotency-Replayed = %q, want true", got)
		}
		var envelope map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if envelope["kind"] != "idempotent-replay" {
			t.Errorf("kind = %v, want idempotent-replay", envelope["kind"])
		}
		failure, ok := envelope["failure"].(map[string]any)
		if !ok {
			t.Fatal("recorded-failure replay lacks the failure object")
		}
		if failure["code"] != CodeResourceConflict {
			t.Errorf("failure.code = %v, want %q", failure["code"], CodeResourceConflict)
		}
	})
}

// assertErrorEnvelope pins the uniform error-v1 envelope shape.
func assertErrorEnvelope(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != errorMediaType {
		t.Errorf("Content-Type = %q, want %q", ct, errorMediaType)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", recorder.Body.String(), err)
	}
	if envelope.Kind != "error" {
		t.Errorf("kind = %q, want error", envelope.Kind)
	}
	if envelope.Error.Status != status || envelope.Error.Code != code {
		t.Errorf("envelope = status %d code %q, want status %d code %q",
			envelope.Error.Status, envelope.Error.Code, status, code)
	}
	if envelope.Error.RequestID == "" {
		t.Error("requestId is empty")
	}
}

// TestULIDRoundTrip pins the request-ID ULID encoder's canonical form.
func TestULIDRoundTrip(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	id, err := newRequestULID(now)
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	if len(id) != 26 {
		t.Errorf("ULID length = %d, want 26", len(id))
	}
	for _, ch := range id {
		if !strings.ContainsRune(ulidAlphabet, ch) {
			t.Errorf("ULID %q contains non-alphabet character %q", id, ch)
		}
	}
	// Distinct calls produce distinct IDs (random entropy).
	other, err := newRequestULID(now)
	if err != nil {
		t.Fatalf("newRequestULID: %v", err)
	}
	if id == other {
		t.Error("two calls produced identical ULIDs")
	}
}
