package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// BulkUpsertSuite is the executable mapping for
// `make conformance SUITE=bulk_upsert` (implementation plan P3-005, REQ
// API-004, API-006, API-008, DOM-013). It runs the atomic canonical bulk
// upsert endpoint — POST
// /v1/applications/{applicationSlug}/environments/{environmentSlug}/imports:upsert
// on the internal/api/translationapi Handler mounting the internal/translations
// service behind the reqscope fail-closed middleware — over real HTTP requests
// against the real production migrations, real credentials, real grants, and
// the real API-008 idempotency primitive on every selected backend leg.
//
// Per the P3-005 plan text the suite claims: JSON and NDJSON batches obey the
// DOM-013 10,000-value/32-MiB limits; per-value base revisions are
// compare-and-swap preconditions; the batch is all-or-nothing (a failing item
// rolls back every other item); omitted keys and values are never deleted;
// key creation happens only in existing namespaces; and API-008 idempotency
// provides scoped ULID/canonical-hash single-flight, original-status/result-
// summary replay for the same key/payload, 409 for a different payload,
// completed-record lookup before stale value-revision checks, and 410 without
// re-execution after expiry.
func BulkUpsertSuite() Suite {
	return Suite{
		Name: "bulk_upsert",
		Cases: []Case{
			{Name: "json_lifecycle", Requirements: []string{"API-004", "API-006", "DOM-013"}, Run: bulkUpsertJSONLifecycle},
			{Name: "ndjson_lifecycle", Requirements: []string{"API-004", "API-006", "DOM-013"}, Run: bulkUpsertNDJSONLifecycle},
			{Name: "ndjson_multi_item_stream", Requirements: []string{"API-004", "API-006"}, Run: bulkUpsertNDJSONMultiItem},
			{Name: "limits_10k_values", Requirements: []string{"DOM-013", "API-004"}, Run: bulkUpsertLimitsValues},
			{Name: "limits_decoded_bytes", Requirements: []string{"DOM-013", "API-004"}, Run: bulkUpsertLimitsDecodedBytes},
			{Name: "limits_decoded_bytes_exact_boundary", Requirements: []string{"DOM-013", "API-004"}, Run: bulkUpsertLimitsDecodedBytesExactBoundary},
			{Name: "limits_wire_body_413", Requirements: []string{"DOM-013", "API-004"}, Run: bulkUpsertWireBodyLimit},
			{Name: "limits_high_escaping_content_413", Requirements: []string{"DOM-013", "API-004"}, Run: bulkUpsertHighEscapingContent},
			{Name: "atomic_rollback", Requirements: []string{"API-004", "DOM-013"}, Run: bulkUpsertAtomicRollback},
			{Name: "atomic_rollback_cas_conflict_mid_batch", Requirements: []string{"API-004", "DOM-011"}, Run: bulkUpsertAtomicRollbackCASConflict},
			{Name: "omission_preservation", Requirements: []string{"API-004"}, Run: bulkUpsertOmissionPreservation},
			{Name: "key_creation_existing_namespace", Requirements: []string{"API-004"}, Run: bulkUpsertKeyCreationExistingNamespace},
			{Name: "per_value_base_revisions", Requirements: []string{"API-004", "DOM-011"}, Run: bulkUpsertPerValueBaseRevisions},
			{Name: "set_missing_null_cell", Requirements: []string{"API-004", "DOM-009"}, Run: bulkUpsertSetMissingNullCell},
			{Name: "set_missing_never_existing_key_no_presence", Requirements: []string{"API-004", "DOM-009"}, Run: bulkUpsertSetMissingNeverExistingKey},
			{Name: "set_missing_stale_base_revision_409", Requirements: []string{"API-004", "DOM-011"}, Run: bulkUpsertSetMissingStaleBaseRevision},
			{Name: "concurrent_retry_single_flight", Requirements: []string{"API-008"}, Run: bulkUpsertConcurrentRetry},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: bulkUpsertPayloadMismatch},
			{Name: "stale_revision_replay_ordering", Requirements: []string{"API-008", "DOM-011"}, Run: bulkUpsertStaleRevisionReplayOrdering},
			{Name: "recorded_failure_replay", Requirements: []string{"API-008"}, Run: bulkUpsertRecordedFailureReplay},
			{Name: "expiry_410_no_reexecution", Requirements: []string{"API-008"}, Run: bulkUpsertExpiry},
			{Name: "unsupported_media_type_415", Requirements: []string{"API-006"}, Run: bulkUpsertUnsupportedMediaType},
			{Name: "unsupported_schema_version_415", Requirements: []string{"API-006"}, Run: bulkUpsertUnsupportedSchemaVersion},
			{Name: "multi_namespace_authorization", Requirements: []string{"AUTH-003", "API-004"}, Run: bulkUpsertMultiNamespaceAuthorization},
			{Name: "ndjson_json_payload_hash_distinct", Requirements: []string{"API-008", "API-006"}, Run: bulkUpsertNDJSONJSONHashDistinct},
			// P3-005 round-1 must-add: negative parsing surface.
			{Name: "invalid_ndjson_item_records_400", Requirements: []string{"API-006"}, Run: bulkUpsertInvalidNDJSONItemRecords},
			{Name: "invalid_ndjson_header_records_400", Requirements: []string{"API-006"}, Run: bulkUpsertInvalidNDJSONHeaderRecords},
			{Name: "json_item_with_schema_version_400", Requirements: []string{"API-006"}, Run: bulkUpsertJSONItemWithSchemaVersion},
			{Name: "locale_set_mismatch_400", Requirements: []string{"API-006"}, Run: bulkUpsertLocaleSetMismatch},
			{Name: "target_mismatch_400", Requirements: []string{"API-006"}, Run: bulkUpsertTargetMismatch},
			{Name: "non_canonical_json_400", Requirements: []string{"API-006"}, Run: bulkUpsertNonCanonicalJSON},
			{Name: "ndjson_framing_violations_400", Requirements: []string{"API-006"}, Run: bulkUpsertNDJSONFramingViolations},
			{Name: "duplicate_cell_in_batch_400", Requirements: []string{"API-006", "DOM-013"}, Run: bulkUpsertDuplicateCellInBatch},
			{Name: "malformed_idempotency_key_400", Requirements: []string{"API-008"}, Run: bulkUpsertMalformedIdempotencyKey},
			{Name: "empty_items_array", Requirements: []string{"API-004"}, Run: bulkUpsertEmptyItemsArray},
			{Name: "audit_event_aggregate_counts", Requirements: []string{"API-004", "OPS-004"}, Run: bulkUpsertAuditEventAggregateCounts},
		},
	}
}

// ---- path + body helpers ----

func bulkUpsertPath(app, env string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/imports:upsert"
}

const (
	canonicalJSONMediaType   = "application/vnd.i18n.canonical+json; schema=1"
	canonicalNDJSONMediaType = "application/vnd.i18n.canonical+ndjson; schema=1"
)

// bulkUpsertItemJSON is one item of the canonical upsert-v1 JSON document:
// a namespace, key, values map (locale -> string|null), and baseRevisions map
// (locale -> revision string).
type bulkUpsertItemJSON struct {
	Namespace     string            `json:"namespace"`
	Key           string            `json:"key"`
	Values        map[string]any    `json:"values"`
	BaseRevisions map[string]string `json:"baseRevisions"`
}

