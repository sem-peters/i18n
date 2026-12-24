package conformance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// CanonicalTranslationAPISuite is the executable mapping for
// `make conformance SUITE=canonical_translation_api` (implementation plan
// P2-009, REQ API-001, API-006, API-008, AUTH-003). It runs the canonical
// REST translation endpoints — the internal/api/translationapi Handler
// mounting the P2-007/P2-008 internal/translations service behind the P2-005
// reqscope fail-closed middleware — over real HTTP requests against the real
// production migrations, real credentials (session cookie and API-key
// bearer), real grants, and the real P2-001 engine and API-008 idempotency
// primitive on every selected backend leg.
//
// Per the P2-009 plan text the suite claims: canonical requests/responses and
// structured errors match the contract; action-specific authorization
// (content.read vs content.write) is enforced and no translation value
// content is exposed to write-only callers; and API-008 write idempotency
// uses ULID keys scoped by subject+operation+application with the canonical
// payload hash — single-flighting the same key/payload then replaying the
// original status/result summary, returning 409 for the same key with a
// different payload, looking up completed records before stale value-revision
// checks, and returning 410 without writes for expired keys. It claims NO
// cmd/server mounting (P2-014), NO CSRF enforcement (the production
// composition root wraps cookie-authenticated mutations with
// identity.Handler.RequireCSRF per ADR-0035 section 7; this suite exercises
// mutations through API-key bearer credentials), and NO snapshot ETag /
// revision-vector export behavior (P3-001).
func CanonicalTranslationAPISuite() Suite {
	return Suite{
		Name: "canonical_translation_api",
		Cases: []Case{
			{Name: "canonical_crud_lifecycle", Requirements: []string{"API-001", "DOM-007", "DOM-008", "DOM-009"}, Run: canonicalCRUDLifecycle},
			{Name: "structured_error_envelope", Requirements: []string{"API-001", "API-006"}, Run: canonicalStructuredErrorEnvelope},
			{Name: "action_specific_authorization", Requirements: []string{"AUTH-003"}, Run: canonicalActionSpecificAuthorization},
			{Name: "write_only_no_value_exposure", Requirements: []string{"AUTH-003", "DOM-008"}, Run: canonicalWriteOnlyNoValueExposure},
			{Name: "concurrent_same_key_single_flight", Requirements: []string{"API-008"}, Run: canonicalConcurrentSameKey},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: canonicalPayloadMismatch},
			{Name: "stale_revision_replay_ordering", Requirements: []string{"API-008", "DOM-011"}, Run: canonicalStaleRevisionReplayOrdering},
			{Name: "expiry_410", Requirements: []string{"API-008"}, Run: canonicalExpiry},
			{Name: "conflict_409_recorded_and_replay", Requirements: []string{"RT-001", "API-008"}, Run: canonicalConflictRecordedAndReplay},
			{Name: "mutation_result_envelope_shape", Requirements: []string{"API-008", "API-001"}, Run: canonicalMutationResultEnvelopeShape},
			{Name: "idempotency_scope_isolation", Requirements: []string{"API-008"}, Run: canonicalIdempotencyScopeIsolation},
			{Name: "cursor_pagination", Requirements: []string{"API-001", "DOM-012"}, Run: canonicalCursorPagination},
			{Name: "anti_enumeration_read_shaping", Requirements: []string{"AUTH-009"}, Run: canonicalAntiEnumerationReadShaping},
			{Name: "grant_independent_filter_validation", Requirements: []string{"API-001", "API-006", "AUTH-003"}, Run: canonicalGrantIndependentFilterValidation},
			{Name: "openapi_contract", Requirements: []string{"API-001"}, Run: canonicalOpenAPIContract},
			// P2-009 round-1 review dispositions (0 PASS / 6 FAIL).
			{Name: "wire_schema_conformance", Requirements: []string{"API-001", "API-006", "API-008"}, Run: canonicalWireSchemaConformance},
			{Name: "storage_unavailable_503", Requirements: []string{"API-001", "API-006"}, Run: canonicalStorageUnavailable503},
			{Name: "mutation_idempotency_all_operations", Requirements: []string{"API-008"}, Run: canonicalMutationIdempotencyAllOperations},
			{Name: "cursor_pagination_edges", Requirements: []string{"API-001", "DOM-012"}, Run: canonicalCursorPaginationEdges},
		},
	}
}

// ---- path + body helpers ----

func keyPath(app, env, ns, key string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/namespaces/" + ns + "/keys/" + key
}

func valuePath(app, env, ns, key, locale string) string {
	return keyPath(app, env, ns, key) + "/values/" + locale
}

func keysPath(app, env, ns string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/namespaces/" + ns + "/keys"
}

// valueBodyJSON renders the canonical single-value write body.
func valueBodyJSON(t *testing.T, value string, baseVersion *int64) string {
	t.Helper()
	document := map[string]any{"value": value}
	if baseVersion != nil {
		document["baseVersion"] = *baseVersion
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal value body: %v", err)
	}
	return string(raw)
}

// setupApp creates an application with the standard structure.
func (f *p2_009Fixture) setupApp(t *testing.T, appSlug string) domain.Application {
	t.Helper()
	application := f.createApplication(t, appSlug)
	f.buildStructure(t, application.ID)
	return application
}

// addAPIKey creates one API key on an existing application holding the given
// scopes and returns its raw secret.
func (f *p2_009Fixture) addAPIKey(t *testing.T, application domain.Application, scopes ...domain.Scope) string {
	t.Helper()
	keyID, secret := f.createAPIKey(t, application.ID, "suite")
	f.grantAPIKeyAll(t, application.ID, keyID, scopes...)
	return secret
}

// setupAPIKey creates an application with the standard structure and one API
// key holding the given scopes, returning the application and the raw secret.
func (f *p2_009Fixture) setupAPIKey(t *testing.T, appSlug string, scopes ...domain.Scope) (domain.Application, string) {
	t.Helper()
	application := f.setupApp(t, appSlug)
	return application, f.addAPIKey(t, application, scopes...)
}

// putValue executes one PUT value request and returns the recorder.
func putValue(t *testing.T, handler http.Handler, secret, app, env, ns, key, locale, body, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, handler, http.MethodPut, valuePath(app, env, ns, key, locale), body,
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(idemKey)))
}

// getValue executes one GET value request and returns the recorder.
func getValue(t *testing.T, handler http.Handler, secret, app, env, ns, key, locale string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, handler, http.MethodGet, valuePath(app, env, ns, key, locale), "", bearerAuth(secret))
}

// int64Ptr returns a pointer to one int64 literal.
func int64Ptr(value int64) *int64 { return &value }

// ---- cases ----

