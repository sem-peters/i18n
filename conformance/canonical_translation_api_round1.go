package conformance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// P2-009 round-1 review dispositions (0 PASS / 6 FAIL): this file adds the
// conformance cases the round-1 findings require — wire-response schema
// validation (F1), cursor grant-independence (F2, extends
// grant_independent_filter_validation in canonical_translation_api_suite.go),
// storage-failure 503 mapping (F4), per-operation API-008 wire coverage and
// the missing-Idempotency-Key case (tests minors 2-3), and cursor pagination
// edge cases (tests minor 5).

// ---- Structural wire-schema validation (F1) ----
//
// No JSON-schema validator dependency exists in go.mod, so these helpers
// assert the published schemas' STRUCTURAL constraints directly on live
// responses: closed property sets, required fields, and the bounded
// patterns/lengths of docs/contract/schemas/{common-v1, mutation-result-v1,
// idempotent-replay-v1, error-v1}.schema.json. They are deliberately strict
// about additionalProperties:false — an extra key fails the assertion.

var (
	wireULIDPattern      = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	wireSHA256Pattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	wireTimestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)
	wireOperationPattern = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	wireResourcePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,63}$`)
	wireStatePattern     = regexp.MustCompile(`^.{1,32}$`)
	wireRevisionPattern  = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	wireCodePattern      = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)
	wireFailurePattern   = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)
)

// wireExactKeys asserts the object carries exactly the allowed keys (the
// schemas' additionalProperties:false) and all of the required ones.
func wireExactKeys(t *testing.T, what string, object map[string]any, allowed []string, required []string) {
	t.Helper()
	allowedSet := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		allowedSet[key] = true
	}
	for key := range object {
		if !allowedSet[key] {
			t.Errorf("%s carries additionalProperty %q (closed schema): %v", what, key, object)
		}
	}
	for _, key := range required {
		if _, ok := object[key]; !ok {
			t.Errorf("%s missing required key %q: %v", what, key, object)
		}
	}
}

// wireSummarySchema validates one recorded summary/result object against the
// mutation-result-v1 result / idempotent-replay-v1 summary constraints
// (P2-009 round-1 F1): resourceId ≤ 128, changeCounts carrying exactly the
// seven required common-v1 fields when present, revisionVector carrying
// exactly the three required fields when present (the translation service
// omits it), state ≤ 32, and the closed property set.
func wireSummarySchema(t *testing.T, what string, summary map[string]any, replay bool) {
	t.Helper()
	// The allowed sets mirror the published schemas exactly
	// (additionalProperties:false): mutation-result-v1 result declares secret
	// and receipt but NOT receiptRedacted; idempotent-replay-v1 summary
	// declares receiptRedacted but NOT secret/receipt (round-2 finding C).
	var allowed []string
	if replay {
		allowed = []string{"resourceType", "resourceId", "state", "changeCounts", "revisionVector",
			"secretRedacted", "receiptRedacted", "receiptExpiresAt", "desiredPayloadHash", "changeSetHash"}
	} else {
		allowed = []string{"resourceType", "resourceId", "state", "changeCounts", "revisionVector",
			"secret", "secretRedacted", "receipt", "receiptExpiresAt", "desiredPayloadHash", "changeSetHash"}
	}
	wireExactKeys(t, what, summary, allowed, []string{"resourceType"})

	resourceType, ok := summary["resourceType"].(string)
	if !ok || !wireResourcePattern.MatchString(resourceType) {
		t.Errorf("%s resourceType = %v, want the closed pattern", what, summary["resourceType"])
	}
	if resourceID, ok := summary["resourceId"]; ok {
		text, ok := resourceID.(string)
		if !ok || len(text) < 1 || len(text) > 128 {
			t.Errorf("%s resourceId = %v (%d bytes), want a string of 1..128 bytes (F1a)",
				what, resourceID, len(text))
		}
	}
	if state, ok := summary["state"]; ok {
		text, ok := state.(string)
		if !ok || !wireStatePattern.MatchString(text) {
			t.Errorf("%s state = %v, want a string of 1..32 chars", what, state)
		}
	}
	if counts, ok := summary["changeCounts"]; ok {
		object, ok := counts.(map[string]any)
		if !ok {
			t.Fatalf("%s changeCounts = %v, want an object", what, counts)
		}
		// common-v1 $defs/changeCounts: exactly these seven required fields,
		// additionalProperties:false, each a non-negative safe integer (F1b).
		wireExactKeys(t, what+".changeCounts", object,
			[]string{"createdKeys", "modifiedKeys", "deletedKeys", "createdValues", "modifiedValues", "deletedValues", "missingValues"},
			[]string{"createdKeys", "modifiedKeys", "deletedKeys", "createdValues", "modifiedValues", "deletedValues", "missingValues"})
		for field, value := range object {
			number, ok := value.(float64)
			// Round-2 finding H: the schema types these as integer, so a
			// fractional number (1.5) must fail too, not only negatives.
			if !ok || number < 0 || number > 9007199254740991 || number != math.Trunc(number) {
				t.Errorf("%s changeCounts.%s = %v, want a non-negative safe integer", what, field, value)
			}
		}
	}
	if vector, ok := summary["revisionVector"]; ok {
		object, ok := vector.(map[string]any)
		if !ok {
			t.Fatalf("%s revisionVector = %v, want an object", what, vector)
		}
		// common-v1 $defs/revisionVector: exactly contentRevision,
		// structureRevision, exportStructureHash — valueVersion is an
		// additionalProperty and must never appear (F1c).
		wireExactKeys(t, what+".revisionVector", object,
			[]string{"contentRevision", "structureRevision", "exportStructureHash"},
			[]string{"contentRevision", "structureRevision", "exportStructureHash"})
		for _, field := range []string{"contentRevision", "structureRevision"} {
			text, ok := object[field].(string)
			// Round-2 finding H: common-v1 $defs/revision also declares
			// maxLength:20 on top of the decimal pattern.
			if !ok || !wireRevisionPattern.MatchString(text) || len(text) > 20 {
				t.Errorf("%s revisionVector.%s = %v, want the decimal revision pattern of at most 20 chars", what, field, object[field])
			}
		}
		if hash, ok := object["exportStructureHash"].(string); !ok || !wireSHA256Pattern.MatchString(hash) {
			t.Errorf("%s revisionVector.exportStructureHash = %v, want the sha256 pattern", what, object["exportStructureHash"])
		}
	}
}

// wireIdempotencyBlockSchema validates the mutation-result-v1 idempotency
// block / idempotent-replay-v1 record block patterns.
func wireRecordBlockSchema(t *testing.T, what string, block map[string]any, wantReplayed *bool) {
	t.Helper()
	allowed := []string{"idempotencyKey", "payloadHash", "completedAt", "expiresAt", "jobResultExpiresAt"}
	required := []string{"idempotencyKey", "payloadHash", "completedAt", "expiresAt"}
	if wantReplayed != nil {
		allowed = append(allowed, "replayed")
		required = append(required, "replayed")
	}
	wireExactKeys(t, what, block, allowed, required)
	if key, ok := block["idempotencyKey"].(string); !ok || !wireULIDPattern.MatchString(key) {
		t.Errorf("%s idempotencyKey = %v, want the canonical ULID pattern", what, block["idempotencyKey"])
	}
	if hash, ok := block["payloadHash"].(string); !ok || !wireSHA256Pattern.MatchString(hash) {
		t.Errorf("%s payloadHash = %v, want the sha256 pattern", what, block["payloadHash"])
	}
	for _, field := range []string{"completedAt", "expiresAt"} {
		if text, ok := block[field].(string); !ok || !wireTimestampPattern.MatchString(text) {
			t.Errorf("%s %s = %v, want the millisecond timestamp pattern", what, field, block[field])
		}
	}
	if wantReplayed != nil {
		if replayed, ok := block["replayed"].(bool); !ok || replayed != *wantReplayed {
			t.Errorf("%s replayed = %v, want %v", what, block["replayed"], *wantReplayed)
		}
	}
}

// wireMutationResultSchema validates a live mutation-result-v1 envelope.
func wireMutationResultSchema(t *testing.T, doc map[string]any, wantOperation string) {
	t.Helper()
	wireExactKeys(t, "mutation-result", doc,
		[]string{"schemaVersion", "kind", "operation", "result", "idempotency", "resultExpired"},
		[]string{"schemaVersion", "kind", "operation", "result", "idempotency", "resultExpired"})
	if doc["schemaVersion"] != float64(1) || doc["kind"] != "mutation-result" {
		t.Errorf("mutation-result schemaVersion/kind = %v/%v", doc["schemaVersion"], doc["kind"])
	}
	if operation, ok := doc["operation"].(string); !ok || !wireOperationPattern.MatchString(operation) || operation != wantOperation {
		t.Errorf("mutation-result operation = %v, want %q", doc["operation"], wantOperation)
	}
	if doc["resultExpired"] != false {
		t.Errorf("mutation-result resultExpired = %v, want false", doc["resultExpired"])
	}
	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("mutation-result result = %v, want an object", doc["result"])
	}
	wireSummarySchema(t, "mutation-result.result", result, false)
	block, ok := doc["idempotency"].(map[string]any)
	if !ok {
		t.Fatalf("mutation-result idempotency = %v, want an object", doc["idempotency"])
	}
	falseValue := false
	wireRecordBlockSchema(t, "mutation-result.idempotency", block, &falseValue)
}

// wireReplaySchema validates a live idempotent-replay-v1 envelope.
func wireReplaySchema(t *testing.T, doc map[string]any, wantOperation string, wantOriginalStatus int) {
	t.Helper()
	wireExactKeys(t, "idempotent-replay", doc,
		[]string{"schemaVersion", "kind", "operation", "originalStatus", "summary", "record", "resultExpired", "failure"},
		[]string{"schemaVersion", "kind", "operation", "originalStatus", "summary", "record", "resultExpired"})
	if doc["schemaVersion"] != float64(1) || doc["kind"] != "idempotent-replay" {
		t.Errorf("idempotent-replay schemaVersion/kind = %v/%v", doc["schemaVersion"], doc["kind"])
	}
	if operation, ok := doc["operation"].(string); !ok || operation != wantOperation {
		t.Errorf("idempotent-replay operation = %v, want %q", doc["operation"], wantOperation)
	}
	if status, ok := doc["originalStatus"].(float64); !ok || int(status) != wantOriginalStatus || status < 100 || status > 599 {
		t.Errorf("idempotent-replay originalStatus = %v, want %d", doc["originalStatus"], wantOriginalStatus)
	}
	if doc["resultExpired"] != false {
		t.Errorf("idempotent-replay resultExpired = %v, want false", doc["resultExpired"])
	}
	summary, ok := doc["summary"].(map[string]any)
	if !ok {
		t.Fatalf("idempotent-replay summary = %v, want an object", doc["summary"])
	}
	wireSummarySchema(t, "idempotent-replay.summary", summary, true)
	record, ok := doc["record"].(map[string]any)
	if !ok {
		t.Fatalf("idempotent-replay record = %v, want an object", doc["record"])
	}
	wireRecordBlockSchema(t, "idempotent-replay.record", record, nil)
	// failure is required iff originalStatus >= 400 (the replay contract).
	failure, hasFailure := doc["failure"]
	if wantOriginalStatus >= 400 && !hasFailure {
		t.Errorf("idempotent-replay of status %d missing the required failure block", wantOriginalStatus)
	}
	if hasFailure {
		object, ok := failure.(map[string]any)
		if !ok {
			t.Fatalf("idempotent-replay failure = %v, want an object", failure)
		}
		wireExactKeys(t, "idempotent-replay.failure", object,
			[]string{"code", "retryable", "retryAfterSeconds"}, []string{"code", "retryable"})
		if code, ok := object["code"].(string); !ok || !wireFailurePattern.MatchString(code) {
			t.Errorf("failure.code = %v, want the registered code pattern", object["code"])
		}
		if _, ok := object["retryable"].(bool); !ok {
			t.Errorf("failure.retryable = %v, want a boolean", object["retryable"])
		}
	}
}

// wireErrorSchema validates a live error-v1 envelope (closed property sets,
// bounded patterns, details items as {field, reason, message} objects).
func wireErrorSchema(t *testing.T, raw []byte) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("error envelope is not a JSON object: %v", err)
	}
	wireExactKeys(t, "error-v1", doc, []string{"schemaVersion", "kind", "error"}, []string{"schemaVersion", "kind", "error"})
	if doc["schemaVersion"] != float64(1) || doc["kind"] != "error" {
		t.Errorf("error-v1 schemaVersion/kind = %v/%v", doc["schemaVersion"], doc["kind"])
	}
	inner, ok := doc["error"].(map[string]any)
	if !ok {
		t.Fatalf("error-v1 error = %v, want an object", doc["error"])
	}
	wireExactKeys(t, "error-v1.error", inner,
		[]string{"status", "code", "message", "requestId", "retryable", "retryAfterSeconds", "details"},
		[]string{"status", "code", "message", "requestId", "retryable", "details"})
	if status, ok := inner["status"].(float64); !ok || status < 100 || status > 599 {
		t.Errorf("error-v1 status = %v, want 100..599", inner["status"])
	}
	if code, ok := inner["code"].(string); !ok || !wireCodePattern.MatchString(code) {
		t.Errorf("error-v1 code = %v, want the registered pattern", inner["code"])
	}
	if message, ok := inner["message"].(string); !ok || len(message) < 1 || len(message) > 512 {
		t.Errorf("error-v1 message = %v, want 1..512 chars", inner["message"])
	}
	if requestID, ok := inner["requestId"].(string); !ok || !wireULIDPattern.MatchString(requestID) {
		t.Errorf("error-v1 requestId = %v, want the ULID pattern", inner["requestId"])
	}
	if _, ok := inner["retryable"].(bool); !ok {
		t.Errorf("error-v1 retryable = %v, want a boolean", inner["retryable"])
	}
	// Round-2 finding H: retryAfterSeconds is optional but when present the
	// schema bounds it to an integer in 0..3600.
	if raw, present := inner["retryAfterSeconds"]; present {
		seconds, ok := raw.(float64)
		if !ok || seconds != math.Trunc(seconds) || seconds < 0 || seconds > 3600 {
			t.Errorf("error-v1 retryAfterSeconds = %v, want an integer in 0..3600", raw)
		}
	}
	details, ok := inner["details"].([]any)
	if !ok {
		t.Fatalf("error-v1 details = %v, want an array", inner["details"])
	}
	if len(details) > 100 {
		t.Errorf("error-v1 details has %d items, want ≤ 100", len(details))
	}
	for _, item := range details {
		object, ok := item.(map[string]any)
		if !ok {
			t.Errorf("error-v1 details item = %v, want a {field, reason, message} object (ux minor 1)", item)
			continue
		}
		wireExactKeys(t, "error-v1.details[]", object, []string{"field", "reason", "message"}, []string{"field", "reason", "message"})
		// Round-2 finding H: the items schema bounds field to 512 chars,
		// reason to the registered-code pattern, and message to 1..512.
		if field, ok := object["field"].(string); !ok || len(field) > 512 {
			t.Errorf("error-v1 details[].field = %v, want a string of at most 512 chars", object["field"])
		}
		if reason, ok := object["reason"].(string); !ok || !wireCodePattern.MatchString(reason) {
			t.Errorf("error-v1 details[].reason = %v, want the registered pattern", object["reason"])
		}
		if message, ok := object["message"].(string); !ok || len(message) < 1 || len(message) > 512 {
			t.Errorf("error-v1 details[].message = %v, want 1..512 chars", object["message"])
		}
	}
}

// canonicalWireSchemaConformance proves every live wire response shape
// validates against the published schemas' structural constraints (P2-009
// round-1 F1, verification 5): the mutation-result-v1 first-execution
// envelope, the idempotent-replay-v1 replay envelope (success and recorded
// failure), the error-v1 envelope, and the read resources — including a
// maximally long key whose slash-joined resourceId exceeds 128 bytes and must
// collapse to the bounded compact form (F1a).
func canonicalWireSchemaConformance(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// First-execution success envelope (putTranslationKey carries the
	// createdKeys changeCounts object — all seven required fields).
	keyRecorder := doRequest(t, handler, http.MethodPut, keyPath(app, "dev", "app", "schema.key"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(fixture.nextKey(t, ctx))))
	if keyRecorder.Code != http.StatusOK {
		t.Fatalf("PUT key status = %d (body %s)", keyRecorder.Code, keyRecorder.Body.String())
	}
	keyDoc := decodeCanonical(t, keyRecorder)
	wireMutationResultSchema(t, keyDoc, translations.OperationPutKey)
	// The created key reports createdKeys:1 with the other six fields zero.
	result := keyDoc["result"].(map[string]any)
	counts := result["changeCounts"].(map[string]any)
	if counts["createdKeys"] != float64(1) || counts["deletedValues"] != float64(0) {
		t.Errorf("PUT key changeCounts = %v, want createdKeys 1 with zeroed unused fields", counts)
	}

	// Replay envelope of that success.
	replayRecorder := doRequest(t, handler, http.MethodPut, keyPath(app, "dev", "app", "schema.key"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(keyDoc["idempotency"].(map[string]any)["idempotencyKey"].(string))))
	if replayRecorder.Code != http.StatusOK {
		t.Fatalf("PUT key replay status = %d (body %s)", replayRecorder.Code, replayRecorder.Body.String())
	}
	wireReplaySchema(t, decodeCanonical(t, replayRecorder), translations.OperationPutKey, http.StatusOK)

	// Recorded-failure first execution + replay (deleteTranslationKey on a
	// missing key records a 404).
	missingKey := fixture.nextKey(t, ctx)
	failRecorder := doRequest(t, handler, http.MethodDelete, keyPath(app, "dev", "app", "schema.missing"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(missingKey)))
	requireAPIError(t, failRecorder, http.StatusNotFound, "resource_not_found")
	wireErrorSchema(t, failRecorder.Body.Bytes())
	failReplay := doRequest(t, handler, http.MethodDelete, keyPath(app, "dev", "app", "schema.missing"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(missingKey)))
	if failReplay.Code != http.StatusNotFound {
		t.Fatalf("delete-missing replay status = %d, want the recorded 404", failReplay.Code)
	}
	wireReplaySchema(t, decodeCanonical(t, failReplay), translations.OperationDeleteKey, http.StatusNotFound)

	// Error envelope of a pre-record rejection (malformed body).
	badBody := putValue(t, handler, secret, app, "dev", "app", "schema.key", "en", `{"value":`, fixture.nextKey(t, ctx))
	requireAPIError(t, badBody, http.StatusBadRequest, "invalid_json")
	wireErrorSchema(t, badBody.Body.Bytes())

	// F1a: a maximally long valid key (255 chars) makes the slash-joined
	// resourceId far exceed 128 bytes; the recorded summary must carry the
	// bounded compact form on BOTH the first execution and the replay.
	longKey := strings.Repeat("k", 255)
	longRecorder := putValue(t, handler, secret, app, "dev", "app", longKey, "en",
		valueBodyJSON(t, "v", nil), fixture.nextKey(t, ctx))
	if longRecorder.Code != http.StatusOK {
		t.Fatalf("long-key PUT status = %d (body %s)", longRecorder.Code, longRecorder.Body.String())
	}
	longDoc := decodeCanonical(t, longRecorder)
	wireMutationResultSchema(t, longDoc, translations.OperationPutValue)
	longResult := longDoc["result"].(map[string]any)
	resourceID := longResult["resourceId"].(string)
	if len(resourceID) > 128 {
		t.Errorf("long-key resourceId is %d bytes, want ≤ 128 (F1a)", len(resourceID))
	}
	if strings.Contains(resourceID, longKey) {
		t.Errorf("long-key resourceId %q embeds the full key; want the compact bounded form", resourceID)
	}
	// The replay carries the identical bounded resourceId (byte-identical
	// recorded summary).
	longReplay := putValue(t, handler, secret, app, "dev", "app", longKey, "en",
		valueBodyJSON(t, "v", nil), longDoc["idempotency"].(map[string]any)["idempotencyKey"].(string))
	wireReplaySchema(t, decodeCanonical(t, longReplay), translations.OperationPutValue, http.StatusOK)
	replaySummary := decodeCanonical(t, longReplay)["summary"].(map[string]any)
	if replaySummary["resourceId"] != resourceID {
		t.Errorf("replay resourceId = %v, want the identical recorded %q", replaySummary["resourceId"], resourceID)
	}

	// Read resources validate against their OpenAPI component shapes.
	valueRecorder := getValue(t, handler, secret, app, "dev", "app", "schema.key", "en")
	valueDoc := decodeCanonical(t, valueRecorder)
	wireExactKeys(t, "translation-value", valueDoc,
		[]string{"schemaVersion", "kind", "applicationSlug", "environmentSlug", "namespaceSlug", "translationKey", "locale", "value", "valueRevision"},
		[]string{"schemaVersion", "kind", "applicationSlug", "environmentSlug", "namespaceSlug", "translationKey", "locale", "value", "valueRevision"})
	if valueDoc["kind"] != "translation-value" || valueDoc["valueRevision"] != "0" || valueDoc["value"] != nil {
		t.Errorf("missing value read = %v, want kind translation-value, value null, valueRevision 0", valueDoc)
	}
	// Round-2 finding H: the GET key success resource is closed-set validated
	// against the TranslationKey OpenAPI component too (it was previously
	// unasserted).
	keyReadRecorder := doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "schema.key"), "", bearerAuth(secret))
	if keyReadRecorder.Code != http.StatusOK {
		t.Fatalf("GET key status = %d (body %s)", keyReadRecorder.Code, keyReadRecorder.Body.String())
	}
	keyReadDoc := decodeCanonical(t, keyReadRecorder)
	wireExactKeys(t, "translation-key", keyReadDoc,
		[]string{"schemaVersion", "kind", "applicationSlug", "environmentSlug", "namespaceSlug", "translationKey", "present"},
		[]string{"schemaVersion", "kind", "applicationSlug", "environmentSlug", "namespaceSlug", "translationKey", "present"})
	if keyReadDoc["schemaVersion"] != float64(1) || keyReadDoc["kind"] != "translation-key" || keyReadDoc["present"] != true {
		t.Errorf("key read = %v, want schemaVersion 1, kind translation-key, present true", keyReadDoc)
	}
	if keyReadDoc["translationKey"] != "schema.key" || keyReadDoc["applicationSlug"] != app ||
		keyReadDoc["environmentSlug"] != "dev" || keyReadDoc["namespaceSlug"] != "app" {
		t.Errorf("key read identity = %v, want the requested resource identity", keyReadDoc)
	}
	pageRecorder := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app"), "", bearerAuth(secret))
	pageDoc := decodeCanonical(t, pageRecorder)
	wireExactKeys(t, "translation-cell-page", pageDoc,
		[]string{"schemaVersion", "kind", "items", "nextCursor"},
		[]string{"schemaVersion", "kind", "items", "nextCursor"})
	items, ok := pageDoc["items"].([]any)
	if !ok {
		t.Fatalf("cell page items = %v, want an array", pageDoc["items"])
	}
	for _, item := range items {
		cell, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("cell = %v, want an object", item)
		}
		wireExactKeys(t, "translation-cell", cell,
			[]string{"namespaceSlug", "translationKey", "locale", "value", "valueRevision"},
			[]string{"namespaceSlug", "translationKey", "locale", "value", "valueRevision"})
	}
}

// canonicalStorageUnavailable503 proves the platform's storage-failure wire
// contract end to end (P2-009 round-1 F4, verification 7): with the database
// handle closed mid-case, a request answers 503 database_unavailable with
// retryable:true and a Retry-After hint — never a 500 internal_error and never
// a credential failure. The handler's own mapError ordering (service-wrapped
// storage sentinels checked before the service-code branch) is pinned
// precisely by the package unit test TestMapError; this case pins the wire
// contract whatever layer responds first (the reqscope infrastructure mapping
// per ADR-0035 and the handler mapping per ADR-0026 D2 agree on the shape).
func canonicalStorageUnavailable503(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Sanity: the surface works before the failure.
	before := getValue(t, handler, secret, app, "dev", "app", "k", "en")
	if before.Code != http.StatusOK {
		t.Fatalf("pre-failure GET status = %d (body %s)", before.Code, before.Body.String())
	}

	// Fault injection: close the database handle. Every subsequent storage
	// read fails; the first layer to respond maps the failure per ADR-0026 D2.
	if err := ctx.DB.Close(); err != nil {
		t.Fatalf("close DB: %v", err)
	}

	recorder := getValue(t, handler, secret, app, "dev", "app", "k", "en")
	envelope := requireAPIError(t, recorder, http.StatusServiceUnavailable, "database_unavailable")
	if !envelope.Error.Retryable {
		t.Errorf("storage-failure retryable = false, want true (ADR-0026 D2)")
	}
	if retryAfter := recorder.Header().Get("Retry-After"); retryAfter == "" {
		t.Errorf("storage-failure response missing the Retry-After hint")
	}
	if envelope.Error.RetryAfterSeconds <= 0 {
		t.Errorf("storage-failure retryAfterSeconds = %d, want a positive hint", envelope.Error.RetryAfterSeconds)
	}
	wireErrorSchema(t, recorder.Body.Bytes())

	// A mutation under the same failure answers the same retryable 503 and
	// writes nothing (the idempotency record cannot be written either).
	mutation := putValue(t, handler, secret, app, "dev", "app", "k", "en",
		valueBodyJSON(t, "v", nil), fixture.nextKey(t, ctx))
	requireAPIError(t, mutation, http.StatusServiceUnavailable, "database_unavailable")
	if retryAfter := mutation.Header().Get("Retry-After"); retryAfter == "" {
		t.Errorf("storage-failure mutation missing the Retry-After hint")
	}
}

// canonicalMutationIdempotencyAllOperations extends the API-008 wire coverage
// beyond putTranslationValue (P2-009 round-1 tests minor 2): every mutation
// operation single-flights and replays its recorded outcome, returns 409 for
// the same key with a different payload, and rejects a missing
// Idempotency-Key header with 400 invalid_idempotency_key (tests minor 3).
func canonicalMutationIdempotencyAllOperations(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a key and a value for the delete operations.
	if recorder := doRequest(t, handler, http.MethodPut, keyPath(app, "dev", "app", "ops.key"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(fixture.nextKey(t, ctx)))); recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT key status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder := putValue(t, handler, secret, app, "dev", "app", "ops.key", "en",
		valueBodyJSON(t, "v", nil), fixture.nextKey(t, ctx)); recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT value status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	operations := []struct {
		name         string
		operation    string
		method       string
		path         string
		body         string
		mismatchPath string
		mismatchBody string
	}{
		{"putTranslationKey", translations.OperationPutKey, http.MethodPut,
			keyPath(app, "dev", "app", "ops.newkey"), "",
			keyPath(app, "dev", "app", "ops.otherkey"), ""},
		{"putTranslationValue", translations.OperationPutValue, http.MethodPut,
			valuePath(app, "dev", "app", "ops.key", "de"), valueBodyJSON(t, "de-value", nil),
			valuePath(app, "dev", "app", "ops.key", "de"), valueBodyJSON(t, "different", nil)},
		{"deleteTranslationValue", translations.OperationDeleteValue, http.MethodDelete,
			valuePath(app, "dev", "app", "ops.key", "en"), "",
			valuePath(app, "dev", "app", "ops.key", "de"), ""},
		{"deleteTranslationKey", translations.OperationDeleteKey, http.MethodDelete,
			keyPath(app, "dev", "app", "ops.key"), "",
			keyPath(app, "dev", "app", "ops.otherkey"), ""},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			key := fixture.nextKey(t, ctx)
			headers := mergeHeaders(bearerAuth(secret), withIdempotencyKey(key))

			first := doRequest(t, handler, operation.method, operation.path, operation.body, headers)
			if first.Code != http.StatusOK {
				t.Fatalf("first %s status = %d (body %s)", operation.name, first.Code, first.Body.String())
			}
			if first.Header().Get("Idempotency-Replayed") != "false" {
				t.Errorf("first %s Idempotency-Replayed = %q, want false", operation.name, first.Header().Get("Idempotency-Replayed"))
			}
			wireMutationResultSchema(t, decodeCanonical(t, first), operation.operation)

			// Same key + same payload replays the recorded outcome.
			replayed := doRequest(t, handler, operation.method, operation.path, operation.body, headers)
			if replayed.Code != first.Code {
				t.Errorf("replay %s status = %d, want the original %d", operation.name, replayed.Code, first.Code)
			}
			if replayed.Header().Get("Idempotency-Replayed") != "true" {
				t.Errorf("replay %s Idempotency-Replayed = %q, want true", operation.name, replayed.Header().Get("Idempotency-Replayed"))
			}
			wireReplaySchema(t, decodeCanonical(t, replayed), operation.operation, first.Code)

			// Same key + different payload (body or target) → 409
			// idempotency_payload_mismatch — a pre-record rejection: error
			// envelope, no replay headers.
			mismatch := doRequest(t, handler, operation.method, operation.mismatchPath, operation.mismatchBody, headers)
			requireAPIError(t, mismatch, http.StatusConflict, "idempotency_payload_mismatch")
			if mismatch.Header().Get("Idempotency-Replayed") != "" {
				t.Errorf("mismatch %s carried Idempotency-Replayed %q; pre-record rejections carry none",
					operation.name, mismatch.Header().Get("Idempotency-Replayed"))
			}
		})
	}

	// Tests minor 3: a missing Idempotency-Key header on every mutation is a
	// 400 invalid_idempotency_key (a pre-record rejection, no replay headers),
	// with the message covering the absent header (ux minor 6).
	mutations := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPut, keyPath(app, "dev", "app", "ops.nokey"), ""},
		{http.MethodPut, valuePath(app, "dev", "app", "ops.key", "en"), valueBodyJSON(t, "v", nil)},
		{http.MethodDelete, valuePath(app, "dev", "app", "ops.key", "en"), ""},
		{http.MethodDelete, keyPath(app, "dev", "app", "ops.key"), ""},
	}
	for _, mutation := range mutations {
		recorder := doRequest(t, handler, mutation.method, mutation.path, mutation.body, bearerAuth(secret))
		envelope := requireAPIError(t, recorder, http.StatusBadRequest, "invalid_idempotency_key")
		if !strings.Contains(envelope.Error.Message, "required") {
			t.Errorf("missing-key message = %q, want it to cover the absent header (ux minor 6)", envelope.Error.Message)
		}
		if recorder.Header().Get("Idempotency-Replayed") != "" {
			t.Errorf("missing-key response carried Idempotency-Replayed; pre-record rejections carry none")
		}
	}
}

// canonicalCursorPaginationEdges covers the cursor pagination gaps (P2-009
// round-1 tests minor 5): a cursor presented against a different filter is a
// 400 fingerprint mismatch, filters compose with pagination, and
// multi-namespace pages order deterministically by (namespace, key, locale).
func canonicalCursorPaginationEdges(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed two namespaces with interleaved keys.
	for _, seed := range []struct{ ns, key, locale string }{
		{"app", "b.key", "en"}, {"app", "a.key", "en"}, {"admin", "a.key", "en"}, {"admin", "b.key", "de"},
	} {
		if recorder := putValue(t, handler, secret, app, "dev", seed.ns, seed.key, seed.locale,
			valueBodyJSON(t, "v-"+seed.ns+"-"+seed.key, nil), fixture.nextKey(t, ctx)); recorder.Code != http.StatusOK {
			t.Fatalf("seed %s/%s status = %d (body %s)", seed.ns, seed.key, recorder.Code, recorder.Body.String())
		}
	}

	// Multi-namespace deterministic order: (namespace, key, locale) ascending.
	// The list returns the full grid — one cell per (namespace, present key,
	// application locale), with missing cells encoded value=null — so each
	// seeded key contributes both locale cells.
	var seen []string
	for _, ns := range []string{"admin", "app"} {
		recorder := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", ns)+"?limit=100", "", bearerAuth(secret))
		if recorder.Code != http.StatusOK {
			t.Fatalf("list %s status = %d (body %s)", ns, recorder.Code, recorder.Body.String())
		}
		doc := decodeCanonical(t, recorder)
		for _, item := range doc["items"].([]any) {
			cell := item.(map[string]any)
			seen = append(seen, fmt.Sprintf("%s/%s/%s", cell["namespaceSlug"], cell["translationKey"], cell["locale"]))
		}
	}
	want := []string{
		"admin/a.key/de", "admin/a.key/en", "admin/b.key/de", "admin/b.key/en",
		"app/a.key/de", "app/a.key/en", "app/b.key/de", "app/b.key/en",
	}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("multi-namespace order = %v, want %v (deterministic (namespace, key, locale) ascending)", seen, want)
	}

	// Filters compose with pagination: a locale + valueState filter narrows
	// the page set to present non-empty cells and the walk stays consistent.
	filtered := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "admin")+"?locale=de&valueState=nonempty&limit=1", "", bearerAuth(secret))
	if filtered.Code != http.StatusOK {
		t.Fatalf("filtered list status = %d (body %s)", filtered.Code, filtered.Body.String())
	}
	filteredDoc := decodeCanonical(t, filtered)
	items := filteredDoc["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("filtered page has %d items, want 1", len(items))
	}
	cell := items[0].(map[string]any)
	if cell["locale"] != "de" || cell["translationKey"] != "b.key" || cell["value"] != "v-admin-b.key" {
		t.Errorf("filtered cell = %v, want the present non-empty de b.key cell", cell)
	}

	// Fingerprint mismatch: a cursor minted for one filter presented against
	// another is a 400 (grant-independent — see grant_independent_filter_validation).
	pageOne := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app")+"?limit=1", "", bearerAuth(secret))
	pageOneDoc := decodeCanonical(t, pageOne)
	cursor, ok := pageOneDoc["nextCursor"].(string)
	if !ok || cursor == "" {
		t.Fatalf("page one nextCursor = %v, want an opaque cursor", pageOneDoc["nextCursor"])
	}
	// Present the app-namespace cursor against the admin namespace (different
	// filter fingerprint) — a 400 validation_failed.
	wrongScope := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "admin")+"?limit=1&cursor="+cursor, "", bearerAuth(secret))
	requireAPIError(t, wrongScope, http.StatusBadRequest, "validation_failed")

	// The cursor's own query continues correctly.
	pageTwo := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app")+"?limit=1&cursor="+cursor, "", bearerAuth(secret))
	if pageTwo.Code != http.StatusOK {
		t.Fatalf("page two status = %d (body %s)", pageTwo.Code, pageTwo.Body.String())
	}
	pageTwoDoc := decodeCanonical(t, pageTwo)
	first := pageOneDoc["items"].([]any)[0].(map[string]any)
	second := pageTwoDoc["items"].([]any)[0].(map[string]any)
	if first["translationKey"] == second["translationKey"] && first["locale"] == second["locale"] {
		t.Errorf("page two repeated page one's cell: %v then %v", first, second)
	}

	// A hand-minted well-formed cursor with a wrong fingerprint is a 400 for
	// the authorized caller too (the fingerprint binding is not a capability).
	forged := base64.RawURLEncoding.EncodeToString([]byte(
		`{"namespace":"app","key":"a.key","locale":"en","fingerprint":"0000000000000000"}`))
	forgedRecorder := doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app")+"?cursor="+forged, "", bearerAuth(secret))
	requireAPIError(t, forgedRecorder, http.StatusBadRequest, "validation_failed")
}