// bulkUpsertJSONBody renders the canonical upsert-v1 JSON request body. The
// document is marshaled with encoding/json and then canonicalized through the
// production codec so the wire bytes are strict CJSONv1 (the handler rejects
// non-canonical input).
func bulkUpsertJSONBody(t *testing.T, app, env string, items []bulkUpsertItemJSON) string {
	t.Helper()
	document := map[string]any{
		"schemaVersion":             1,
		"kind":                      "upsert",
		"target":                    map[string]any{"application": app, "environment": env},
		"expectedStructureRevision": "0",
		"items":                     items,
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal bulk upsert body: %v", err)
	}
	// Canonicalize through the production codec so the wire bytes are strict
	// CJSONv1 (sorted keys, no whitespace) — the handler requires it.
	canonicalRaw, err := canonicalMarshalJSON(raw)
	if err != nil {
		t.Fatalf("canonicalize bulk upsert body: %v", err)
	}
	return string(canonicalRaw)
}

// bulkUpsertNDJSONBody renders the canonical NDJSON request body: one header
// record followed by one item record per entry, each terminated by LF
// including the final.
func bulkUpsertNDJSONBody(t *testing.T, app, env string, items []bulkUpsertItemJSON) string {
	t.Helper()
	header := map[string]any{
		"schemaVersion":             1,
		"kind":                      "upsert-ndjson-header",
		"target":                    map[string]any{"application": app, "environment": env},
		"expectedStructureRevision": "0",
	}
	headerRaw, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal NDJSON header: %v", err)
	}
	headerCanonical, err := canonicalMarshalJSON(headerRaw)
	if err != nil {
		t.Fatalf("canonicalize NDJSON header: %v", err)
	}
	var builder strings.Builder
	builder.Write(headerCanonical)
	builder.WriteByte('\n')
	for _, item := range items {
		record := map[string]any{
			"schemaVersion": 1,
			"kind":          "upsert-ndjson-item",
			"namespace":     item.Namespace,
			"key":           item.Key,
			"values":        item.Values,
			"baseRevisions": item.BaseRevisions,
		}
		recordRaw, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("marshal NDJSON item: %v", err)
		}
		recordCanonical, err := canonicalMarshalJSON(recordRaw)
		if err != nil {
			t.Fatalf("canonicalize NDJSON item: %v", err)
		}
		builder.Write(recordCanonical)
		builder.WriteByte('\n')
	}
	return builder.String()
}

// doBulkUpsert executes one POST imports:upsert request and returns the
// recorder.
func doBulkUpsert(t *testing.T, handler http.Handler, secret, app, env, body, contentType, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	headers := mergeHeaders(bearerAuth(secret), withIdempotencyKey(idemKey), map[string]string{"Content-Type": contentType})
	return doRequest(t, handler, http.MethodPost, bulkUpsertPath(app, env), body, headers)
}

// ---- cases ----

// bulkUpsertJSONLifecycle proves the canonical JSON bulk upsert over HTTP: a
// multi-namespace, multi-locale batch creates key presence and values
// atomically, returns the mutation-result envelope with truthful change
// counts, and reads back the exact bytes through the canonical read path.
func bulkUpsertJSONLifecycle(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkjson", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "hello", Values: map[string]any{"en": "Hello", "de": "Hallo"}, BaseRevisions: map[string]string{"en": "0", "de": "0"}},
		{Namespace: "admin", Key: "bye", Values: map[string]any{"en": "Bye"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("bulk upsert status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := assertMutationResult(t, recorder, translations.OperationBulkUpsert, false)
	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("mutation result missing (body %s)", recorder.Body.String())
	}
	counts, ok := result["changeCounts"].(map[string]any)
	if !ok {
		t.Fatalf("changeCounts missing (body %s)", recorder.Body.String())
	}
	if counts["createdKeys"] != float64(2) || counts["createdValues"] != float64(3) {
		t.Errorf("changeCounts = %v, want createdKeys=2 createdValues=3", counts)
	}

	// Read back the exact bytes through the canonical read path.
	for _, check := range []struct{ ns, key, locale, want string }{
		{"app", "hello", "en", "Hello"},
		{"app", "hello", "de", "Hallo"},
		{"admin", "bye", "en", "Bye"},
	} {
		recorder := getValue(t, handler, secret, app, "dev", check.ns, check.key, check.locale)
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s/%s/%s status = %d (body %s)", check.ns, check.key, check.locale, recorder.Code, recorder.Body.String())
		}
		valueDoc := decodeCanonical(t, recorder)
		if valueDoc["value"] != check.want || valueDoc["valueRevision"] != "1" {
			t.Errorf("GET %s/%s/%s = %v, want %q at revision 1", check.ns, check.key, check.locale, valueDoc, check.want)
		}
	}
}

// bulkUpsertNDJSONLifecycle proves the canonical NDJSON bulk upsert over
// HTTP: the header record plus item records commit the same atomic batch as
// the JSON encoding, with the NDJSON media type and record count bound into
// the API-008 payload hash.
func bulkUpsertNDJSONLifecycle(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkndjson", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertNDJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "ndjson.key", Values: map[string]any{"en": "NDJSON value"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalNDJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("NDJSON bulk upsert status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	assertMutationResult(t, recorder, translations.OperationBulkUpsert, false)

	recorder = getValue(t, handler, secret, app, "dev", "app", "ndjson.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "NDJSON value" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET after NDJSON upsert = %v, want NDJSON value at revision 1", valueDoc)
	}
}

// bulkUpsertLimitsValues proves the DOM-013 10,000-value limit on the HTTP
// surface: exactly 10,000 cells commit; 10,001 are rejected with 413
// bulk_limit_exceeded and write nothing.
func bulkUpsertLimitsValues(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulklimit", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Build a 10,000-cell batch: 10,000 distinct keys in one namespace, one
	// locale each.
	items := make([]bulkUpsertItemJSON, 0, domain.MaxBulkUpsertValues)
	for index := 0; index < domain.MaxBulkUpsertValues; index++ {
		key := "k" + strconv.Itoa(index)
		items = append(items, bulkUpsertItemJSON{
			Namespace:     "app",
			Key:           key,
			Values:        map[string]any{"en": "v"},
			BaseRevisions: map[string]string{"en": "0"},
		})
	}
	body := bulkUpsertJSONBody(t, app, "dev", items)
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("10,000-value bulk upsert status = %d, want 200 (body %.200s)", recorder.Code, recorder.Body.String())
	}

	// W1 (round-1): the accepted batch actually wrote all 10,000 rows.
	var acceptedCount int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "dev").Scan(&acceptedCount); err != nil {
		t.Fatalf("count dev values: %v", err)
	}
	if acceptedCount != domain.MaxBulkUpsertValues {
		t.Errorf("dev translation_values = %d after accepted 10,000-value batch, want %d", acceptedCount, domain.MaxBulkUpsertValues)
	}

	// 10,001 values: one more cell exceeds the limit.
	over := append(append([]bulkUpsertItemJSON(nil), items...), bulkUpsertItemJSON{
		Namespace: "app", Key: "overflow", Values: map[string]any{"en": "v"}, BaseRevisions: map[string]string{"en": "0"},
	})
	overBody := bulkUpsertJSONBody(t, app, "prod", over)
	recorder = doBulkUpsert(t, handler, secret, app, "prod", overBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusRequestEntityTooLarge, "bulk_limit_exceeded")

	// The rejected batch wrote nothing in prod.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "prod").Scan(&count); err != nil {
		t.Fatalf("count prod values: %v", err)
	}
	if count != 0 {
		t.Errorf("prod translation_values = %d after rejected over-limit batch, want 0", count)
	}
}

