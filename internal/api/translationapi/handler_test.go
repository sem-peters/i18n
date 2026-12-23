package translationapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/translations"
)

// newTestHandler builds a Handler carrying only the error writer — every
// method under test here renders responses or decodes input without touching
// the service or the enforcer (those seams are exercised end-to-end by the
// canonical_translation_api conformance suite).
func newTestHandler() *Handler {
	return &Handler{errors: newErrorWriter()}
}

// testPathRequest builds a request carrying the given path values (the same
// values the ServeMux patterns would populate).
func testPathRequest(method, target string, pathValues map[string]string, body string) *http.Request {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, target, reader)
	for name, value := range pathValues {
		r.SetPathValue(name, value)
	}
	return r
}

// validPathValues is the canonical valid path-parameter set.
func validPathValues() map[string]string {
	return map[string]string{
		"applicationSlug": "acme",
		"environmentSlug": "dev",
		"namespaceSlug":   "app",
		"translationKey":  "hello.world",
		"locale":          "en",
	}
}

// TestNewHandlerRequiresDependencies pins the composition-time failure on nil
// required dependencies.
func TestNewHandlerRequiresDependencies(t *testing.T) {
	if _, err := NewHandler(nil, nil); err == nil {
		t.Error("NewHandler(nil, nil) succeeded, want an error")
	}
}

// TestValidatePathParams pins the grant-independent path validation: malformed
// slugs, keys, and locales answer 400 validation_failed before any
// authorization gate, and valid parameters pass through untouched.
func TestValidatePathParams(t *testing.T) {
	handler := newTestHandler()

	t.Run("valid parameters pass", func(t *testing.T) {
		r := testPathRequest(http.MethodGet, "/", validPathValues(), "")
		recorder := httptest.NewRecorder()
		scope, ok := handler.validatePathParams(recorder, r, true, true)
		if !ok {
			t.Fatalf("valid parameters rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
		if scope.appSlug != "acme" || scope.environment != "dev" || scope.namespace != "app" ||
			scope.key != "hello.world" || scope.locale != "en" {
			t.Errorf("scope = %+v, want the raw path values", scope)
		}
	})

	invalid := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"bad application slug", func(v map[string]string) { v["applicationSlug"] = "Acme" }},
		{"bad environment slug", func(v map[string]string) { v["environmentSlug"] = "dev_env" }},
		{"bad namespace slug", func(v map[string]string) { v["namespaceSlug"] = "" }},
		{"bad translation key", func(v map[string]string) { v["translationKey"] = "Invalid_Key!" }},
		{"bad locale", func(v map[string]string) { v["locale"] = "NOT_A_LOCALE!" }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			values := validPathValues()
			tc.mutate(values)
			r := testPathRequest(http.MethodGet, "/", values, "")
			recorder := httptest.NewRecorder()
			if _, ok := handler.validatePathParams(recorder, r, true, true); ok {
				t.Fatalf("invalid parameters accepted")
			}
			assertValidationFailed(t, recorder)
		})
	}

	t.Run("key and locale are only validated when required", func(t *testing.T) {
		// The list route passes needKey=false, needLocale=false: empty key and
		// locale path values (absent from the route) must not fail validation.
		values := validPathValues()
		values["translationKey"] = ""
		values["locale"] = ""
		r := testPathRequest(http.MethodGet, "/", values, "")
		recorder := httptest.NewRecorder()
		if _, ok := handler.validatePathParams(recorder, r, false, false); !ok {
			t.Errorf("list-scoped validation rejected empty key/locale (status %d)", recorder.Code)
		}
	})
}

// assertValidationFailed pins the grant-independent 400 envelope.
func assertValidationFailed(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Error.Code != CodeValidationFailed {
		t.Errorf("code = %q, want %q", envelope.Error.Code, CodeValidationFailed)
	}
}