// canonicalCRUDLifecycle proves the canonical request/response shapes for the
// full environment-local CRUD surface over HTTP: key presence and value
// writes return the mutation-result envelope, reads return canonical
// translation resources with the missing-versus-empty distinction (DOM-009),
// the cell listing returns a canonical page, and deletes return the
// mutation-result envelope.
func canonicalCRUDLifecycle(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Create key presence.
	recorder := doRequest(t, handler, http.MethodPut, keyPath(app, "dev", "app", "hello.world"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(fixture.nextKey(t, ctx))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT key status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	assertMutationResult(t, recorder, translations.OperationPutKey, false)

	// Read key presence back.
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "hello.world"), "", bearerAuth(secret))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET key status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	keyDoc := decodeCanonical(t, recorder)
	if keyDoc["kind"] != "translation-key" || keyDoc["present"] != true || keyDoc["translationKey"] != "hello.world" {
		t.Errorf("GET key body = %v, want translation-key present", keyDoc)
	}

	// A missing value reads as value=null with valueRevision "0" (DOM-009).
	recorder = getValue(t, handler, secret, app, "dev", "app", "hello.world", "en")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET missing value status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	missingDoc := decodeCanonical(t, recorder)
	if missingDoc["value"] != nil || missingDoc["valueRevision"] != "0" {
		t.Errorf("GET missing value = %v, want value=null valueRevision=0", missingDoc)
	}

	// Write an exact value (bytes preserved) and read it back.
	recorder = putValue(t, handler, secret, app, "dev", "app", "hello.world", "en",
		valueBodyJSON(t, "  Hello\nWorld  ", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT value status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	assertMutationResult(t, recorder, translations.OperationPutValue, false)

	recorder = getValue(t, handler, secret, app, "dev", "app", "hello.world", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "  Hello\nWorld  " || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET value = %v, want exact bytes at version 1", valueDoc)
	}

	// A present empty string is distinct from missing (DOM-009).
	recorder = putValue(t, handler, secret, app, "dev", "app", "hello.world", "de",
		valueBodyJSON(t, "", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT empty value status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getValue(t, handler, secret, app, "dev", "app", "hello.world", "de")
	emptyDoc := decodeCanonical(t, recorder)
	if emptyDoc["value"] != "" || emptyDoc["valueRevision"] != "1" {
		t.Errorf("GET empty value = %v, want present empty string at version 1", emptyDoc)
	}

	// The cell listing returns a canonical page containing both cells.
	recorder = doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app"), "", bearerAuth(secret))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET list status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	pageDoc := decodeCanonical(t, recorder)
	if pageDoc["kind"] != "translation-cell-page" {
		t.Fatalf("GET list kind = %v, want translation-cell-page", pageDoc["kind"])
	}
	items, ok := pageDoc["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("GET list items = %v, want 2 cells (en + de)", pageDoc["items"])
	}

	// Delete the value: it returns to missing while key presence remains.
	recorder = doRequest(t, handler, http.MethodDelete, valuePath(app, "dev", "app", "hello.world", "de"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(fixture.nextKey(t, ctx))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("DELETE value status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getValue(t, handler, secret, app, "dev", "app", "hello.world", "de")
	afterDelete := decodeCanonical(t, recorder)
	if afterDelete["value"] != nil || afterDelete["valueRevision"] != "0" {
		t.Errorf("GET value after delete = %v, want missing", afterDelete)
	}

	// Delete the key: presence and its values are removed (DOM-010).
	recorder = doRequest(t, handler, http.MethodDelete, keyPath(app, "dev", "app", "hello.world"), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(fixture.nextKey(t, ctx))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("DELETE key status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "hello.world"), "", bearerAuth(secret))
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")
}

// canonicalStructuredErrorEnvelope proves the structured error contract
// (API-001, API-006): every rejection uses the error-v1 envelope with the
// registered code, a server ULID requestId, retryable, and an empty details
// array; malformed JSON, unknown body fields, and invalid path parameters are
// 400; a missing key is 404; and a missing credential is 401.
func canonicalStructuredErrorEnvelope(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Malformed JSON body → 400 invalid_json.
	recorder := putValue(t, handler, secret, app, "dev", "app", "k", "en", `{"value":`, fixture.nextKey(t, ctx))
	envelope := requireAPIError(t, recorder, http.StatusBadRequest, "invalid_json")
	assertErrorEnvelopeShape(t, envelope, recorder)

	// Unknown body field → 400 validation_failed (closed schema, API-006).
	recorder = putValue(t, handler, secret, app, "dev", "app", "k", "en",
		`{"value":"x","bogus":1}`, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Duplicate body field → 400 (canonical strict parse rejects duplicates).
	recorder = putValue(t, handler, secret, app, "dev", "app", "k", "en",
		`{"value":"x","value":"y"}`, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "invalid_json")

	// Invalid translation key in the path → 400 validation_failed
	// (grant-independent: the caller holds full grants).
	recorder = putValue(t, handler, secret, app, "dev", "app", "Invalid_Key!", "en",
		valueBodyJSON(t, "x", nil), fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Missing key read → 404 resource_not_found.
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "no.such.key"), "", bearerAuth(secret))
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")

	// Missing credential → 401 authentication_required.
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "hello.world"), "", nil)
	requireAPIError(t, recorder, http.StatusUnauthorized, "authentication_required")

	// An invalid idempotency key → 400 invalid_idempotency_key.
	recorder = putValue(t, handler, secret, app, "dev", "app", "k", "en", valueBodyJSON(t, "x", nil), "not-a-ulid")
	requireAPIError(t, recorder, http.StatusBadRequest, "invalid_idempotency_key")
}

// assertErrorEnvelopeShape pins the error-v1 envelope shape: schemaVersion 1,
// kind "error", and an error object carrying status, code, a non-empty
// message, a server ULID requestId, retryable, and an empty details array.
func assertErrorEnvelopeShape(t *testing.T, envelope apiErrorEnvelope, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		t.Errorf("envelope schemaVersion/kind = %d/%q, want 1/error", envelope.SchemaVersion, envelope.Kind)
	}
	if envelope.Error.Message == "" {
		t.Errorf("envelope message is empty")
	}
	if len(envelope.Error.RequestID) != 26 {
		t.Errorf("envelope requestId = %q, want a 26-char ULID", envelope.Error.RequestID)
	}
	if envelope.Error.Details == nil {
		t.Errorf("envelope details is null, want an empty array")
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/vnd.i18n.error+json; schema=1" {
		t.Errorf("error Content-Type = %q, want the error media type", contentType)
	}
}

// assertMutationResult pins the mutation-result-v1 first-execution envelope
// shape and the Idempotency-Replayed header.
func assertMutationResult(t *testing.T, recorder *httptest.ResponseRecorder, operation string, wantReplayed bool) map[string]any {
	t.Helper()
	document := decodeCanonical(t, recorder)
	if document["kind"] != "mutation-result" {
		t.Fatalf("envelope kind = %v, want mutation-result (body %s)", document["kind"], recorder.Body.String())
	}
	if document["operation"] != operation {
		t.Errorf("envelope operation = %v, want %q", document["operation"], operation)
	}
	if document["schemaVersion"] != float64(1) {
		t.Errorf("envelope schemaVersion = %v, want 1", document["schemaVersion"])
	}
	idempotencyBlock, ok := document["idempotency"].(map[string]any)
	if !ok {
		t.Fatalf("envelope idempotency block missing (body %s)", recorder.Body.String())
	}
	if idempotencyBlock["replayed"] != false {
		t.Errorf("envelope idempotency.replayed = %v, want false on first execution", idempotencyBlock["replayed"])
	}
	for _, field := range []string{"idempotencyKey", "payloadHash", "completedAt", "expiresAt"} {
		if idempotencyBlock[field] == nil || idempotencyBlock[field] == "" {
			t.Errorf("envelope idempotency.%s missing", field)
		}
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("Idempotency-Replayed header = %q, want false", got)
	}
	if recorder.Header().Get("Idempotency-Payload-Hash") == "" {
		t.Errorf("Idempotency-Payload-Hash header missing")
	}
	if recorder.Header().Get("Idempotency-Expires-At") == "" {
		t.Errorf("Idempotency-Expires-At header missing")
	}
	return document
}

// canonicalActionSpecificAuthorization proves the AUTH-003 scope matrix on the
// wire: content.read and content.write are independent (read is not implied
// by write and vice versa), namespace-scoped grants cover only their scope,
// and a caller with no grant is denied.
func canonicalActionSpecificAuthorization(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.setupApp(t, "acme")
	app := application.Slug
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)

	// Seed one value with a full-access key.
	fullSecret := fixture.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeContentWrite)
	recorder := putValue(t, handler, fullSecret, app, "dev", "app", "shared.key", "en",
		valueBodyJSON(t, "seed", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Read-only key: GET succeeds, PUT is denied 403.
	readSecret := fixture.addAPIKey(t, application, domain.ScopeContentRead)
	recorder = getValue(t, handler, readSecret, app, "dev", "app", "shared.key", "en")
	if recorder.Code != http.StatusOK {
		t.Errorf("read-only GET status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = putValue(t, handler, readSecret, app, "dev", "app", "shared.key", "en",
		valueBodyJSON(t, "x", nil), fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Write-only key: PUT succeeds, GET is denied (403 without the
	// anti-enumeration policy).
	writeSecret := fixture.addAPIKey(t, application, domain.ScopeContentWrite)
	recorder = putValue(t, handler, writeSecret, app, "dev", "app", "shared.key", "en",
		valueBodyJSON(t, "y", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Errorf("write-only PUT status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getValue(t, handler, writeSecret, app, "dev", "app", "shared.key", "en")
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Namespace-scoped read grant covers only its namespace.
	keyID, nsSecret := fixture.createAPIKey(t, application.ID, "ns-scoped")
	fixture.grantAPIKey(t, application.ID, keyID, domain.Scope("ns:dev:app:content.read"))
	recorder = getValue(t, handler, nsSecret, app, "dev", "app", "shared.key", "en")
	if recorder.Code != http.StatusOK {
		t.Errorf("namespace-scoped GET (covered) status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getValue(t, handler, nsSecret, app, "dev", "admin", "shared.key", "en")
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// No grants at all: both reads and writes are denied.
	strangerSecret := fixture.addAPIKey(t, application)
	recorder = getValue(t, handler, strangerSecret, app, "dev", "app", "shared.key", "en")
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = putValue(t, handler, strangerSecret, app, "dev", "app", "shared.key", "en",
		valueBodyJSON(t, "z", nil), fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
}

// canonicalWriteOnlyNoValueExposure proves the AUTH-003 read/write
// independence on the wire: a caller holding content.write but NOT
// content.read never receives translation value content — not in a success
// mutation-result, not in a 409 conflict response, and not through the read
// paths (which deny it). A read+write caller does receive value content
// through the read path (RT-001 explicit resolution).
func canonicalWriteOnlyNoValueExposure(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.setupApp(t, "acme")
	app := application.Slug
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)

	// Seed a value with a full-access key.
	fullSecret := fixture.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeContentWrite)
	recorder := putValue(t, handler, fullSecret, app, "dev", "app", "secret.key", "en",
		valueBodyJSON(t, "TOP-SECRET-VALUE", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// A write-only key.
	writeSecret := fixture.addAPIKey(t, application, domain.ScopeContentWrite)

	// 1. A write-only success response carries no value content.
	recorder = putValue(t, handler, writeSecret, app, "dev", "app", "secret.key", "en",
		valueBodyJSON(t, "WRITER-OWN-VALUE", nil), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("write-only PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "TOP-SECRET-VALUE") {
		t.Errorf("write-only success response leaked the stored value: %s", recorder.Body.String())
	}

	// 2. A write-only 409 conflict response carries no value content (the
	//    latest value the service computed under write authorization is never
	//    rendered). A bogus high base version forces a definite conflict.
	recorder = putValue(t, handler, writeSecret, app, "dev", "app", "secret.key", "en",
		valueBodyJSON(t, "STALE-WRITE", int64Ptr(999)), fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("write-only conflict status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "TOP-SECRET-VALUE") || strings.Contains(recorder.Body.String(), "WRITER-OWN-VALUE") {
		t.Errorf("write-only conflict response leaked value content: %s", recorder.Body.String())
	}

	// 3. The write-only caller cannot read the value through the read path.
	recorder = getValue(t, handler, writeSecret, app, "dev", "app", "secret.key", "en")
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = doRequest(t, handler, http.MethodGet, keysPath(app, "dev", "app"), "", bearerAuth(writeSecret))
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Control: a read+write caller DOES receive the value through the read
	// path (RT-001 explicit resolution after a conflict).
	recorder = getValue(t, handler, fullSecret, app, "dev", "app", "secret.key", "en")
	if recorder.Code != http.StatusOK {
		t.Fatalf("read+write GET status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] == nil {
		t.Errorf("read+write GET returned no value; want the stored content for explicit resolution")
	}
}

// canonicalConcurrentSameKey proves the API-008 single-flight on the wire:
// concurrent requests carrying the same ULID and the same canonical payload
// execute exactly once and every other caller replays the original status and
// result summary (Idempotency-Replayed: true), so the per-value version
// advances exactly once and exactly one audit event is emitted.
func canonicalConcurrentSameKey(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := valueBodyJSON(t, "single", int64Ptr(0))
	const callers = 8
	start := make(chan struct{})
	recorders := make([]*httptest.ResponseRecorder, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			recorders[index] = putValue(t, handler, secret, app, "dev", "app", "flight.key", "en", body, idemKey)
		}(i)
	}
	close(start)
	wg.Wait()

	var firsts, replays int
	for i, recorder := range recorders {
		if recorder.Code != http.StatusOK {
			t.Errorf("caller %d status = %d, want 200 (body %s)", i, recorder.Code, recorder.Body.String())
			continue
		}
		switch recorder.Header().Get("Idempotency-Replayed") {
		case "false":
			firsts++
		case "true":
			replays++
		default:
			t.Errorf("caller %d missing Idempotency-Replayed header", i)
		}
	}
	if firsts != 1 {
		t.Errorf("first executions = %d, want exactly 1 (single-flight)", firsts)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}
	// Exactly one execution: the value is at version 1.
	recorder := getValue(t, handler, secret, app, "dev", "app", "flight.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["valueRevision"] != "1" || valueDoc["value"] != "single" {
		t.Errorf("stored value = %v, want version 1 with the single payload", valueDoc)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1 (replays never re-emit)", got)
	}
}

// canonicalPayloadMismatch proves API-008 payload mismatch on the wire: the
// same ULID with a different canonical payload (value, base version, or
// target) returns 409 idempotency_payload_mismatch as a fresh structured
// error (never a replay envelope, no replay headers), and writes nothing.
func canonicalPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	recorder := putValue(t, handler, secret, app, "dev", "app", "mm.key", "en",
		valueBodyJSON(t, "once", int64Ptr(0)), idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Same key, different value → 409 idempotency_payload_mismatch.
	recorder = putValue(t, handler, secret, app, "dev", "app", "mm.key", "en",
		valueBodyJSON(t, "changed", int64Ptr(0)), idemKey)
	envelope := requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")
	if recorder.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("fresh payload mismatch carried an Idempotency-Replayed header; it must be a structured error only")
	}
	_ = envelope

	// Same key, different base version → 409.
	recorder = putValue(t, handler, secret, app, "dev", "app", "mm.key", "en",
		valueBodyJSON(t, "once", int64Ptr(1)), idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// Same key, different target cell → 409.
	recorder = putValue(t, handler, secret, app, "dev", "app", "mm.key", "de",
		valueBodyJSON(t, "once", int64Ptr(0)), idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// The mismatches wrote nothing: the stored value is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "mm.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after mismatches = %v, want once at version 1", valueDoc)
	}
}

// canonicalStaleRevisionReplayOrdering proves the API-008 ordering rule on the
// wire: the completed-record lookup precedes the stale value-revision check,
// so an own-commit retry — same ULID, same base version, same value — replays
// the original 200 even though its own commit advanced the per-value version
// past the base version, and rewrites nothing.
func canonicalStaleRevisionReplayOrdering(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := valueBodyJSON(t, "once", int64Ptr(0))
	first := putValue(t, handler, secret, app, "dev", "app", "own.key", "en", body, idemKey)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "false" {
		t.Fatalf("first PUT = %d replayed=%q, want first-execution 200", first.Code, first.Header().Get("Idempotency-Replayed"))
	}

	// The base version 0 is now stale (the stored version is 1, advanced by
	// this very request's own commit). The retry must replay, not conflict.
	replayed := putValue(t, handler, secret, app, "dev", "app", "own.key", "en", body, idemKey)
	if replayed.Code != http.StatusOK {
		t.Fatalf("own-commit retry status = %d, want 200 (body %s)", replayed.Code, replayed.Body.String())
	}
	if replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("own-commit retry Idempotency-Replayed = %q, want true (completed-record lookup must precede the stale base-version check)",
			replayed.Header().Get("Idempotency-Replayed"))
	}
	replayDoc := decodeCanonical(t, replayed)
	if replayDoc["kind"] != "idempotent-replay" {
		t.Errorf("own-commit retry kind = %v, want idempotent-replay", replayDoc["kind"])
	}
	if replayDoc["originalStatus"] != float64(200) {
		t.Errorf("own-commit retry originalStatus = %v, want 200", replayDoc["originalStatus"])
	}

	// Nothing was rewritten.
	recorder := getValue(t, handler, secret, app, "dev", "app", "own.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after own-commit retry = %v, want once at version 1 (no rewrite)", valueDoc)
	}
	if got := fixture.audit.count(); got != 1 {
		t.Errorf("audit events = %d, want exactly 1 (a replay never re-emits)", got)
	}
}

// canonicalExpiry proves the API-008 expiry boundary on the wire: one instant
// before the boundary the same ULID replays; exactly at the boundary it
// returns 410 idempotency_key_expired as a fresh structured error and never
// re-executes the write.
func canonicalExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := valueBodyJSON(t, "once", int64Ptr(0))
	if recorder := putValue(t, handler, secret, app, "dev", "app", "expiry.key", "en", body, idemKey); recorder.Code != http.StatusOK {
		t.Fatalf("first PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	keyULID, err := idempotency.ParseULID(idemKey)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	replayed := putValue(t, handler, secret, app, "dev", "app", "expiry.key", "en", body, idemKey)
	if replayed.Code != http.StatusOK || replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("just before expiry = %d replayed=%q, want a replay", replayed.Code, replayed.Header().Get("Idempotency-Replayed"))
	}

	ctx.Clock.Set(expiry)
	expired := putValue(t, handler, secret, app, "dev", "app", "expiry.key", "en", body, idemKey)
	requireAPIError(t, expired, http.StatusGone, "idempotency_key_expired")
	if expired.Header().Get("Idempotency-Replayed") != "" {
		t.Errorf("expired key carried an Idempotency-Replayed header; expiry is a fresh structured error")
	}
	// No re-execution: the stored value is untouched.
	recorder := getValue(t, handler, secret, app, "dev", "app", "expiry.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after expiry = %v, want once at version 1 (no re-execution)", valueDoc)
	}
}

// canonicalConflictRecordedAndReplay proves the optimistic-concurrency
// conflict contract on the wire (RT-001, API-008): a stale base version
// returns a recorded 409 revision_conflict (first execution: structured error
// with Idempotency-Replayed: false); a retry with the same ULID replays the
// 409 as an idempotent-replay envelope carrying the bounded failure metadata;
// and the latest value is fetched through the read-authorized GET path for
// explicit resolution.
func canonicalConflictRecordedAndReplay(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value at version 1.
	if recorder := putValue(t, handler, secret, app, "dev", "app", "cr.key", "en",
		valueBodyJSON(t, "v1", int64Ptr(0)), fixture.nextKey(t, ctx)); recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// A stale base version (0, but the stored version is 1) conflicts.
	conflictKey := fixture.nextKey(t, ctx)
	conflictBody := valueBodyJSON(t, "stale", int64Ptr(0))
	first := putValue(t, handler, secret, app, "dev", "app", "cr.key", "en", conflictBody, conflictKey)
	requireAPIError(t, first, http.StatusConflict, "revision_conflict")
	if first.Header().Get("Idempotency-Replayed") != "false" {
		t.Errorf("first conflict Idempotency-Replayed = %q, want false (recorded first outcome)", first.Header().Get("Idempotency-Replayed"))
	}
	if first.Header().Get("Idempotency-Payload-Hash") == "" {
		t.Errorf("first conflict missing Idempotency-Payload-Hash (recorded outcomes carry the replay headers)")
	}

	// A retry with the same ULID replays the recorded 409 as an
	// idempotent-replay envelope with the bounded failure metadata.
	replayed := putValue(t, handler, secret, app, "dev", "app", "cr.key", "en", conflictBody, conflictKey)
	if replayed.Code != http.StatusConflict {
		t.Fatalf("conflict replay status = %d, want 409 (body %s)", replayed.Code, replayed.Body.String())
	}
	if replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("conflict replay Idempotency-Replayed = %q, want true", replayed.Header().Get("Idempotency-Replayed"))
	}
	replayDoc := decodeCanonical(t, replayed)
	if replayDoc["kind"] != "idempotent-replay" || replayDoc["originalStatus"] != float64(409) {
		t.Errorf("conflict replay envelope = %v, want idempotent-replay originalStatus 409", replayDoc)
	}
	failure, ok := replayDoc["failure"].(map[string]any)
	if !ok || failure["code"] != "revision_conflict" {
		t.Errorf("conflict replay failure = %v, want code revision_conflict", replayDoc["failure"])
	}
	// The recorded summary carries the closed non-secret field set only —
	// no revisionVector (P2-009 round-1 F1: the closed common-v1 schema
	// forbids the former valueVersion property) and never value content;
	// the conflict-time version is fetched through the read-authorized GET.
	summary, ok := replayDoc["summary"].(map[string]any)
	if !ok {
		t.Fatalf("conflict replay summary missing (body %s)", replayed.Body.String())
	}
	if _, present := summary["revisionVector"]; present {
		t.Errorf("conflict replay summary carries a revisionVector: %v", summary)
	}
	if strings.Contains(replayed.Body.String(), "v1") && strings.Contains(replayed.Body.String(), `"value"`) {
		t.Errorf("conflict replay leaked value content: %s", replayed.Body.String())
	}
	_ = summary

	// The latest value is fetched through the read-authorized GET path for
	// explicit resolution (RT-001); the conflict wrote nothing.
	recorder := getValue(t, handler, secret, app, "dev", "app", "cr.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "v1" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after conflict = %v, want v1 at version 1 (the conflict wrote nothing)", valueDoc)
	}

	// Explicit resolution: a fresh ULID with the current base version commits.
	resolved := putValue(t, handler, secret, app, "dev", "app", "cr.key", "en",
		valueBodyJSON(t, "v2", int64Ptr(1)), fixture.nextKey(t, ctx))
	if resolved.Code != http.StatusOK {
		t.Fatalf("resolved PUT status = %d, want 200 (body %s)", resolved.Code, resolved.Body.String())
	}
	recorder = getValue(t, handler, secret, app, "dev", "app", "cr.key", "en")
	resolvedDoc := decodeCanonical(t, recorder)
	if resolvedDoc["value"] != "v2" || resolvedDoc["valueRevision"] != "2" {
		t.Errorf("resolved value = %v, want v2 at version 2", resolvedDoc)
	}
}

// canonicalMutationResultEnvelopeShape pins the two API-008 success envelope
// shapes and their headers: a first execution returns mutation-result-v1 with
// Idempotency-Replayed: false, and a replay returns idempotent-replay-v1 with
// the original status, the bounded summary, the record block, and
// Idempotency-Replayed: true.
func canonicalMutationResultEnvelopeShape(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := valueBodyJSON(t, "shape", int64Ptr(0))
	first := putValue(t, handler, secret, app, "dev", "app", "shape.key", "en", body, idemKey)
	firstDoc := assertMutationResult(t, first, translations.OperationPutValue, false)
	// The result block carries the closed non-secret summary field set.
	resultBlock, ok := firstDoc["result"].(map[string]any)
	if !ok {
		t.Fatalf("mutation-result result block missing (body %s)", first.Body.String())
	}
	if resultBlock["resourceType"] != "translation-value" {
		t.Errorf("result.resourceType = %v, want translation-value", resultBlock["resourceType"])
	}
	if resultBlock["state"] != "written" {
		t.Errorf("result.state = %v, want written", resultBlock["state"])
	}
	if _, leaked := resultBlock["value"]; leaked {
		t.Errorf("mutation-result result block carries a value field; the summary is closed non-secret")
	}

	// A replay returns the idempotent-replay-v1 envelope.
	replayed := putValue(t, handler, secret, app, "dev", "app", "shape.key", "en", body, idemKey)
	if replayed.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (body %s)", replayed.Code, replayed.Body.String())
	}
	if replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("replay Idempotency-Replayed = %q, want true", replayed.Header().Get("Idempotency-Replayed"))
	}
	replayDoc := decodeCanonical(t, replayed)
	if replayDoc["kind"] != "idempotent-replay" {
		t.Fatalf("replay kind = %v, want idempotent-replay", replayDoc["kind"])
	}
	if replayDoc["operation"] != translations.OperationPutValue {
		t.Errorf("replay operation = %v, want %q", replayDoc["operation"], translations.OperationPutValue)
	}
	record, ok := replayDoc["record"].(map[string]any)
	if !ok {
		t.Fatalf("replay record block missing (body %s)", replayed.Body.String())
	}
	if record["idempotencyKey"] != idemKey {
		t.Errorf("replay record.idempotencyKey = %v, want %q", record["idempotencyKey"], idemKey)
	}
	for _, field := range []string{"payloadHash", "completedAt", "expiresAt"} {
		if record[field] == nil || record[field] == "" {
			t.Errorf("replay record.%s missing", field)
		}
	}
	if _, hasFailure := replayDoc["failure"]; hasFailure {
		t.Errorf("successful replay carries a failure object; failure is only for originalStatus >= 400")
	}
}

// canonicalIdempotencyScopeIsolation proves the API-008 uniqueness scope on
// the wire: the primary key is (subject, operation, application_scope, ULID),
// so one ULID reused across a different subject, operation, or application is
// an independent execution — never a replay and never a payload-mismatch 409.
// The writes are unconditional (no base version) and carry an identical
// payload, so the ONLY thing that differs between the paired requests is the
// scope dimension under test; a domain conflict would confound the result.
func canonicalIdempotencyScopeIsolation(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	appOne := fixture.setupApp(t, "app-one")
	appTwo := fixture.setupApp(t, "app-two")
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)

	idemKey := fixture.nextKey(t, ctx)
	body := valueBodyJSON(t, "scoped", nil)

	// Subject isolation: two distinct API keys (distinct api-key subjects) on
	// the same application, same operation, same target, same payload.
	secretOne := fixture.addAPIKey(t, appOne, domain.ScopeContentRead, domain.ScopeContentWrite)
	secretTwo := fixture.addAPIKey(t, appOne, domain.ScopeContentRead, domain.ScopeContentWrite)
	first := putValue(t, handler, secretOne, appOne.Slug, "dev", "app", "iso.key", "en", body, idemKey)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "false" {
		t.Fatalf("first execution = %d replayed=%q", first.Code, first.Header().Get("Idempotency-Replayed"))
	}
	otherSubject := putValue(t, handler, secretTwo, appOne.Slug, "dev", "app", "iso.key", "en", body, idemKey)
	if otherSubject.Code != http.StatusOK || otherSubject.Header().Get("Idempotency-Replayed") != "false" {
		t.Errorf("different subject = %d replayed=%q, want an independent first execution (subject is part of the scope)",
			otherSubject.Code, otherSubject.Header().Get("Idempotency-Replayed"))
	}

	// Operation isolation: same subject, same ULID, a different operation
	// (putTranslationKey on the key route vs putTranslationValue).
	otherOperation := doRequest(t, handler, http.MethodPut, keyPath(appOne.Slug, "dev", "app", "iso.key"), "",
		mergeHeaders(bearerAuth(secretOne), withIdempotencyKey(idemKey)))
	if otherOperation.Code != http.StatusOK || otherOperation.Header().Get("Idempotency-Replayed") != "false" {
		t.Errorf("different operation = %d replayed=%q, want an independent first execution (operation is part of the scope)",
			otherOperation.Code, otherOperation.Header().Get("Idempotency-Replayed"))
	}

	// Application isolation: one USER subject holding grants on two
	// applications (a user, unlike an API key, is not bound to one
	// application), same ULID, same operation, same target and payload. The
	// application scope "application:<slug>" differs, so the second write is
	// independent.
	user := fixture.createUser(t, "iso@example.test", "correct-horse-battery-staple")
	fixture.grant(t, appOne.ID, user.ID, domain.ScopeContentRead)
	fixture.grant(t, appOne.ID, user.ID, domain.ScopeContentWrite)
	fixture.grant(t, appTwo.ID, user.ID, domain.ScopeContentRead)
	fixture.grant(t, appTwo.ID, user.ID, domain.ScopeContentWrite)
	rawSession := fixture.login(t, "iso@example.test", "correct-horse-battery-staple")
	cookie := sessionCookie(rawSession)
	appOneWrite := doRequest(t, handler, http.MethodPut, valuePath(appOne.Slug, "dev", "app", "iso.user", "en"), body,
		withIdempotencyKey(idemKey), cookie)
	if appOneWrite.Code != http.StatusOK || appOneWrite.Header().Get("Idempotency-Replayed") != "false" {
		t.Fatalf("user app-one write = %d replayed=%q (body %s)", appOneWrite.Code, appOneWrite.Header().Get("Idempotency-Replayed"), appOneWrite.Body.String())
	}
	appTwoWrite := doRequest(t, handler, http.MethodPut, valuePath(appTwo.Slug, "dev", "app", "iso.user", "en"), body,
		withIdempotencyKey(idemKey), cookie)
	if appTwoWrite.Code != http.StatusOK || appTwoWrite.Header().Get("Idempotency-Replayed") != "false" {
		t.Errorf("different application = %d replayed=%q, want an independent first execution (application is part of the scope)",
			appTwoWrite.Code, appTwoWrite.Header().Get("Idempotency-Replayed"))
	}
}

// canonicalCursorPagination proves the DOM-012 deterministic cursor
// pagination on the wire: the listing is the translation grid (one cell per
// (namespace, key, locale)), pages are ordered by (namespace, key, locale)
// ascending ASCII, the cursor resumes strictly after the last returned cell,
// and walking every page neither duplicates nor omits cells. The application
// has two locales (en, de), so three keys produce a six-cell grid; the de
// cells are missing (value=null), which also exercises missing-cell
// synthesis in the listing.
func canonicalCursorPagination(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed three keys, each with only an en value (the de cells stay missing).
	for _, key := range []string{"pag.a", "pag.b", "pag.c"} {
		if recorder := putValue(t, handler, secret, app, "dev", "app", key, "en",
			valueBodyJSON(t, "v-"+key, nil), fixture.nextKey(t, ctx)); recorder.Code != http.StatusOK {
			t.Fatalf("seed %s status = %d (body %s)", key, recorder.Code, recorder.Body.String())
		}
	}

	// Walk every page with limit 2 and collect the cells in order.
	var seen []string
	cursor := ""
	pageCount := 0
	for {
		path := keysPath(app, "dev", "app") + "?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		recorder := doRequest(t, handler, http.MethodGet, path, "", bearerAuth(secret))
		if recorder.Code != http.StatusOK {
			t.Fatalf("page %d status = %d (body %s)", pageCount+1, recorder.Code, recorder.Body.String())
		}
		document := decodeCanonical(t, recorder)
		items, ok := document["items"].([]any)
		if !ok {
			t.Fatalf("page %d items = %v, want an array", pageCount+1, document["items"])
		}
		pageCount++
		for _, item := range items {
			cell, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("cell = %v, want an object", item)
			}
			seen = append(seen, fmt.Sprintf("%s/%s", cell["translationKey"], cell["locale"]))
		}
		next, _ := document["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
		if pageCount > 10 {
			t.Fatal("pagination did not terminate")
		}
	}

	// The grid is three keys x two locales = six cells, ordered by
	// (namespace, key, locale) ascending ASCII (de < en), with no duplicates
	// or omissions across the pages.
	want := []string{"pag.a/de", "pag.a/en", "pag.b/de", "pag.b/en", "pag.c/de", "pag.c/en"}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("paginated cells = %v, want %v (deterministic, no duplicates or omissions)", seen, want)
	}
	if pageCount != 3 {
		t.Errorf("page count = %d, want 3 (six cells at limit 2)", pageCount)
	}
}

// canonicalAntiEnumerationReadShaping proves the AUTH-009 / ADR-0035 section 5
// per-route-shape boundary on the wire: under the anti-enumeration policy an
// unauthorized single-resource READ answers the fixed 404 resource_not_found
// (indistinguishable from a missing resource), while a direct WRITE denial
// keeps the spec-mandated 403 in every policy mode (the documented
// direct-route residual).
func canonicalAntiEnumerationReadShaping(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	app := application.Slug

	// A key holding a grant on namespace "app" only.
	keyID, secret := fixture.createAPIKey(t, application.ID, "scoped")
	fixture.grantAPIKey(t, application.ID, keyID, domain.Scope("ns:dev:app:content.read"))
	fixture.grantAPIKey(t, application.ID, keyID, domain.Scope("ns:dev:app:content.write"))

	// Policy ENABLED.
	enumHandler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, true)

	// Unauthorized read of an EXISTING but ungranted namespace → 404.
	deniedExisting := getValue(t, enumHandler, secret, app, "dev", "admin", "k", "en")
	deniedMessage := requireAPIError(t, deniedExisting, http.StatusNotFound, "resource_not_found").Error.Message

	// Unauthorized read of a MISSING namespace → the identical 404.
	deniedMissing := getValue(t, enumHandler, secret, app, "dev", "no-such-ns", "k", "en")
	missingMessage := requireAPIError(t, deniedMissing, http.StatusNotFound, "resource_not_found").Error.Message
	if deniedMessage != missingMessage {
		t.Errorf("unauthorized-existing message %q differs from unauthorized-missing %q; the anti-enumeration 404s must be indistinguishable",
			deniedMessage, missingMessage)
	}

	// P2-009 round-1 tests minor 4: the same shaping covers GET key and the
	// list-cells read, not only GET value.
	deniedKey := doRequest(t, enumHandler, http.MethodGet, keyPath(app, "dev", "admin", "k"), "", bearerAuth(secret))
	deniedKeyMessage := requireAPIError(t, deniedKey, http.StatusNotFound, "resource_not_found").Error.Message
	if deniedKeyMessage != deniedMessage {
		t.Errorf("GET key denial message %q differs from GET value denial %q; the fixed 404 must be uniform",
			deniedKeyMessage, deniedMessage)
	}
	deniedList := doRequest(t, enumHandler, http.MethodGet, keysPath(app, "dev", "admin"), "", bearerAuth(secret))
	deniedListMessage := requireAPIError(t, deniedList, http.StatusNotFound, "resource_not_found").Error.Message
	if deniedListMessage != deniedMessage {
		t.Errorf("list denial message %q differs from GET value denial %q; the fixed 404 must be uniform",
			deniedListMessage, deniedMessage)
	}

	// A direct WRITE denial keeps the spec-mandated 403 even under the policy
	// (the documented direct-route residual, ADR-0035 section 5).
	writeDenied := putValue(t, enumHandler, secret, app, "dev", "admin", "k", "en",
		valueBodyJSON(t, "x", nil), fixture.nextKey(t, ctx))
	requireAPIError(t, writeDenied, http.StatusForbidden, "permission_denied")

	// Policy DISABLED: the same read denial is a plain 403 permission_denied.
	plainHandler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	plain := getValue(t, plainHandler, secret, app, "dev", "admin", "k", "en")
	requireAPIError(t, plain, http.StatusForbidden, "permission_denied")
	plainKey := doRequest(t, plainHandler, http.MethodGet, keyPath(app, "dev", "admin", "k"), "", bearerAuth(secret))
	requireAPIError(t, plainKey, http.StatusForbidden, "permission_denied")
	plainList := doRequest(t, plainHandler, http.MethodGet, keysPath(app, "dev", "admin"), "", bearerAuth(secret))
	requireAPIError(t, plainList, http.StatusForbidden, "permission_denied")
}

// canonicalGrantIndependentFilterValidation proves every malformed list-filter
// 400 is grant-independent (ADR-0030 round-1 F1, P2-009): a caller holding NO
// grants receives the identical 400 validation_failed as an authorized caller
// for each malformed filter — invalid keyPrefix grammar, the exactKey/keyPrefix
// mutual exclusion, an invalid exactKey, an invalid locale, an invalid
// valueState, an out-of-range or non-numeric limit, a repeated singleton
// parameter, an unknown query parameter, and a present-but-empty parameter
// value (round-2 findings D/E). Without handler-side validation these requests
// would reach the authorization gate first and answer a grant-dependent
// 403/404, leaking which validation rule fired. A WELL-FORMED filter for the
// same stranger still reaches the gate (403 here), proving the 400s above
// come from validation ordering, not from a blanket rejection.
func canonicalGrantIndependentFilterValidation(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	app := application.Slug

	// An authorized read key and a stranger key with NO grants.
	authorizedID, authorizedSecret := fixture.createAPIKey(t, application.ID, "authorized")
	fixture.grantAPIKey(t, application.ID, authorizedID, domain.Scope("ns:dev:app:content.read"))
	fixture.grantAPIKey(t, application.ID, authorizedID, domain.Scope("ns:dev:app:content.write"))
	_, strangerSecret := fixture.createAPIKey(t, application.ID, "stranger")

	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	base := keysPath(app, "dev", "app")

	// Seed two cells in the app namespace so a limit=1 page mints a real
	// next cursor for the F2 cursor cases below.
	for _, key := range []string{"seed.a", "seed.b"} {
		if recorder := putValue(t, handler, authorizedSecret, app, "dev", "app", key, "en",
			valueBodyJSON(t, "v-"+key, nil), fixture.nextKey(t, ctx)); recorder.Code != http.StatusOK {
			t.Fatalf("seed %s status = %d (body %s)", key, recorder.Code, recorder.Body.String())
		}
	}

	malformed := []string{
		"?keyPrefix=!!!",
		"?keyPrefix=.leading-separator",
		"?exactKey=hello.world&keyPrefix=hello",
		"?exactKey=Invalid_Key!",
		"?locale=NOT_A_LOCALE!",
		"?valueState=bogus",
		"?limit=abc",
		"?limit=-1",
		"?limit=1001",
		// Closed query schema (round-2 findings D/E): repeated singletons,
		// unknown parameters, and present-but-empty values are rejected
		// grant-independently too, not only at unit level.
		"?limit=2&limit=3",
		"?bogus=1",
		"?limit=",
		"?cursor=",
		"?locale=",
		"?valueState=",
		"?exactKey=",
	}
	for _, query := range malformed {
		authorizedRecorder := doRequest(t, handler, http.MethodGet, base+query, "", bearerAuth(authorizedSecret))
		authorizedEnvelope := requireAPIError(t, authorizedRecorder, http.StatusBadRequest, "validation_failed")

		strangerRecorder := doRequest(t, handler, http.MethodGet, base+query, "", bearerAuth(strangerSecret))
		strangerEnvelope := requireAPIError(t, strangerRecorder, http.StatusBadRequest, "validation_failed")

		if authorizedEnvelope.Error.Message != strangerEnvelope.Error.Message {
			t.Errorf("query %s: authorized message %q differs from stranger message %q; the 400 must be grant-independent",
				query, authorizedEnvelope.Error.Message, strangerEnvelope.Error.Message)
		}
	}

	// A well-formed filter for the same stranger reaches the authorization
	// gate (403 with the policy disabled), proving the malformed-filter 400s
	// above are validation ordering, not a blanket rejection.
	wellFormed := doRequest(t, handler, http.MethodGet, base+"?keyPrefix=hello.&limit=5", "", bearerAuth(strangerSecret))
	requireAPIError(t, wellFormed, http.StatusForbidden, "permission_denied")

	// And the same well-formed filter succeeds for the authorized caller.
	okRecorder := doRequest(t, handler, http.MethodGet, base+"?keyPrefix=hello.&limit=5", "", bearerAuth(authorizedSecret))
	if okRecorder.Code != http.StatusOK {
		t.Errorf("authorized well-formed list status = %d (body %s), want 200", okRecorder.Code, okRecorder.Body.String())
	}

	// P2-009 round-1 F2: cursor shape and fingerprint binding are validated
	// pre-gate too. A malformed cursor and a well-formed cursor minted for a
	// different query answer the identical 400 for the stranger and the
	// authorized caller; a VALID cursor presented by the stranger passes
	// validation and reaches the gate (403), proving the 400s above come from
	// cursor validation, not a blanket rejection.
	minted := base64.RawURLEncoding.EncodeToString([]byte(
		`{"namespace":"app","key":"k","locale":"en","fingerprint":"0000000000000000"}`))
	cursorQueries := []string{
		"?cursor=!!!",
		"?cursor=" + minted,
	}
	for _, query := range cursorQueries {
		authorizedRecorder := doRequest(t, handler, http.MethodGet, base+query, "", bearerAuth(authorizedSecret))
		authorizedEnvelope := requireAPIError(t, authorizedRecorder, http.StatusBadRequest, "validation_failed")

		strangerRecorder := doRequest(t, handler, http.MethodGet, base+query, "", bearerAuth(strangerSecret))
		strangerEnvelope := requireAPIError(t, strangerRecorder, http.StatusBadRequest, "validation_failed")

		if authorizedEnvelope.Error.Message != strangerEnvelope.Error.Message {
			t.Errorf("cursor query %s: authorized message %q differs from stranger message %q; the 400 must be grant-independent",
				query, authorizedEnvelope.Error.Message, strangerEnvelope.Error.Message)
		}
	}

	// A REAL cursor minted by an authorized page, presented by the stranger
	// against the same query: validation passes (shape + fingerprint match),
	// so the stranger reaches the gate and receives its 403 — not a 400.
	pageRecorder := doRequest(t, handler, http.MethodGet, base+"?limit=1", "", bearerAuth(authorizedSecret))
	if pageRecorder.Code != http.StatusOK {
		t.Fatalf("authorized page status = %d (body %s)", pageRecorder.Code, pageRecorder.Body.String())
	}
	pageDoc := decodeCanonical(t, pageRecorder)
	realCursor, ok := pageDoc["nextCursor"].(string)
	if !ok || realCursor == "" {
		t.Fatalf("authorized page nextCursor = %v, want an opaque cursor", pageDoc["nextCursor"])
	}
	strangerWithCursor := doRequest(t, handler, http.MethodGet, base+"?limit=1&cursor="+realCursor, "", bearerAuth(strangerSecret))
	requireAPIError(t, strangerWithCursor, http.StatusForbidden, "permission_denied")
}

// canonicalOpenAPIContract proves the published surface matches the OpenAPI
// contract document (API-001): every operation in the internal/translations
// registry is documented in api/openapi/v1/openapi.json with the same path,
// method, and operationId, and every mutation declares the required
// Idempotency-Key header. It also pins the registry itself against drift.
func canonicalOpenAPIContract(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI document has no paths object")
	}

	operations := translations.Operations()
	if len(operations) != 16 {
		t.Fatalf("translations.Operations() returned %d entries, want 16 (seven P2-009 endpoints plus the P3-005 bulkUpsert, the two P3-001 exports, the two P3-004 per-locale exports, and the four P4-002 diff presentation reads diffSummary/diffValues/diffKeys/diffExport published in the confirmed public contract by P4-008, ADR-0057 contract item (a) — a deliberate contract extension, not a weakening)", len(operations))
	}
	for _, operation := range operations {
		pathItem, ok := paths[operation.Route].(map[string]any)
		if !ok {
			t.Errorf("operation %q route %q is not documented in the OpenAPI paths", operation.ID, operation.Route)
			continue
		}
		method := strings.ToLower(operation.Method)
		methodItem, ok := pathItem[method].(map[string]any)
		if !ok {
			t.Errorf("operation %q method %s is not documented on route %q", operation.ID, operation.Method, operation.Route)
			continue
		}
		if methodItem["operationId"] != operation.ID {
			t.Errorf("route %q method %s operationId = %v, want %q", operation.Route, operation.Method, methodItem["operationId"], operation.ID)
		}
		if operation.Mutation {
			assertIdempotencyKeyParameter(t, methodItem, operation.ID)
		}
		// The operationId must satisfy the API-008 scope grammar.
		scope := idempotency.Scope{Subject: "user:u1", Operation: operation.ID, ApplicationScope: "application:acme"}
		if err := scope.Validate(); err != nil {
			t.Errorf("operation %q fails API-008 scope validation: %v", operation.ID, err)
		}
	}

	// P2-009 round-1 tests minor 8: pin the document-wide operation count
	// (72, verified by counting the document at each committing revision:
	// 65 at the ratified 621ade8 baseline — which ALREADY includes the
	// P3-001 environment/namespace exports and the P3-004 per-locale
	// exports — plus the three P4-003 fix-round-C receipt-bound review
	// operations previewDiffValues/previewDiffKeys/previewDiffExport added
	// by coordinator ruling R-F, ADR-0053 (68 from 4fa2aa9 onward), plus
	// the four P4-002 diff presentation operations
	// diffSummary/diffValues/diffKeys/diffExport that P4-008 deliberately
	// published in the confirmed public contract — ADR-0057 contract item
	// (a), a contract extension asserted as the new exact count, not a
	// weakening; zero operations were removed at any step) and that every
	// operation's success response declares a resolvable schema.
	totalOperations := 0
	for route, pathItem := range paths {
		item, ok := pathItem.(map[string]any)
		if !ok {
			continue
		}
		for method, rawOperation := range item {
			if method == "parameters" {
				continue
			}
			operation, ok := rawOperation.(map[string]any)
			if !ok {
				continue
			}
			totalOperations++
			responses, ok := operation["responses"].(map[string]any)
			if !ok {
				t.Errorf("operation %v %s %v declares no responses", method, route, operation["operationId"])
				continue
			}
			for status, rawResponse := range responses {
				response, ok := rawResponse.(map[string]any)
				if !ok {
					continue
				}
				if ref, ok := response["$ref"].(string); ok {
					// Component response references resolve under components/responses.
					if !strings.HasPrefix(ref, "#/components/responses/") {
						t.Errorf("operation %v response %s has a non-component $ref %q", operation["operationId"], status, ref)
					}
					continue
				}
				content, ok := response["content"].(map[string]any)
				if !ok {
					continue
				}
				for mediaType, rawMedia := range content {
					media, ok := rawMedia.(map[string]any)
					if !ok {
						continue
					}
					schema, ok := media["schema"].(map[string]any)
					if !ok {
						t.Errorf("operation %v response %s media %q declares no schema", operation["operationId"], status, mediaType)
						continue
					}
					if ref, ok := schema["$ref"].(string); ok && !strings.HasPrefix(ref, "#/components/schemas/") && !strings.HasPrefix(ref, "../../../docs/contract/schemas/") {
						t.Errorf("operation %v response %s schema $ref %q is not resolvable", operation["operationId"], status, ref)
					}
				}
			}
		}
	}
	if totalOperations != 72 {
		t.Errorf("OpenAPI document declares %d operations, want 72 (P2-009 round-1 tests minor 8; the count is ratified per ADR-0036; +2 for the P3-004 per-locale exports; +3 for the P4-003 fix-round-C receipt-bound review operations per ruling R-F, ADR-0053; +4 for the P4-002 diff presentation operations published by P4-008, ADR-0057 contract item (a))", totalOperations)
	}
}

// assertIdempotencyKeyParameter asserts the operation declares the required
// Idempotency-Key header parameter (API-008 on every public mutation).
func assertIdempotencyKeyParameter(t *testing.T, methodItem map[string]any, operationID string) {
	t.Helper()
	parameters, ok := methodItem["parameters"].([]any)
	if !ok {
		t.Errorf("operation %q declares no parameters; a mutation requires the Idempotency-Key header", operationID)
		return
	}
	for _, raw := range parameters {
		parameter, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if parameter["name"] == "Idempotency-Key" && parameter["in"] == "header" {
			if parameter["required"] != true {
				t.Errorf("operation %q Idempotency-Key is not required", operationID)
			}
			return
		}
		// A $ref to the shared IdempotencyKey parameter also satisfies this.
		if ref, ok := parameter["$ref"].(string); ok && strings.Contains(ref, "IdempotencyKey") {
			return
		}
	}
	t.Errorf("operation %q does not declare the required Idempotency-Key header parameter", operationID)
}

// loadOpenAPIDocument reads api/openapi/v1/openapi.json from the repository
// root (located by walking up from this file to go.mod).
func loadOpenAPIDocument(t *testing.T) map[string]any {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate conformance test source")
	}
	directory := filepath.Dir(file)
	for {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			raw, err := os.ReadFile(filepath.Join(directory, "api", "openapi", "v1", "openapi.json"))
			if err != nil {
				t.Fatalf("read OpenAPI document: %v", err)
			}
			var document map[string]any
			if err := json.Unmarshal(raw, &document); err != nil {
				t.Fatalf("parse OpenAPI document: %v", err)
			}
			return document
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatalf("could not locate repository go.mod from %s", filepath.Dir(file))
		}
		directory = parent
	}
}