// bulkUpsertLimitsDecodedBytes proves the DOM-013 32-MiB decoded-JSON limit:
// a batch whose decoded content exceeds 32 MiB is rejected with 413
// bulk_limit_exceeded even when the value count is under 10,000.
func bulkUpsertLimitsDecodedBytes(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkbytes", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// 33 values of 1 MiB each = 33 MiB decoded > 32 MiB limit, but only 33
	// values (well under 10,000).
	items := make([]bulkUpsertItemJSON, 0, 33)
	huge := strings.Repeat("x", domain.MaxTranslationValueBytes)
	for index := 0; index < 33; index++ {
		items = append(items, bulkUpsertItemJSON{
			Namespace:     "app",
			Key:           "h" + strconv.Itoa(index),
			Values:        map[string]any{"en": huge},
			BaseRevisions: map[string]string{"en": "0"},
		})
	}
	body := bulkUpsertJSONBody(t, app, "dev", items)
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusRequestEntityTooLarge, "bulk_limit_exceeded")
}

// bulkUpsertAtomicRollback proves the all-or-nothing rule: a batch containing
// one item that references a missing namespace rolls back every other item —
// no key presence, no value, and no revision advance from the valid items.
func bulkUpsertAtomicRollback(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkrollback", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	revisionBefore := bulkEnvContentRevision(t, ctx, application.ID, "dev")

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "valid.key", Values: map[string]any{"en": "valid"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "nonexistent", Key: "invalid.key", Values: map[string]any{"en": "invalid"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	// The missing namespace is a recorded 404 known-failure outcome (the
	// domain store raises ErrNamespaceNotFound before any content write).
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("bulk upsert with missing namespace status = %d, want 404 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Nothing committed: no key, no value, no revision advance.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND translation_key = ?"),
		application.ID, "dev", "valid.key").Scan(&count); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_keys carries valid.key after rollback, want 0 rows")
	}
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ? AND translation_key = ?"),
		application.ID, "dev", "valid.key").Scan(&count); err != nil {
		t.Fatalf("count values: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_values carries valid.key after rollback, want 0 rows")
	}
	if got := bulkEnvContentRevision(t, ctx, application.ID, "dev"); got != revisionBefore {
		t.Errorf("content revision = %d after rollback, want %d (unchanged)", got, revisionBefore)
	}
}

// bulkUpsertOmissionPreservation proves API-004's omission rule: a batch that
// lists only some cells never deletes or modifies the omitted keys and
// values — they remain byte-identical.
func bulkUpsertOmissionPreservation(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkomit", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed two keys with values.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "keep.me", Values: map[string]any{"en": "keep-en", "de": "keep-de"}, BaseRevisions: map[string]string{"en": "0", "de": "0"}},
		{Namespace: "app", Key: "other.key", Values: map[string]any{"en": "other"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed bulk upsert status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// A second batch touches only keep.me/en — the omitted keep.me/de and
	// other.key/en must remain untouched.
	updateBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "keep.me", Values: map[string]any{"en": "updated-en"}, BaseRevisions: map[string]string{"en": "1"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", updateBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("update bulk upsert status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// The omitted cells are preserved byte-identical at their original
	// versions.
	for _, check := range []struct{ key, locale, want, wantRevision string }{
		{"keep.me", "de", "keep-de", "1"},
		{"other.key", "en", "other", "1"},
	} {
		recorder := getValue(t, handler, secret, app, "dev", "app", check.key, check.locale)
		valueDoc := decodeCanonical(t, recorder)
		if valueDoc["value"] != check.want || valueDoc["valueRevision"] != check.wantRevision {
			t.Errorf("GET %s/%s = %v, want %q at revision %s (omission must preserve)", check.key, check.locale, valueDoc, check.want, check.wantRevision)
		}
	}
	// The updated cell advanced to version 2.
	recorder = getValue(t, handler, secret, app, "dev", "app", "keep.me", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "updated-en" || valueDoc["valueRevision"] != "2" {
		t.Errorf("GET keep.me/en = %v, want updated-en at revision 2", valueDoc)
	}
}

// bulkUpsertKeyCreationExistingNamespace proves API-004's key-creation rule:
// a batch creates key presence in an existing namespace, and a batch that
// references a missing namespace is rejected without creating anything.
func bulkUpsertKeyCreationExistingNamespace(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkkeys", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Key creation in the existing "app" namespace succeeds.
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "brand.new", Values: map[string]any{"en": "new"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("key creation status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "brand.new"), "", bearerAuth(secret))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET created key status = %d, want 200", recorder.Code)
	}

	// Key creation in a missing namespace is rejected (404) and creates
	// nothing.
	body = bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "ghost", Key: "no.key", Values: map[string]any{"en": "x"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("missing-namespace key creation status = %d, want 404 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkUpsertPerValueBaseRevisions proves the API-004 per-value compare-and-
// swap: each cell's baseRevision must match the stored per-value version (0
// requires missing). A stale base revision records a 409 revision_conflict
// that writes nothing; a matching base revision commits.
func bulkUpsertPerValueBaseRevisions(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkcas", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value at version 1.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "cas.key", Values: map[string]any{"en": "v1"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// A stale base revision (0, but the stored version is 1) records a 409
	// revision_conflict and writes nothing.
	staleBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "cas.key", Values: map[string]any{"en": "v2-stale"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", staleBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("stale base revision status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	// The stored value is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "cas.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "v1" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET after stale conflict = %v, want v1 at revision 1", valueDoc)
	}

	// A matching base revision (1) commits and advances to version 2.
	goodBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "cas.key", Values: map[string]any{"en": "v2"}, BaseRevisions: map[string]string{"en": "1"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", goodBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("matching base revision status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getValue(t, handler, secret, app, "dev", "app", "cas.key", "en")
	valueDoc = decodeCanonical(t, recorder)
	if valueDoc["value"] != "v2" || valueDoc["valueRevision"] != "2" {
		t.Errorf("GET after CAS update = %v, want v2 at revision 2", valueDoc)
	}

	// A nonzero base revision on a missing cell conflicts (0 requires
	// missing).
	missingBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "never.written", Values: map[string]any{"en": "x"}, BaseRevisions: map[string]string{"en": "5"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", missingBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("nonzero base on missing cell status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkUpsertSetMissingNullCell proves the canonical null cell: a null value
// returns a present value to missing (DOM-009) while key presence remains,
// and a null on an already-missing cell is an actual-change no-op.
func bulkUpsertSetMissingNullCell(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulknull", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "null.key", Values: map[string]any{"en": "present", "de": "auch"}, BaseRevisions: map[string]string{"en": "0", "de": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Set en to null (missing) with the correct base revision 1; leave de
	// omitted (preserved).
	nullBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "null.key", Values: map[string]any{"en": nil}, BaseRevisions: map[string]string{"en": "1"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", nullBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("set-missing status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	result := doc["result"].(map[string]any)
	counts := result["changeCounts"].(map[string]any)
	if counts["deletedValues"] != float64(1) {
		t.Errorf("changeCounts = %v, want deletedValues=1", counts)
	}

	// en is now missing (value=null, revision 0); de is preserved; key
	// presence remains.
	recorder = getValue(t, handler, secret, app, "dev", "app", "null.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != nil || valueDoc["valueRevision"] != "0" {
		t.Errorf("GET null.key/en after set-missing = %v, want value=null revision=0", valueDoc)
	}
	recorder = getValue(t, handler, secret, app, "dev", "app", "null.key", "de")
	valueDoc = decodeCanonical(t, recorder)
	if valueDoc["value"] != "auch" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET null.key/de after set-missing = %v, want auch at revision 1 (preserved)", valueDoc)
	}
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "null.key"), "", bearerAuth(secret))
	if recorder.Code != http.StatusOK {
		t.Errorf("GET key presence after set-missing status = %d, want 200 (key presence remains)", recorder.Code)
	}

	// A null on an already-missing cell is an actual-change no-op.
	noopBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "null.key", Values: map[string]any{"en": nil}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", noopBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("set-missing no-op status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkUpsertConcurrentRetry proves the API-008 single-flight on the bulk path:
// concurrent callers with the same ULID and the same payload execute exactly
// once — the per-value versions advance exactly once — and every other caller
// replays the original result.
func bulkUpsertConcurrentRetry(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkflight", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "flight.key", Values: map[string]any{"en": "single"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	idemKey := fixture.nextKey(t, ctx)

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firsts, replays, failures int
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
			mu.Lock()
			defer mu.Unlock()
			if recorder.Code != http.StatusOK {
				failures++
				return
			}
			if recorder.Header().Get("Idempotency-Replayed") == "true" {
				replays++
			} else {
				firsts++
			}
		}()
	}
	wg.Wait()
	if failures != 0 {
		t.Errorf("failures = %d, want 0", failures)
	}
	if firsts != 1 {
		t.Errorf("first executions = %d, want exactly 1 (single-flight)", firsts)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}
	// The value advanced exactly once.
	recorder := getValue(t, handler, secret, app, "dev", "app", "flight.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "single" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value = %v, want single at revision 1 (exactly one execution)", valueDoc)
	}
}

// bulkUpsertPayloadMismatch proves API-008 payload mismatch on the bulk path:
// a reused ULID with a different body (different value, different base
// revision, different target environment) is a 409 idempotency_payload_
// mismatch from the primitive — never a silent rewrite.
func bulkUpsertPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkmismatch", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "mm.key", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first bulk upsert status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Same key, different value.
	changedValue := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "mm.key", Values: map[string]any{"en": "changed"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", changedValue, canonicalJSONMediaType, idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// Same key, different base revision.
	changedBase := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "mm.key", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "1"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", changedBase, canonicalJSONMediaType, idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// Same key, different target environment.
	changedEnv := bulkUpsertJSONBody(t, app, "prod", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "mm.key", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "prod", changedEnv, canonicalJSONMediaType, idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// The mismatches wrote nothing: the stored row is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "mm.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after mismatches = %v, want once at revision 1", valueDoc)
	}
}

// bulkUpsertStaleRevisionReplayOrdering proves the API-008 ordering rule on
// the bulk path: the completed-record lookup precedes the per-value base-
// revision checks, so an own-commit retry (same ULID, same base revision,
// same payload) replays the original result without re-checking the now-stale
// base revision and without rewriting.
func bulkUpsertStaleRevisionReplayOrdering(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkreplay", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "replay.key", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first bulk upsert status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// The base revision 0 is now stale (the stored version is 1, advanced by
	// this very request's own commit). The retry must replay, not conflict.
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("own-commit retry status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true (completed-record lookup must precede the stale base-revision check)", got)
	}
	doc := decodeCanonical(t, recorder)
	if doc["kind"] != "idempotent-replay" {
		t.Errorf("retry envelope kind = %v, want idempotent-replay", doc["kind"])
	}
	// No rewrite: the stored value is still at version 1.
	recorder = getValue(t, handler, secret, app, "dev", "app", "replay.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after own-commit retry = %v, want once at revision 1 (no rewrite)", valueDoc)
	}
}

// bulkUpsertExpiry proves the API-008 expiry boundary on the bulk path: one
// instant before the boundary the same ULID replays; exactly at the boundary
// it returns 410 idempotency_key_expired as a pre-execution error and never
// re-executes the write.
func bulkUpsertExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkexpiry", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	idemKey := fixture.nextKey(t, ctx)
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "expiry.key", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first bulk upsert status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	keyULID, err := idempotency.ParseULID(idemKey)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK || recorder.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("just before expiry = status %d replayed %q, want 200 replayed=true",
			recorder.Code, recorder.Header().Get("Idempotency-Replayed"))
	}

	ctx.Clock.Set(expiry)
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	requireAPIError(t, recorder, http.StatusGone, "idempotency_key_expired")
	// No re-execution: the stored value is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "expiry.key", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "once" || valueDoc["valueRevision"] != "1" {
		t.Errorf("stored value after expiry = %v, want once at revision 1 (no re-execution)", valueDoc)
	}
}

// bulkUpsertUnsupportedMediaType proves API-006's canonical-imports-only rule
// on the wire: any media type other than the two versioned canonical types is
// a 415 unsupported_media_type.
func bulkUpsertUnsupportedMediaType(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkmedia", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "media.key", Values: map[string]any{"en": "x"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	for _, contentType := range []string{"application/json", "text/plain", "application/vnd.i18n.canonical+json"} {
		recorder := doBulkUpsert(t, handler, secret, app, "dev", body, contentType, fixture.nextKey(t, ctx))
		requireAPIError(t, recorder, http.StatusUnsupportedMediaType, "unsupported_media_type")
	}
}