// TestDecodePutValueBody pins the canonical single-value write body decoding:
// the closed schema, the strict canonical parse, the required value field, the
// optional non-negative integer baseVersion, the size bounds, and the
// grant-independent domain validation of the value bytes.
func TestDecodePutValueBody(t *testing.T) {
	handler := newTestHandler()

	decode := func(body string) (*httptest.ResponseRecorder, putValueBody, bool) {
		r := testPathRequest(http.MethodPut, "/", nil, body)
		recorder := httptest.NewRecorder()
		parsed, ok := handler.decodePutValueBody(recorder, r)
		return recorder, parsed, ok
	}

	t.Run("valid bodies", func(t *testing.T) {
		recorder, body, ok := decode(`{"value":"hello"}`)
		if !ok {
			t.Fatalf("valid body rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
		if body.Value != "hello" || body.BaseVersion != nil {
			t.Errorf("body = %+v, want value only", body)
		}

		// Field order is irrelevant (the strict parser accepts any order).
		recorder, body, ok = decode(`{"baseVersion":3,"value":"hello"}`)
		if !ok {
			t.Fatalf("reordered body rejected (status %d)", recorder.Code)
		}
		if body.BaseVersion == nil || *body.BaseVersion != 3 {
			t.Errorf("baseVersion = %v, want 3", body.BaseVersion)
		}

		// baseVersion 0 is the requires-missing precondition, not absence.
		_, body, ok = decode(`{"value":"","baseVersion":0}`)
		if !ok {
			t.Fatalf("baseVersion 0 rejected")
		}
		if body.BaseVersion == nil || *body.BaseVersion != 0 {
			t.Errorf("baseVersion = %v, want 0", body.BaseVersion)
		}
		if body.Value != "" {
			t.Errorf("empty-string value = %q, want the present empty string", body.Value)
		}
	})

	badRequests := []struct {
		name string
		body string
		code string
	}{
		{"missing value field", `{"baseVersion":1}`, CodeValidationFailed},
		{"empty object", `{}`, CodeValidationFailed},
		{"unknown field", `{"value":"x","bogus":1}`, CodeValidationFailed},
		{"value not a string", `{"value":42}`, CodeValidationFailed},
		{"value null", `{"value":null}`, CodeValidationFailed},
		{"baseVersion not a number", `{"value":"x","baseVersion":"3"}`, CodeValidationFailed},
		{"baseVersion negative", `{"value":"x","baseVersion":-1}`, CodeValidationFailed},
		// The strict canonical parser rejects fractions, exponents, and
		// unsafe integers at parse time (canonical.ValidateNumber), so these
		// are invalid_json rather than validation_failed.
		{"baseVersion float", `{"value":"x","baseVersion":1.5}`, CodeInvalidJSON},
		{"baseVersion exponent", `{"value":"x","baseVersion":1e3}`, CodeInvalidJSON},
		{"baseVersion unsafe integer", `{"value":"x","baseVersion":9007199254740993}`, CodeInvalidJSON},
		{"non-object body", `[1,2]`, CodeValidationFailed},
		{"malformed JSON", `{"value":`, CodeInvalidJSON},
		{"duplicate field", `{"value":"a","value":"b"}`, CodeInvalidJSON},
		{"invalid UTF-8 in value", "{\"value\":\"\xff\xfe\"}", CodeInvalidJSON},
	}
	for _, tc := range badRequests {
		t.Run(tc.name, func(t *testing.T) {
			recorder, _, ok := decode(tc.body)
			if ok {
				t.Fatalf("invalid body accepted: %s", tc.body)
			}
			var envelope errorEnvelope
			if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode error envelope: %v (body %s)", err, recorder.Body.String())
			}
			if envelope.Error.Code != tc.code {
				t.Errorf("code = %q, want %q (status %d)", envelope.Error.Code, tc.code, recorder.Code)
			}
		})
	}

	t.Run("body over the size bound is 413 payload_too_large", func(t *testing.T) {
		big := `{"value":"` + strings.Repeat("a", maxValueBodyBytes) + `"}`
		recorder, _, ok := decode(big)
		if ok {
			t.Fatalf("oversized body accepted")
		}
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", recorder.Code)
		}
		var envelope errorEnvelope
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode error envelope: %v", err)
		}
		if envelope.Error.Code != "payload_too_large" {
			t.Errorf("code = %q, want payload_too_large", envelope.Error.Code)
		}
	})

	t.Run("value over 1 MiB inside the body bound is 413 value_too_large", func(t *testing.T) {
		// 1 MiB + 1 byte of value stays under the 2 MiB body bound, so the
		// domain value-size rule (not the body bound) must fire.
		big := `{"value":"` + strings.Repeat("a", domain.MaxTranslationValueBytes+1) + `"}`
		recorder, _, ok := decode(big)
		if ok {
			t.Fatalf("oversized value accepted")
		}
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", recorder.Code)
		}
		var envelope errorEnvelope
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode error envelope: %v", err)
		}
		if envelope.Error.Code != CodeValueTooLarge {
			t.Errorf("code = %q, want %q", envelope.Error.Code, CodeValueTooLarge)
		}
	})
}