// bulkUpsertMultiNamespaceAuthorization proves the AUTH-003 scope matrix on
// the bulk path: content.write is required at EVERY distinct namespace the
// batch touches — a caller holding a grant on only one of the batch's
// namespaces is denied, and the denial writes nothing.
func bulkUpsertMultiNamespaceAuthorization(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.setupApp(t, "bulkauthz")
	app := application.Slug
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)

	// A key holding content.write on the application scope covers both
	// namespaces and succeeds.
	fullSecret := fixture.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeContentWrite)
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "authz.key", Values: map[string]any{"en": "x"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "admin", Key: "authz.key", Values: map[string]any{"en": "y"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, fullSecret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("application-scope bulk upsert status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// A key holding NO grants is denied (403) and writes nothing.
	noGrantSecret := fixture.addAPIKey(t, application)
	recorder = doBulkUpsert(t, handler, noGrantSecret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// W3 (round-1): a caller holding a grant on only ONE of the batch's
	// namespaces is denied — the batch spans app+admin, so a namespace-scoped
	// grant on "app" alone must not authorize the "admin" item. The
	// namespace-scoped grant uses the ns:<env>:<ns>:<scope> grant format the
	// P2-009 action-specific-authorization case establishes.
	nsKeyID, nsSecret := fixture.createAPIKey(t, application.ID, "ns-scoped-bulk")
	fixture.grantAPIKey(t, application.ID, nsKeyID, domain.Scope("ns:dev:app:content.read"))
	fixture.grantAPIKey(t, application.ID, nsKeyID, domain.Scope("ns:dev:app:content.write"))
	nsScopedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "ns.key", Values: map[string]any{"en": "x"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "admin", Key: "ns.key", Values: map[string]any{"en": "y"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, nsSecret, app, "dev", nsScopedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	// The namespace-scoped grant authorizes the "app" item but not the
	// "admin" item; AuthorizeDirect fails the WHOLE request with 403
	// scope_exceeded when some resources are authorized but others exceed
	// the grant scope (reqscope enforcer contract — distinct from
	// permission_denied, which is the nothing-authorized case).
	requireAPIError(t, recorder, http.StatusForbidden, "scope_exceeded")
	// Nothing was written by the denied caller.
	var deniedCount int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ? AND translation_key = ?"),
		application.ID, "dev", "ns.key").Scan(&deniedCount); err != nil {
		t.Fatalf("count ns.key values: %v", err)
	}
	if deniedCount != 0 {
		t.Errorf("translation_values carries ns.key after namespace-scoped denial, want 0 rows")
	}
}

// bulkUpsertNDJSONJSONHashDistinct proves the OpenAPI contract rule that JSON
// and NDJSON encodings of the same cells are distinct idempotency payloads:
// the same ULID with the same cells but a different media type is a 409
// payload mismatch, because the media type is part of the canonical payload
// hash.
func bulkUpsertNDJSONJSONHashDistinct(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkhash", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	items := []bulkUpsertItemJSON{
		{Namespace: "app", Key: "hash.key", Values: map[string]any{"en": "same"}, BaseRevisions: map[string]string{"en": "0"}},
	}
	idemKey := fixture.nextKey(t, ctx)

	// First execution via JSON.
	jsonBody := bulkUpsertJSONBody(t, app, "dev", items)
	recorder := doBulkUpsert(t, handler, secret, app, "dev", jsonBody, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("JSON first execution status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Same ULID, same cells, NDJSON encoding: a different payload hash, so a
	// 409 payload mismatch — the two encodings are not interchangeable for
	// retry.
	ndjsonBody := bulkUpsertNDJSONBody(t, app, "dev", items)
	recorder = doBulkUpsert(t, handler, secret, app, "dev", ndjsonBody, canonicalNDJSONMediaType, idemKey)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")

	// The reverse order is also a mismatch: a fresh ULID first executed via
	// NDJSON, then replayed via JSON.
	idemKey2 := fixture.nextKey(t, ctx)
	ndjsonBodyProd := bulkUpsertNDJSONBody(t, app, "prod", items)
	recorder = doBulkUpsert(t, handler, secret, app, "prod", ndjsonBodyProd, canonicalNDJSONMediaType, idemKey2)
	if recorder.Code != http.StatusOK {
		t.Fatalf("NDJSON first execution status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	jsonBodyProd := bulkUpsertJSONBody(t, app, "prod", items)
	recorder = doBulkUpsert(t, handler, secret, app, "prod", jsonBodyProd, canonicalJSONMediaType, idemKey2)
	requireAPIError(t, recorder, http.StatusConflict, "idempotency_payload_mismatch")
}

// bulkEnvContentRevision reads the environment content revision directly
// from the database for rollback assertions.
func bulkEnvContentRevision(t *testing.T, ctx *Context, applicationID, environmentSlug string) int64 {
	t.Helper()
	var revision int64
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT content_revision FROM environments WHERE application_id = ? AND slug = ?"),
		applicationID, environmentSlug).Scan(&revision); err != nil {
		t.Fatalf("read content revision: %v", err)
	}
	return revision
}

// canonicalMarshalJSON canonicalizes a JSON document through the production
// canonical codec, so test request bodies are strict CJSONv1. It parses with
// canonical.Parse (which produces the canonical Number/Object/Array types the
// marshaler accepts) rather than encoding/json (which produces float64).
func canonicalMarshalJSON(raw []byte) ([]byte, error) {
	document, err := canonical.Parse(raw)
	if err != nil {
		return nil, err
	}
	return canonical.Marshal(document)
}

// ---- P3-005 round-1 must-add cases ----

// bulkUpsertNDJSONMultiItem proves multi-item NDJSON streams: a header
// record followed by SEVERAL item records commits all of them atomically
// (round-1 tests must-add 10: the original suite sent exactly one item
// record per stream).
func bulkUpsertNDJSONMultiItem(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkmulti", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertNDJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "multi.a", Values: map[string]any{"en": "A"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "app", Key: "multi.b", Values: map[string]any{"en": "B", "de": "B-de"}, BaseRevisions: map[string]string{"en": "0", "de": "0"}},
		{Namespace: "admin", Key: "multi.c", Values: map[string]any{"en": "C"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalNDJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("multi-item NDJSON status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	result := doc["result"].(map[string]any)
	counts := result["changeCounts"].(map[string]any)
	if counts["createdKeys"] != float64(3) || counts["createdValues"] != float64(4) {
		t.Errorf("changeCounts = %v, want createdKeys=3 createdValues=4", counts)
	}
	for _, check := range []struct{ ns, key, locale, want string }{
		{"app", "multi.a", "en", "A"},
		{"app", "multi.b", "en", "B"},
		{"app", "multi.b", "de", "B-de"},
		{"admin", "multi.c", "en", "C"},
	} {
		recorder := getValue(t, handler, secret, app, "dev", check.ns, check.key, check.locale)
		valueDoc := decodeCanonical(t, recorder)
		if valueDoc["value"] != check.want {
			t.Errorf("GET %s/%s/%s = %v, want %q", check.ns, check.key, check.locale, valueDoc, check.want)
		}
	}
}

// bulkUpsertLimitsDecodedBytesExactBoundary proves the DOM-013 32-MiB
// decoded-JSON boundary is inclusive: a batch at exactly 32 MiB decoded
// commits, one byte over is rejected (round-1 W2: the original case only
// tested 33 MiB, never the exact boundary).
func bulkUpsertLimitsDecodedBytesExactBoundary(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkboundary", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Build a batch at exactly 32 MiB decoded: 32 values tuned to hit
	// exactly MaxBulkUpsertDecodedBytes. The decoded accounting sums
	// len(namespace)+len(key)+len(locale)+len(value) per item. With
	// fixed-width keys "k000".."k031" (4 bytes each), per-item overhead is
	// 3 ("app") + 4 (key) + 2 ("en") = 9 bytes.
	// 31 items at 1 MiB: 31 × (1048576 + 9) = 31 × 1048585 = 32506135
	// Remaining budget: 33554432 - 32506135 = 1048297
	// 32nd item value bytes: 1048297 - 9 = 1048288
	items := make([]bulkUpsertItemJSON, 0, 32)
	for index := 0; index < 31; index++ {
		items = append(items, bulkUpsertItemJSON{
			Namespace:     "app",
			Key:           fmt.Sprintf("k%03d", index),
			Values:        map[string]any{"en": strings.Repeat("x", domain.MaxTranslationValueBytes)},
			BaseRevisions: map[string]string{"en": "0"},
		})
	}
	const overheadPerItem = 3 + 4 + 2 // "app" + "kNNN" + "en"
	remainingValueBytes := domain.MaxBulkUpsertDecodedBytes - 31*(domain.MaxTranslationValueBytes+overheadPerItem) - overheadPerItem
	items = append(items, bulkUpsertItemJSON{
		Namespace:     "app",
		Key:           "k031",
		Values:        map[string]any{"en": strings.Repeat("x", remainingValueBytes)},
		BaseRevisions: map[string]string{"en": "0"},
	})
	body := bulkUpsertJSONBody(t, app, "dev", items)
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("exact-boundary batch status = %d, want 200 (body %.200s)", recorder.Code, recorder.Body.String())
	}

	// One byte over: add one more byte to the last value.
	overItems := make([]bulkUpsertItemJSON, len(items))
	copy(overItems, items)
	overItems[len(overItems)-1] = bulkUpsertItemJSON{
		Namespace:     "app",
		Key:           "k031",
		Values:        map[string]any{"en": strings.Repeat("x", remainingValueBytes+1)},
		BaseRevisions: map[string]string{"en": "0"},
	}
	overBody := bulkUpsertJSONBody(t, app, "prod", overItems)
	recorder = doBulkUpsert(t, handler, secret, app, "prod", overBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusRequestEntityTooLarge, "bulk_limit_exceeded")
	// Nothing was written in prod.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "prod").Scan(&count); err != nil {
		t.Fatalf("count prod values: %v", err)
	}
	if count != 0 {
		t.Errorf("prod translation_values = %d after rejected over-boundary batch, want 0", count)
	}
}

// bulkUpsertWireBodyLimit proves the 64 MiB wire body limit (P3-005 round-1
// M1): a request body beyond maxBulkUpsertBodyBytes is a 413
// payload_too_large before any parsing.
func bulkUpsertWireBodyLimit(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkwire", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Build a body just over 64 MiB: a valid JSON document with one huge
	// string field that pushes the wire size past the limit. The content is
	// irrelevant — the wire bound fires before parsing.
	huge := strings.Repeat("x", (64<<20)+1)
	body := `{"schemaVersion":1,"kind":"upsert","target":{"application":"` + app + `","environment":"dev"},"expectedStructureRevision":"0","items":[{"namespace":"app","key":"k","values":{"en":"` + huge + `"},"baseRevisions":{"en":"0"}}]}`
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusRequestEntityTooLarge, "payload_too_large")
}

// bulkUpsertHighEscapingContent proves the ADR-0012 "whichever limit is
// reached first" rule for high-escaping content (P3-005 round-2 F2): a batch
// whose DECODED size is under 32 MiB but whose WIRE size exceeds 64 MiB
// because control characters escape to 6-byte \u00XX sequences is rejected
// 413 payload_too_large — the wire limit reached first. The round-1 prose
// falsely claimed the 64 MiB bound "admits every valid batch"; this case
// pins the actual behavior.
func bulkUpsertHighEscapingContent(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkescaping", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Build a batch of control-character values. Each U+0001 byte is 1 byte
	// decoded but 6 bytes on the wire (\u0001). With 12 values of 1 MiB
	// each:
	//   - decoded: 12 × (3 + 4 + 2 + 1048576) ≈ 12.6 MiB (under 32 MiB ✓)
	//   - wire:    12 × 1048576 × 6 ≈ 72 MiB (over 64 MiB ✓)
	// The wire limit is reached first → 413 payload_too_large.
	//
	// The body is constructed as raw wire bytes (already in canonical escaped
	// form) to avoid building a 72 MiB Go data structure through the
	// marshaler.
	const valueCount = 12
	const valueBytes = domain.MaxTranslationValueBytes   // 1 MiB per value
	escapedValue := strings.Repeat(`\u0001`, valueBytes) // 6 wire bytes per decoded byte

	var builder strings.Builder
	builder.WriteString(`{"expectedStructureRevision":"0","items":[`)
	for i := 0; i < valueCount; i++ {
		if i > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(`{"baseRevisions":{"en":"0"},"key":"k`)
		builder.WriteString(strconv.Itoa(i))
		builder.WriteString(`","namespace":"app","values":{"en":"`)
		builder.WriteString(escapedValue)
		builder.WriteString(`"}}`)
	}
	builder.WriteString(`],"kind":"upsert","schemaVersion":1,"target":{"application":"`)
	builder.WriteString(app)
	builder.WriteString(`","environment":"dev"}}`)
	body := builder.String()

	// Sanity: the wire body must exceed 64 MiB for this test to be meaningful.
	if len(body) <= 64<<20 {
		t.Fatalf("test body = %d bytes, want > %d (64 MiB) — adjust valueCount", len(body), 64<<20)
	}

	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusRequestEntityTooLarge, "payload_too_large")

	// Nothing was written — the wire limit fired before any parsing.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "dev").Scan(&count); err != nil {
		t.Fatalf("count values: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_values = %d after wire-limit rejection, want 0", count)
	}
}

// bulkUpsertAtomicRollbackCASConflict proves all-or-nothing via a
// compare-and-swap conflict mid-batch (round-1 must-add 13): a batch with one
// valid item and one stale-base-revision item rolls back everything — the
// valid item's key and value are never written.
func bulkUpsertAtomicRollbackCASConflict(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkcasrollback", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value at version 1.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "existing", Values: map[string]any{"en": "v1"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	revisionBefore := bulkEnvContentRevision(t, ctx, application.ID, "dev")

	// Batch: one valid new item + one stale CAS item (base 0, stored is 1).
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "valid.new", Values: map[string]any{"en": "valid"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "app", Key: "existing", Values: map[string]any{"en": "v2"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("CAS conflict mid-batch status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}

	// The valid item was NOT written (all-or-nothing).
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND translation_key = ?"),
		application.ID, "dev", "valid.new").Scan(&count); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_keys carries valid.new after CAS-conflict rollback, want 0 rows")
	}
	// The seeded value is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "existing", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "v1" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET existing/en = %v, want v1 at revision 1 (untouched)", valueDoc)
	}
	// No revision advance.
	if got := bulkEnvContentRevision(t, ctx, application.ID, "dev"); got != revisionBefore {
		t.Errorf("content revision = %d after CAS-conflict rollback, want %d", got, revisionBefore)
	}
}

// bulkUpsertSetMissingNeverExistingKey proves set-missing on a never-existing
// key does NOT create key presence (round-1 must-add 11): the null cell is an
// actual-change no-op and no translation_keys row appears.
func bulkUpsertSetMissingNeverExistingKey(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulknever", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "never.existed", Values: map[string]any{"en": nil}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("set-missing on never-existing key status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	// No key-presence row was created.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND translation_key = ?"),
		application.ID, "dev", "never.existed").Scan(&count); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_keys carries never.existed after set-missing, want 0 rows (set-missing must not create key presence)")
	}
	// The key reads as not-found.
	recorder = doRequest(t, handler, http.MethodGet, keyPath(app, "dev", "app", "never.existed"), "", bearerAuth(secret))
	if recorder.Code != http.StatusNotFound {
		t.Errorf("GET never.existed status = %d, want 404 (key presence was not created)", recorder.Code)
	}
}

// bulkUpsertSetMissingStaleBaseRevision proves set-missing with a stale base
// revision is a 409 conflict that writes nothing (round-1 must-add 12).
func bulkUpsertSetMissingStaleBaseRevision(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulknullstale", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value at version 1.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "stale.null", Values: map[string]any{"en": "present"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// Set-missing with base revision 0 (stale — stored version is 1).
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "stale.null", Values: map[string]any{"en": nil}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("set-missing with stale base status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	// The value is untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "stale.null", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "present" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET stale.null/en = %v, want present at revision 1 (untouched)", valueDoc)
	}
}

// bulkUpsertRecordedFailureReplay proves a recorded failure (409 CAS
// conflict) replays with Idempotency-Replayed: true on retry (round-1
// must-add 14): the conflict outcome is recorded, so the same ULID replays
// the 409 rather than re-executing.
func bulkUpsertRecordedFailureReplay(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkreplayfail", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed a value at version 1.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "replay.fail", Values: map[string]any{"en": "v1"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}

	// First execution: stale base revision → recorded 409.
	idemKey := fixture.nextKey(t, ctx)
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "replay.fail", Values: map[string]any{"en": "v2"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("first conflict status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("first execution Idempotency-Replayed = %q, want false", got)
	}

	// Retry with the same ULID: replays the recorded 409.
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, idemKey)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("replay status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("replay Idempotency-Replayed = %q, want true (recorded failure replays)", got)
	}
	doc := decodeCanonical(t, recorder)
	if doc["kind"] != "idempotent-replay" {
		t.Errorf("replay envelope kind = %v, want idempotent-replay", doc["kind"])
	}
	if doc["originalStatus"] != float64(409) {
		t.Errorf("replay originalStatus = %v, want 409", doc["originalStatus"])
	}
	// The value is still untouched.
	recorder = getValue(t, handler, secret, app, "dev", "app", "replay.fail", "en")
	valueDoc := decodeCanonical(t, recorder)
	if valueDoc["value"] != "v1" || valueDoc["valueRevision"] != "1" {
		t.Errorf("GET replay.fail/en = %v, want v1 at revision 1 (never rewritten)", valueDoc)
	}
}

// bulkUpsertUnsupportedSchemaVersion proves schema=2 is a 415 (round-1
// must-add 7): only schema=1 is accepted on the canonical media types.
func bulkUpsertUnsupportedSchemaVersion(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkschema2", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "k", Values: map[string]any{"en": "v"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	for _, contentType := range []string{
		"application/vnd.i18n.canonical+json; schema=2",
		"application/vnd.i18n.canonical+ndjson; schema=2",
	} {
		recorder := doBulkUpsert(t, handler, secret, app, "dev", body, contentType, fixture.nextKey(t, ctx))
		requireAPIError(t, recorder, http.StatusUnsupportedMediaType, "unsupported_media_type")
	}
}

// bulkUpsertInvalidNDJSONItemRecords proves invalid NDJSON item records are
// rejected with 400 and nothing is written (round-1 B1 verification: the
// original code returned 200 OK with an empty body because the item callback
// returned the sentinel without writing a response).
func bulkUpsertInvalidNDJSONItemRecords(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkb1", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	header := `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"

	cases := []struct {
		name   string
		record string
	}{
		{"unknown_field", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"unknownField":"x","values":{"en":"v"}}` + "\n"},
		{"missing_kind", `{"baseRevisions":{"en":"0"},"key":"k","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"},
		{"wrong_kind", `{"baseRevisions":{"en":"0"},"key":"k","kind":"wrong-kind","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"},
		{"missing_schema_version", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","values":{"en":"v"}}` + "\n"},
		{"locale_set_mismatch", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v","de":"w"}}` + "\n"},
		{"bad_base_revision", `{"baseRevisions":{"en":"abc"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"},
		{"negative_base_revision", `{"baseRevisions":{"en":"-1"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"},
		{"numeric_value_cell", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":42}}` + "\n"},
		{"missing_values", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1}` + "\n"},
		{"missing_base_revisions", `{"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"},
		{"empty_values", `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{}}` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doBulkUpsert(t, handler, secret, app, "dev", header+tc.record, canonicalNDJSONMediaType, fixture.nextKey(t, ctx))
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body %s) — B1: must not be 200 with empty body", recorder.Code, recorder.Body.String())
			}
			if recorder.Body.Len() == 0 {
				t.Errorf("empty body with status %d — B1: the error response must be written", recorder.Code)
			}
		})
	}
	// Nothing was written by any of the rejected requests.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "dev").Scan(&count); err != nil {
		t.Fatalf("count values: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_values = %d after rejected NDJSON items, want 0", count)
	}
}

// bulkUpsertInvalidNDJSONHeaderRecords proves invalid NDJSON HEADER records
// are rejected with 400 (round-2 minor: the original suite tested invalid
// item records but not invalid header records). Covers wrong kind, target
// mismatch, unknown field, missing schemaVersion, and bad
// expectedStructureRevision — all with valid NDJSON framing.
func bulkUpsertInvalidNDJSONHeaderRecords(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkb1hdr", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	validItem := `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"

	cases := []struct {
		name   string
		header string
	}{
		{"wrong_kind", `{"expectedStructureRevision":"0","kind":"upsert","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"},
		{"target_environment_mismatch", `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"prod"}}` + "\n"},
		{"target_application_mismatch", `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"other","environment":"dev"}}` + "\n"},
		{"unknown_field", `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"},"unknownField":"x"}` + "\n"},
		{"missing_schema_version", `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","target":{"application":"` + app + `","environment":"dev"}}` + "\n"},
		{"bad_expected_structure_revision", `{"expectedStructureRevision":"abc","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"},
		{"missing_target", `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1}` + "\n"},
		{"items_field_on_header", `{"expectedStructureRevision":"0","items":[],"kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doBulkUpsert(t, handler, secret, app, "dev", tc.header+validItem, canonicalNDJSONMediaType, fixture.nextKey(t, ctx))
			requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
		})
	}
	// Nothing was written by any of the rejected requests.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "dev").Scan(&count); err != nil {
		t.Fatalf("count values: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_values = %d after rejected NDJSON headers, want 0", count)
	}
}