// TestParseCellQuery pins the structured list-filter decoding: the valid
// filter shapes pass through, and every malformed filter answers the
// grant-independent 400 (including the keyPrefix grammar and the
// exactKey/keyPrefix mutual exclusion validated before the gate).
func TestParseCellQuery(t *testing.T) {
	handler := newTestHandler()
	scope := requestScope{environment: "dev", namespace: "app"}

	parse := func(target string) (*httptest.ResponseRecorder, translations.CellFilter, string, int, bool) {
		r := testPathRequest(http.MethodGet, target, nil, "")
		recorder := httptest.NewRecorder()
		filter, cursor, limit, ok := handler.parseCellQuery(recorder, r, scope)
		return recorder, filter, cursor, limit, ok
	}

	t.Run("valid filters pass through", func(t *testing.T) {
		recorder, filter, cursor, limit, ok := parse("/x?locale=de&keyPrefix=hello.&valueState=missing&limit=50")
		if !ok {
			t.Fatalf("valid query rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
		if filter.EnvironmentSlug != "dev" || filter.NamespaceSlug != "app" {
			t.Errorf("filter scope = %q/%q, want dev/app", filter.EnvironmentSlug, filter.NamespaceSlug)
		}
		if filter.Locale != "de" || filter.KeyPrefix != "hello." || filter.State != translations.CellStateMissing {
			t.Errorf("filter = %+v", filter)
		}
		if cursor != "" || limit != 50 {
			t.Errorf("cursor/limit = %q/%d, want empty/50", cursor, limit)
		}
	})

	t.Run("empty query yields the zero filter", func(t *testing.T) {
		_, filter, cursor, limit, ok := parse("/x")
		if !ok {
			t.Fatalf("empty query rejected")
		}
		if filter.Locale != "" || filter.KeyExact != "" || filter.KeyPrefix != "" ||
			filter.State != translations.CellStateAll || cursor != "" || limit != 0 {
			t.Errorf("filter/cursor/limit = %+v/%q/%d, want zero values", filter, cursor, limit)
		}
	})

	invalid := []string{
		"/x?keyPrefix=!!!",
		"/x?keyPrefix=.leading",
		"/x?exactKey=hello.world&keyPrefix=hello",
		"/x?exactKey=Invalid_Key!",
		"/x?locale=NOT_A_LOCALE!",
		"/x?valueState=bogus",
		"/x?limit=abc",
		"/x?limit=-1",
		"/x?limit=1001",
		// P2-009 round-1 F2: cursor shape and fingerprint binding are
		// validated pre-gate — a malformed cursor and a well-formed cursor
		// minted for a different query are both 400 for every caller.
		"/x?cursor=!!!",
		"/x?cursor=" + base64.RawURLEncoding.EncodeToString([]byte(`{"namespace":"app","key":"k","locale":"en","fingerprint":"0000000000000000"}`)),
		// P2-009 round-1 (quality minor 7 / ux minor 2): repeated singletons
		// and unknown query parameters are rejected, not silently first-wins
		// or ignored.
		"/x?limit=2&limit=3",
		"/x?locale=en&locale=de",
		"/x?bogus=1",
		// P2-009 round-2 (finding D): present-but-empty values are rejected
		// rather than treated as omitted — the OpenAPI contract declares
		// minLength:1 / integer / enum shapes for every declared parameter.
		"/x?limit=",
		"/x?cursor=",
		"/x?locale=",
		"/x?valueState=",
		"/x?exactKey=",
		"/x?keyPrefix=",
	}
	for _, target := range invalid {
		t.Run(target, func(t *testing.T) {
			recorder, _, _, _, ok := parse(target)
			if ok {
				t.Fatalf("invalid query accepted: %s", target)
			}
			assertValidationFailed(t, recorder)
		})
	}

	t.Run("limit boundary 1000 is accepted", func(t *testing.T) {
		if _, _, _, limit, ok := parse("/x?limit=1000"); !ok || limit != 1000 {
			t.Errorf("limit=1000 rejected or misparsed (limit %d, ok %v)", limit, ok)
		}
	})

	t.Run("explicit limit=0 is accepted and selects the service default", func(t *testing.T) {
		// P2-009 round-1 F3: the OpenAPI Limit parameter now declares
		// minimum:0, maximum:1000, default:100 — matching the implementation.
		if _, _, _, limit, ok := parse("/x?limit=0"); !ok || limit != 0 {
			t.Errorf("limit=0 rejected or misparsed (limit %d, ok %v)", limit, ok)
		}
	})
}

// TestRequireNoQueryParams pins the closed query contract for the operations
// that declare no query parameters (round-2 finding F): any query parameter —
// including a present-but-empty one — is a 400 validation_failed; a clean
// query passes through.
func TestRequireNoQueryParams(t *testing.T) {
	handler := newTestHandler()

	t.Run("clean query passes", func(t *testing.T) {
		r := testPathRequest(http.MethodGet, "/x", nil, "")
		recorder := httptest.NewRecorder()
		if !handler.requireNoQueryParams(recorder, r) {
			t.Fatalf("clean query rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
	})

	for _, target := range []string{"/x?limit=2", "/x?bogus=1", "/x?limit=", "/x?cursor="} {
		t.Run(target, func(t *testing.T) {
			r := testPathRequest(http.MethodGet, target, nil, "")
			recorder := httptest.NewRecorder()
			if handler.requireNoQueryParams(recorder, r) {
				t.Fatalf("query accepted: %s", target)
			}
			assertValidationFailed(t, recorder)
		})
	}
}

// TestRequireNoRequestBody pins the closed body contract for the operations
// that declare no requestBody (round-2 finding F): any body byte is a 400
// validation_failed; an empty body passes through.
func TestRequireNoRequestBody(t *testing.T) {
	handler := newTestHandler()

	t.Run("empty body passes", func(t *testing.T) {
		r := testPathRequest(http.MethodPut, "/x", nil, "")
		recorder := httptest.NewRecorder()
		if !handler.requireNoRequestBody(recorder, r) {
			t.Fatalf("empty body rejected (status %d, body %s)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("body bytes are rejected", func(t *testing.T) {
		for _, body := range []string{"x", "{}", "{\"key\":\"v\"}"} {
			r := testPathRequest(http.MethodPut, "/x", nil, body)
			recorder := httptest.NewRecorder()
			if handler.requireNoRequestBody(recorder, r) {
				t.Fatalf("body %q accepted", body)
			}
			assertValidationFailed(t, recorder)
		}
	})
}

// TestWriteValueRead pins the canonical translation-value resource rendering:
// a present value carries its content and decimal revision; a missing value is
// value=null with valueRevision "0" (distinct from a present empty string).
func TestWriteValueRead(t *testing.T) {
	handler := newTestHandler()
	scope := requestScope{
		appSlug: "acme", environment: "dev", namespace: "app",
		key: "hello.world", locale: "en",
	}
	scope.application = domain.Application{Slug: "acme"}

	t.Run("present value", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeValueRead(recorder, scope, domain.TranslationValue{Value: "Hello", Version: 7}, true)
		document := decodeCanonicalBody(t, recorder)
		if document["value"] != "Hello" {
			t.Errorf("value = %v, want Hello", document["value"])
		}
		if document["valueRevision"] != "7" {
			t.Errorf("valueRevision = %v, want \"7\"", document["valueRevision"])
		}
		if document["kind"] != "translation-value" || document["locale"] != "en" {
			t.Errorf("kind/locale = %v/%v", document["kind"], document["locale"])
		}
	})

	t.Run("present empty string stays present", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeValueRead(recorder, scope, domain.TranslationValue{Value: "", Version: 3}, true)
		document := decodeCanonicalBody(t, recorder)
		if document["value"] != "" {
			t.Errorf("value = %v, want the present empty string", document["value"])
		}
		if document["valueRevision"] != "3" {
			t.Errorf("valueRevision = %v, want \"3\"", document["valueRevision"])
		}
	})

	t.Run("missing value is null with revision 0", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		handler.writeValueRead(recorder, scope, domain.TranslationValue{}, false)
		document := decodeCanonicalBody(t, recorder)
		if document["value"] != nil {
			t.Errorf("value = %v, want null", document["value"])
		}
		if document["valueRevision"] != "0" {
			t.Errorf("valueRevision = %v, want \"0\"", document["valueRevision"])
		}
	})
}

// TestWriteCellPage pins the cell-page rendering: missing cells encode
// value=null with valueRevision "0", present cells carry content and revision,
// and nextCursor is null on the last page.
func TestWriteCellPage(t *testing.T) {
	handler := newTestHandler()
	recorder := httptest.NewRecorder()
	handler.writeCellPage(recorder, translations.CellPage{
		Cells: []translations.Cell{
			{NamespaceSlug: "app", Key: "a", Locale: "en", Present: true, Value: "A", Version: 2},
			{NamespaceSlug: "app", Key: "b", Locale: "de", Present: false},
		},
		NextCursor: "",
	})
	document := decodeCanonicalBody(t, recorder)
	if document["kind"] != "translation-cell-page" {
		t.Errorf("kind = %v", document["kind"])
	}
	items, ok := document["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items = %v, want a 2-element array", document["items"])
	}
	first := items[0].(map[string]any)
	if first["value"] != "A" || first["valueRevision"] != "2" {
		t.Errorf("present cell = %v", first)
	}
	second := items[1].(map[string]any)
	if second["value"] != nil || second["valueRevision"] != "0" {
		t.Errorf("missing cell = %v, want value null and revision 0", second)
	}
	if document["nextCursor"] != nil {
		t.Errorf("nextCursor = %v, want null on the last page", document["nextCursor"])
	}

	// A non-empty next cursor is carried through.
	recorder = httptest.NewRecorder()
	handler.writeCellPage(recorder, translations.CellPage{NextCursor: "cursor-1"})
	document = decodeCanonicalBody(t, recorder)
	if document["nextCursor"] != "cursor-1" {
		t.Errorf("nextCursor = %v, want cursor-1", document["nextCursor"])
	}
}

// decodeCanonicalBody decodes one canonical JSON response body, asserting the
// 200 status.
func decodeCanonicalBody(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	return decodeCanonicalBodyAtStatus(t, recorder)
}

// decodeCanonicalBodyAtStatus decodes one canonical JSON response body without
// asserting the status (replay envelopes carry the ORIGINAL recorded status,
// which is >= 400 for a replayed failure).
func decodeCanonicalBodyAtStatus(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode canonical body: %v (body %s)", err, recorder.Body.String())
	}
	return document
}

// testMutationResult builds one recorded mutation outcome with full record
// metadata, the shape the service returns on both first execution and replay.
func testMutationResult(status int, code string, replayed bool, summary string) translations.MutationResult {
	completedAt := time.Date(2026, 3, 14, 12, 0, 0, 0, time.UTC)
	return translations.MutationResult{
		Status:   status,
		Summary:  []byte(summary),
		Code:     code,
		Replayed: replayed,
		Record: translations.MutationRecordMeta{
			IdempotencyKey:    "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			PayloadHash:       "abc123",
			CompletedAt:       &completedAt,
			ExpiresAt:         completedAt.Add(24 * time.Hour),
			FailureRetryable:  false,
			FailureRetryAfter: 0,
		},
	}
}

const testSuccessSummary = `{"resourceId":"acme/dev/app/hello.world/en","resourceType":"translation-value","revisionVector":{"valueVersion":"3"},"state":"written"}`

// TestWriteMutationOutcomeFirstSuccess pins the mutation-result-v1 envelope
// for a first-execution success: 200, Idempotency-Replayed false, the replay
// headers, and the idempotency block.
func TestWriteMutationOutcomeFirstSuccess(t *testing.T) {
	handler := newTestHandler()
	recorder := httptest.NewRecorder()
	handler.writeMutationOutcome(recorder, translations.OperationPutValue,
		testMutationResult(http.StatusOK, "", false, testSuccessSummary))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	assertReplayHeaders(t, recorder, "false")
	document := decodeCanonicalBody(t, recorder)
	if document["kind"] != "mutation-result" {
		t.Errorf("kind = %v, want mutation-result", document["kind"])
	}
	if document["operation"] != translations.OperationPutValue {
		t.Errorf("operation = %v", document["operation"])
	}
	idempotencyBlock, ok := document["idempotency"].(map[string]any)
	if !ok {
		t.Fatalf("idempotency block = %v", document["idempotency"])
	}
	if idempotencyBlock["replayed"] != false {
		t.Errorf("idempotency.replayed = %v, want false", idempotencyBlock["replayed"])
	}
	if idempotencyBlock["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotency.idempotencyKey = %v", idempotencyBlock["idempotencyKey"])
	}
	if idempotencyBlock["payloadHash"] != "abc123" {
		t.Errorf("idempotency.payloadHash = %v", idempotencyBlock["payloadHash"])
	}
	if idempotencyBlock["completedAt"] != "2026-03-14T12:00:00.000Z" {
		t.Errorf("idempotency.completedAt = %v", idempotencyBlock["completedAt"])
	}
	if idempotencyBlock["expiresAt"] != "2026-03-15T12:00:00.000Z" {
		t.Errorf("idempotency.expiresAt = %v", idempotencyBlock["expiresAt"])
	}
	if document["resultExpired"] != false {
		t.Errorf("resultExpired = %v, want false", document["resultExpired"])
	}
	// The summary is embedded as the parsed result object.
	result, ok := document["result"].(map[string]any)
	if !ok || result["state"] != "written" {
		t.Errorf("result = %v, want the parsed summary", document["result"])
	}
}