// bulkUpsertJSONItemWithSchemaVersion proves a JSON item carrying a
// schemaVersion field is rejected (round-1 must-add 2): JSON items have
// exactly {namespace, key, values, baseRevisions} — schemaVersion and kind
// live on the document header, not on items.
func bulkUpsertJSONItemWithSchemaVersion(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkjsonsv", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Build a JSON document where an item carries schemaVersion (invalid).
	raw := `{"expectedStructureRevision":"0","items":[{"baseRevisions":{"en":"0"},"key":"k","namespace":"app","schemaVersion":1,"values":{"en":"v"}}],"kind":"upsert","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"
	recorder := doBulkUpsert(t, handler, secret, app, "dev", raw, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// bulkUpsertLocaleSetMismatch proves the values and baseRevisions maps must
// carry exactly the same locale set (round-1 must-add 3).
func bulkUpsertLocaleSetMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulklocalemismatch", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// values has {en, de} but baseRevisions has only {en}.
	raw := `{"expectedStructureRevision":"0","items":[{"baseRevisions":{"en":"0"},"key":"k","namespace":"app","values":{"de":"w","en":"v"}}],"kind":"upsert","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"
	recorder := doBulkUpsert(t, handler, secret, app, "dev", raw, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Reverse: baseRevisions has {en, de} but values has only {en}.
	raw = `{"expectedStructureRevision":"0","items":[{"baseRevisions":{"de":"0","en":"0"},"key":"k","namespace":"app","values":{"en":"v"}}],"kind":"upsert","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"
	recorder = doBulkUpsert(t, handler, secret, app, "dev", raw, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// bulkUpsertTargetMismatch proves the body target must match the path
// parameters (round-1 must-add 4): a body targeting a different application
// or environment than the URL is a 400.
func bulkUpsertTargetMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulktargetmm", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Body targets a different environment than the URL path.
	body := bulkUpsertJSONBody(t, app, "prod", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "k", Values: map[string]any{"en": "v"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Body targets a different application than the URL path.
	body = bulkUpsertJSONBody(t, "other-app", "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "k", Values: map[string]any{"en": "v"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// bulkUpsertNonCanonicalJSON proves non-canonical JSON is rejected (round-1
// must-add 5): pretty-printed JSON with whitespace is not CJSONv1.
func bulkUpsertNonCanonicalJSON(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulknoncanon", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Pretty-printed JSON (whitespace, unsorted keys) is not canonical.
	raw := "{\n  \"schemaVersion\": 1,\n  \"kind\": \"upsert\",\n  \"target\": {\"application\": \"" + app + "\", \"environment\": \"dev\"},\n  \"expectedStructureRevision\": \"0\",\n  \"items\": []\n}\n"
	recorder := doBulkUpsert(t, handler, secret, app, "dev", raw, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("non-canonical JSON status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkUpsertNDJSONFramingViolations proves NDJSON framing violations are
// rejected (round-1 must-add 6): missing final LF, CRLF, and blank lines are
// all invalid framing.
func bulkUpsertNDJSONFramingViolations(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkframing", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	header := `{"expectedStructureRevision":"0","kind":"upsert-ndjson-header","schemaVersion":1,"target":{"application":"` + app + `","environment":"dev"}}` + "\n"
	item := `{"baseRevisions":{"en":"0"},"key":"k","kind":"upsert-ndjson-item","namespace":"app","schemaVersion":1,"values":{"en":"v"}}` + "\n"

	cases := []struct {
		name string
		body string
		code string
	}{
		{"missing_final_lf", header + item[:len(item)-1], "invalid_ndjson"}, // strip the final LF
		{"crlf", header[:len(header)-1] + "\r\n" + item, "invalid_ndjson"},
		{"blank_line", header + "\n" + item, "invalid_ndjson"},
		{"empty_input", "", "validation_failed"}, // empty body → readBulkUpsertBody intercepts before ReadNDJSON (round-2 minor: taxonomy resolved — empty body is validation_failed, NDJSON framing errors are invalid_ndjson)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doBulkUpsert(t, handler, secret, app, "dev", tc.body, canonicalNDJSONMediaType, fixture.nextKey(t, ctx))
			requireAPIError(t, recorder, http.StatusBadRequest, tc.code)
		})
	}
}

// bulkUpsertDuplicateCellInBatch proves a duplicate (namespace, key, locale)
// cell within one batch is rejected (round-1 must-add 8).
func bulkUpsertDuplicateCellInBatch(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkdup", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Two items with the same (namespace, key) and overlapping locale "en".
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "dup.key", Values: map[string]any{"en": "first"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "app", Key: "dup.key", Values: map[string]any{"en": "second"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// bulkUpsertMalformedIdempotencyKey proves a malformed Idempotency-Key header
// is a 400 invalid_idempotency_key (round-1 must-add 9).
func bulkUpsertMalformedIdempotencyKey(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkbadkey", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "k", Values: map[string]any{"en": "v"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	for _, key := range []string{"not-a-ulid", "lowercase01ary8z6z6z6z6z6z6z6", "01ARYZ6Z6Z6Z6Z6Z6Z6Z6Z6Z6"} {
		recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, key)
		requireAPIError(t, recorder, http.StatusBadRequest, "invalid_idempotency_key")
	}
	// Missing header entirely.
	recorder := doRequest(t, handler, http.MethodPost, bulkUpsertPath(app, "dev"), body,
		mergeHeaders(bearerAuth(secret), map[string]string{"Content-Type": canonicalJSONMediaType}))
	requireAPIError(t, recorder, http.StatusBadRequest, "invalid_idempotency_key")
}

// bulkUpsertEmptyItemsArray proves the empty-items behavior (round-1
// must-add 17): an empty items array is a valid no-op batch that commits
// nothing and advances no revision.
func bulkUpsertEmptyItemsArray(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkempty", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	revisionBefore := bulkEnvContentRevision(t, ctx, application.ID, "dev")
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("empty items status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	// No revision advance, no rows written.
	if got := bulkEnvContentRevision(t, ctx, application.ID, "dev"); got != revisionBefore {
		t.Errorf("content revision = %d after empty batch, want %d (unchanged)", got, revisionBefore)
	}
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), ctx.Rebind(
		"SELECT COUNT(*) FROM translation_values WHERE application_id = ? AND environment_slug = ?"),
		application.ID, "dev").Scan(&count); err != nil {
		t.Fatalf("count values: %v", err)
	}
	if count != 0 {
		t.Errorf("translation_values = %d after empty batch, want 0", count)
	}
}

// bulkUpsertAuditEventAggregateCounts proves the translation.bulk.upserted
// audit event carries the bounded aggregate change counts (round-1 must-add
// 15 / B2 verification): exactly one event per committed batch, with the
// createdKeys/createdValues/modifiedValues/deletedValues/unchangedValues
// counts and the environment content revision.
func bulkUpsertAuditEventAggregateCounts(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "bulkaudit", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	app := application.Slug

	// Seed one value, then run a batch that creates, modifies, deletes, and
	// no-ops across cells.
	seedBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "audit.existing", Values: map[string]any{"en": "old", "de": "alt"}, BaseRevisions: map[string]string{"en": "0", "de": "0"}},
		{Namespace: "app", Key: "audit.delete", Values: map[string]any{"en": "gone"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "app", Key: "audit.same", Values: map[string]any{"en": "same"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder := doBulkUpsert(t, handler, secret, app, "dev", seedBody, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	seedEvents := fixture.audit.count()

	// Batch: 1 new key+value, 1 modified value, 1 deleted value, 1 unchanged.
	body := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "audit.new", Values: map[string]any{"en": "new"}, BaseRevisions: map[string]string{"en": "0"}},
		{Namespace: "app", Key: "audit.existing", Values: map[string]any{"en": "updated", "de": "alt"}, BaseRevisions: map[string]string{"en": "1", "de": "1"}},
		{Namespace: "app", Key: "audit.delete", Values: map[string]any{"en": nil}, BaseRevisions: map[string]string{"en": "1"}},
		{Namespace: "app", Key: "audit.same", Values: map[string]any{"en": "same"}, BaseRevisions: map[string]string{"en": "1"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", body, canonicalJSONMediaType, fixture.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("batch status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Exactly one new audit event for the batch.
	events := fixture.audit.snapshot()
	if len(events) != seedEvents+1 {
		t.Fatalf("audit events = %d, want %d (exactly one new event for the batch)", len(events), seedEvents+1)
	}
	event := events[len(events)-1]
	if event.Action != translations.ActionBulkUpserted {
		t.Errorf("audit action = %q, want %q", event.Action, translations.ActionBulkUpserted)
	}
	if event.ApplicationSlug != app || event.EnvironmentSlug != "dev" {
		t.Errorf("audit identity = %s/%s, want %s/dev", event.ApplicationSlug, event.EnvironmentSlug, app)
	}
	// Aggregate events carry no namespace/key/locale (by design, ADR-0042 §2).
	if event.NamespaceSlug != "" || event.Key != "" || event.Locale != "" {
		t.Errorf("aggregate audit event carries namespace=%q key=%q locale=%q, want all empty",
			event.NamespaceSlug, event.Key, event.Locale)
	}
	// The bounded aggregate change counts.
	counts := event.AuditChangeCounts
	if counts["createdKeys"] != "1" || counts["createdValues"] != "1" ||
		counts["modifiedValues"] != "1" || counts["deletedValues"] != "1" ||
		counts["unchangedValues"] != "2" {
		t.Errorf("audit changeCounts = %v, want createdKeys=1 createdValues=1 modifiedValues=1 deletedValues=1 unchangedValues=2", counts)
	}
	if event.ContentRevision <= 0 {
		t.Errorf("audit contentRevision = %d, want > 0", event.ContentRevision)
	}

	// A replay (same ULID, same payload) emits no new event.
	replayKey := fixture.nextKey(t, ctx)
	replayBody := bulkUpsertJSONBody(t, app, "dev", []bulkUpsertItemJSON{
		{Namespace: "app", Key: "audit.replay", Values: map[string]any{"en": "once"}, BaseRevisions: map[string]string{"en": "0"}},
	})
	recorder = doBulkUpsert(t, handler, secret, app, "dev", replayBody, canonicalJSONMediaType, replayKey)
	if recorder.Code != http.StatusOK {
		t.Fatalf("replay seed status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	eventsAfterFirst := fixture.audit.count()
	recorder = doBulkUpsert(t, handler, secret, app, "dev", replayBody, canonicalJSONMediaType, replayKey)
	if recorder.Code != http.StatusOK || recorder.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay status = %d replayed=%q, want 200 replayed=true", recorder.Code, recorder.Header().Get("Idempotency-Replayed"))
	}
	if got := fixture.audit.count(); got != eventsAfterFirst {
		t.Errorf("audit events after replay = %d, want %d (a replay never re-emits)", got, eventsAfterFirst)
	}
}