// TestWriteMutationOutcomeRecordedFailure pins the first-execution recorded
// failure rendering: the recorded status with the structured error envelope,
// the mapped registry code, Idempotency-Replayed false, and NO value content
// anywhere in the body (the closed-schema write-only protection).
func TestWriteMutationOutcomeRecordedFailure(t *testing.T) {
	handler := newTestHandler()
	conflictSummary := `{"resourceId":"acme/dev/app/hello.world/en","resourceType":"translation-value","revisionVector":{"valueVersion":"4"},"state":"value_version_conflict"}`
	recorder := httptest.NewRecorder()
	handler.writeMutationOutcome(recorder, translations.OperationPutValue,
		testMutationResult(http.StatusConflict, translations.CodeValueVersionConflict, false, conflictSummary))

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want the recorded 409", recorder.Code)
	}
	assertReplayHeaders(t, recorder, "false")
	if got := recorder.Header().Get("Content-Type"); got != errorMediaType {
		t.Errorf("Content-Type = %q, want the error media type", got)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Error.Code != CodeRevisionConflict {
		t.Errorf("code = %q, want the mapped %q (the recorded summary keeps the service code)",
			envelope.Error.Code, CodeRevisionConflict)
	}
	if strings.Contains(recorder.Body.String(), "valueVersion") {
		t.Errorf("recorded-failure body %s embeds revision-vector detail; the error envelope is closed",
			recorder.Body.String())
	}
}

// TestWriteMutationOutcomeReplaySuccess pins the idempotent-replay-v1 envelope
// for a replayed success: the original status, Idempotency-Replayed true, the
// record block, and no failure object.
func TestWriteMutationOutcomeReplaySuccess(t *testing.T) {
	handler := newTestHandler()
	recorder := httptest.NewRecorder()
	handler.writeMutationOutcome(recorder, translations.OperationPutValue,
		testMutationResult(http.StatusOK, "", true, testSuccessSummary))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the original 200", recorder.Code)
	}
	assertReplayHeaders(t, recorder, "true")
	document := decodeCanonicalBody(t, recorder)
	if document["kind"] != "idempotent-replay" {
		t.Errorf("kind = %v, want idempotent-replay", document["kind"])
	}
	if document["originalStatus"] != float64(200) {
		t.Errorf("originalStatus = %v, want 200", document["originalStatus"])
	}
	record, ok := document["record"].(map[string]any)
	if !ok {
		t.Fatalf("record block = %v", document["record"])
	}
	if record["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" || record["payloadHash"] != "abc123" {
		t.Errorf("record = %v", record)
	}
	if _, present := document["failure"]; present {
		t.Errorf("failure = %v, want absent on a replayed success", document["failure"])
	}
	summary, ok := document["summary"].(map[string]any)
	if !ok || summary["state"] != "written" {
		t.Errorf("summary = %v, want the byte-identical recorded summary", document["summary"])
	}
}

// TestWriteMutationOutcomeReplayFailure pins the replayed-failure envelope:
// the original >= 400 status, the failure object with the mapped registry code
// and the recorded retry metadata.
func TestWriteMutationOutcomeReplayFailure(t *testing.T) {
	handler := newTestHandler()
	conflictSummary := `{"resourceId":"acme/dev/app/hello.world/en","resourceType":"translation-value","revisionVector":{"valueVersion":"4"},"state":"value_version_conflict"}`
	result := testMutationResult(http.StatusConflict, translations.CodeValueVersionConflict, true, conflictSummary)
	recorder := httptest.NewRecorder()
	handler.writeMutationOutcome(recorder, translations.OperationPutValue, result)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want the original 409", recorder.Code)
	}
	assertReplayHeaders(t, recorder, "true")
	document := decodeCanonicalBodyAtStatus(t, recorder)
	if document["kind"] != "idempotent-replay" {
		t.Errorf("kind = %v", document["kind"])
	}
	if document["originalStatus"] != float64(409) {
		t.Errorf("originalStatus = %v, want 409", document["originalStatus"])
	}
	failure, ok := document["failure"].(map[string]any)
	if !ok {
		t.Fatalf("failure block = %v", document["failure"])
	}
	if failure["code"] != CodeRevisionConflict {
		t.Errorf("failure.code = %v, want the mapped %q", failure["code"], CodeRevisionConflict)
	}
	if failure["retryable"] != false {
		t.Errorf("failure.retryable = %v, want false", failure["retryable"])
	}
	if _, present := failure["retryAfterSeconds"]; present {
		t.Errorf("failure.retryAfterSeconds present with a zero recorded hint")
	}
	// The recorded summary keeps its service-level state code byte-identical
	// (API-008), while failure.code carries the registry code.
	summary := document["summary"].(map[string]any)
	if summary["state"] != "value_version_conflict" {
		t.Errorf("summary.state = %v, want the recorded service code", summary["state"])
	}
}

// TestWriteMutationOutcomeReplayFailureRetryAfter pins the optional
// retryAfterSeconds in the replay failure object when the record carries one.
func TestWriteMutationOutcomeReplayFailureRetryAfter(t *testing.T) {
	handler := newTestHandler()
	result := testMutationResult(http.StatusServiceUnavailable, CodeIdempotencyWaitTimeout, true,
		`{"resourceType":"translation-value","state":"idempotency_wait_timeout"}`)
	result.Record.FailureRetryable = true
	result.Record.FailureRetryAfter = 9
	recorder := httptest.NewRecorder()
	handler.writeMutationOutcome(recorder, translations.OperationPutValue, result)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want the original 503", recorder.Code)
	}
	document := decodeCanonicalBodyAtStatus(t, recorder)
	failure := document["failure"].(map[string]any)
	if failure["retryable"] != true || failure["retryAfterSeconds"] != float64(9) {
		t.Errorf("failure = %v, want retryable with retryAfterSeconds 9", failure)
	}
}

// TestWriteMutationOutcomeBadSummary pins the fail-closed behavior when a
// recorded summary is not parseable canonical JSON: a structured 500 rather
// than a partial envelope.
func TestWriteMutationOutcomeBadSummary(t *testing.T) {
	handler := newTestHandler()
	for _, replayed := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		handler.writeMutationOutcome(recorder, translations.OperationPutKey,
			testMutationResult(http.StatusOK, "", replayed, `{"not canonical"`))
		if recorder.Code != http.StatusInternalServerError {
			t.Errorf("replayed=%v: status = %d, want 500", replayed, recorder.Code)
		}
		if got := recorder.Header().Get("Content-Type"); got != errorMediaType {
			t.Errorf("replayed=%v: Content-Type = %q, want the error media type", replayed, got)
		}
	}
}

// assertReplayHeaders pins the API-008 replay-contract headers.
func assertReplayHeaders(t *testing.T, recorder *httptest.ResponseRecorder, wantReplayed string) {
	t.Helper()
	if got := recorder.Header().Get("Idempotency-Replayed"); got != wantReplayed {
		t.Errorf("Idempotency-Replayed = %q, want %q", got, wantReplayed)
	}
	if got := recorder.Header().Get("Idempotency-Payload-Hash"); got != "abc123" {
		t.Errorf("Idempotency-Payload-Hash = %q, want abc123", got)
	}
	if got := recorder.Header().Get("Idempotency-Expires-At"); got != "2026-03-15T12:00:00.000Z" {
		t.Errorf("Idempotency-Expires-At = %q", got)
	}
}

// TestSetReplayHeaders pins the header triple directly.
func TestSetReplayHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	setReplayHeaders(recorder, true, testMutationResult(http.StatusOK, "", true, testSuccessSummary).Record)
	assertReplayHeaders(t, recorder, "true")
}
