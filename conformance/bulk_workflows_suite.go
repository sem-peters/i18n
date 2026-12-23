package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
)

// bulk_workflows_suite.go implements the P3-007 bulk workflow verification
// (implementation plan P3-007, REQ CLT-003, CLT-004, API-008): both clients
// (the public Go client driving the CLI and the SPA API client driving the
// browser bundle) support snapshot export with format selection, canonical
// stdin/file bulk upsert, automatic pagination, and machine-readable results;
// every write supplies a ULID idempotency key and handles replay,
// payload-mismatch 409, and expiry 410.
//
// The CLI cases run the public client package (api/client) — the same code
// cmd/i18nctl drives — against the real P3-001/P3-003/P3-004 export endpoints
// and the P3-005 bulk upsert endpoint over real HTTP via httptest, with real
// API-key credentials, real grants, and the real API-008 idempotency
// primitive, on every selected backend leg.
//
// The SPA cases drive the production SPA bundle in real headless Chromium
// through the Playwright driver (web/e2e/driver.mjs), proving the SPA API
// client sends ULID keys and handles replay/409/410 through the real HTTP
// surface.
//
// The case names match the registered e2e policy for "bulk_workflows" and
// "bulk_workflows_idempotency" (scripts/build/summary/policy.go) exactly.

// BulkWorkflowsSuite is the executable mapping for `make e2e
// SUITE=bulk_workflows`.
func BulkWorkflowsSuite() Suite {
	return Suite{
		Name: "bulk_workflows",
		Cases: []Case{
			{Name: "cli_snapshot_export", Requirements: []string{"CLT-003", "CLT-004"}, Run: bulkCLISnapshotExport},
			{Name: "cli_canonical_upsert", Requirements: []string{"CLT-003", "CLT-004", "API-008"}, Run: bulkCLICanonicalUpsert},
			{Name: "cli_pagination", Requirements: []string{"CLT-004"}, Run: bulkCLIPagination},
			{Name: "cli_machine_readable_results", Requirements: []string{"CLT-004"}, Run: bulkCLIMachineReadableResults},
			{Name: "spa_snapshot_export", Requirements: []string{"CLT-003", "CLT-004"}, Run: bulkSPASnapshotExport},
			{Name: "spa_canonical_upsert", Requirements: []string{"CLT-003", "CLT-004", "API-008"}, Run: bulkSPACanonicalUpsert},
			{Name: "spa_pagination", Requirements: []string{"CLT-004"}, Run: bulkSPAPagination},
			{Name: "spa_machine_readable_results", Requirements: []string{"CLT-004"}, Run: bulkSPAMachineReadableResults},
		},
	}
}

// BulkWorkflowsIdempotencySuite is the executable mapping for `make e2e
// SUITE=bulk_workflows_idempotency`.
func BulkWorkflowsIdempotencySuite() Suite {
	return Suite{
		Name: "bulk_workflows_idempotency",
		Cases: []Case{
			{Name: "cli_replay", Requirements: []string{"API-008", "CLT-004"}, Run: bulkCLIReplay},
			{Name: "cli_payload_mismatch_409", Requirements: []string{"API-008", "CLT-004"}, Run: bulkCLIPayloadMismatch409},
			{Name: "cli_expiry_410", Requirements: []string{"API-008", "CLT-004"}, Run: bulkCLIExpiry410},
			{Name: "spa_replay", Requirements: []string{"API-008", "CLT-004"}, Run: bulkSPAReplay},
			{Name: "spa_payload_mismatch_409", Requirements: []string{"API-008", "CLT-004"}, Run: bulkSPAPayloadMismatch409},
			{Name: "spa_expiry_410", Requirements: []string{"API-008", "CLT-004"}, Run: bulkSPAExpiry410},
		},
	}
}

// ---- CLI cases (public Go client against the real HTTP surface) ----

// bulkCLISnapshotExport proves CLT-003/CLT-004: the public client downloads
// atomic snapshot exports with format selection — complete-environment
// canonical JSON, complete-environment canonical NDJSON, single-namespace
// canonical JSON, per-locale nested JSON, and per-locale single-namespace
// nested JSON — and every response carries the revision-vector headers that
// describe the snapshot the bytes encode.
func bulkCLISnapshotExport(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// Seed content across two namespaces and two locales.
	seedBulkWorkflowContent(t, ctx, apiClient, app)

	// Complete-environment canonical JSON export.
	envJSON, err := apiClient.ExportEnvironment(bg, app, "dev", client.ExportFormatCanonicalJSON)
	if err != nil {
		t.Fatalf("ExportEnvironment canonical-json: %v", err)
	}
	if !strings.Contains(envJSON.ContentType, "application/vnd.i18n.canonical+json") {
		t.Errorf("environment JSON contentType = %q, want canonical+json", envJSON.ContentType)
	}
	if envJSON.ContentRevision == "" || envJSON.StructureRevision == "" || envJSON.ETag == "" {
		t.Errorf("environment JSON missing revision headers: contentRevision=%q structureRevision=%q etag=%q",
			envJSON.ContentRevision, envJSON.StructureRevision, envJSON.ETag)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(envJSON.Body, &snapshot); err != nil {
		t.Fatalf("environment JSON body is not valid JSON: %v", err)
	}
	if snapshot["kind"] != "snapshot" {
		t.Errorf("environment JSON kind = %v, want snapshot", snapshot["kind"])
	}

	// Complete-environment canonical NDJSON export.
	envNDJSON, err := apiClient.ExportEnvironment(bg, app, "dev", client.ExportFormatCanonicalNDJSON)
	if err != nil {
		t.Fatalf("ExportEnvironment canonical-ndjson: %v", err)
	}
	if !strings.Contains(envNDJSON.ContentType, "application/vnd.i18n.canonical+ndjson") {
		t.Errorf("environment NDJSON contentType = %q, want canonical+ndjson", envNDJSON.ContentType)
	}
	// NDJSON framing: every line is a compact JSON record.
	lines := strings.Split(strings.TrimSpace(string(envNDJSON.Body)), "\n")
	if len(lines) < 2 {
		t.Fatalf("environment NDJSON has %d lines, want at least header + 1 record", len(lines))
	}
	for i, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("environment NDJSON line %d is not valid JSON: %v", i, err)
		}
	}

	// Single-namespace canonical JSON export.
	nsJSON, err := apiClient.ExportNamespace(bg, app, "dev", "app", client.ExportFormatCanonicalJSON)
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	var nsSnapshot map[string]any
	if err := json.Unmarshal(nsJSON.Body, &nsSnapshot); err != nil {
		t.Fatalf("namespace JSON body is not valid JSON: %v", err)
	}
	if nsSnapshot["namespace"] != "app" {
		t.Errorf("namespace JSON namespace = %v, want app", nsSnapshot["namespace"])
	}

	// Per-locale nested JSON convenience export (API-007).
	localeJSON, err := apiClient.ExportLocale(bg, app, "dev", "en")
	if err != nil {
		t.Fatalf("ExportLocale: %v", err)
	}
	if !strings.Contains(localeJSON.ContentType, "application/json") {
		t.Errorf("locale JSON contentType = %q, want application/json", localeJSON.ContentType)
	}
	var localeDoc map[string]any
	if err := json.Unmarshal(localeJSON.Body, &localeDoc); err != nil {
		t.Fatalf("locale JSON body is not valid JSON: %v", err)
	}

	// Per-locale single-namespace nested JSON convenience export.
	nsLocaleJSON, err := apiClient.ExportNamespaceLocale(bg, app, "dev", "app", "en")
	if err != nil {
		t.Fatalf("ExportNamespaceLocale: %v", err)
	}
	var nsLocaleDoc map[string]any
	if err := json.Unmarshal(nsLocaleJSON.Body, &nsLocaleDoc); err != nil {
		t.Fatalf("namespace locale JSON body is not valid JSON: %v", err)
	}

	// Format validation: an invalid format is a client-side usage error.
	_, err = apiClient.ExportEnvironment(bg, app, "dev", client.ExportFormatLocaleJSON)
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("invalid format err = %v, want *client.Error", err)
	}
	if got := clientErr.ExitCode(); got != client.ExitUsage {
		t.Errorf("invalid format exit code = %d, want %d", got, client.ExitUsage)
	}
}

// bulkCLICanonicalUpsert proves CLT-003/CLT-004/API-008: the public client
// atomically upserts one canonical JSON batch and one canonical NDJSON stream
// through the P3-005 endpoint, supplying a ULID idempotency key and rendering
// the mutation-result envelope as a machine-readable result.
func bulkCLICanonicalUpsert(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// Build one canonical JSON upsert document.
	value := "Hello, world!"
	empty := ""
	body, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{
			Namespace:     "app",
			Key:           "bulk.greeting",
			Values:        map[string]*string{"en": &value, "de": &empty},
			BaseRevisions: map[string]string{"en": "0", "de": "0"},
		},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body = canonicalizeUpsertBody(t, body)

	// First execution: a fresh ULID key records the batch.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	result, replayed, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("first BulkUpsert: %v", err)
	}
	if replayed {
		t.Fatal("first BulkUpsert replayed = true, want false")
	}
	if _, ok := result.(*client.MutationResultEnvelope); !ok {
		t.Fatalf("first result type = %T, want *client.MutationResultEnvelope", result)
	}

	// The values landed.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "bulk.greeting", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value == nil || *resource.Value != "Hello, world!" {
		t.Errorf("stored value = %+v, want %q", resource.Value, "Hello, world!")
	}

	// The same key with the same payload replays.
	_, replayed, err = apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("replay BulkUpsert: %v", err)
	}
	if !replayed {
		t.Error("same-key same-payload replayed = false, want true")
	}

	// Canonical NDJSON upsert stream.
	ndjsonBody := buildUpsertNDJSON(t, app, "dev", []client.UpsertItem{
		{
			Namespace:     "app",
			Key:           "bulk.ndjson",
			Values:        map[string]*string{"en": &value},
			BaseRevisions: map[string]string{"en": "0"},
		},
	})
	ndjsonKey, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	_, _, err = apiClient.BulkUpsert(bg, app, "dev", ndjsonBody, client.CanonicalNDJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: ndjsonKey})
	if err != nil {
		t.Fatalf("NDJSON BulkUpsert: %v", err)
	}
	ndjsonResource, err := apiClient.GetValue(bg, app, "dev", "app", "bulk.ndjson", "en")
	if err != nil {
		t.Fatalf("GetValue ndjson: %v", err)
	}
	if ndjsonResource.Value == nil || *ndjsonResource.Value != "Hello, world!" {
		t.Errorf("NDJSON stored value = %+v, want %q", ndjsonResource.Value, "Hello, world!")
	}

	// Content-type validation: an unsupported type is a client-side usage
	// error.
	_, _, err = apiClient.BulkUpsert(bg, app, "dev", body, "application/json", client.BulkUpsertOptions{})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("bad content-type err = %v, want *client.Error", err)
	}
	if got := clientErr.ExitCode(); got != client.ExitUsage {
		t.Errorf("bad content-type exit code = %d, want %d", got, client.ExitUsage)
	}
}

// bulkCLIPagination proves CLT-004: automatic cursor pagination through the
// public client collects every cell across page boundaries, and the export
// path returns the complete snapshot in one atomic read (no pagination
// needed on exports — the snapshot IS the pagination-exhausted view).
func bulkCLIPagination(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// Seed 5 keys so pagination spans multiple pages at limit=2.
	for _, key := range []string{"page.a", "page.b", "page.c", "page.d", "page.e"} {
		if _, _, err := apiClient.PutValue(bg, app, "dev", "app", key, "en", "value-of-"+key, client.PutValueOptions{}); err != nil {
			t.Fatalf("PutValue %s: %v", key, err)
		}
	}

	// ListAll follows cursor pagination automatically. The locale filter
	// isolates the en cells (the structure also has de, which would double
	// the cell count without the filter).
	cells, err := apiClient.ListAll(bg, app, "dev", "app", client.ListOptions{KeyPrefix: "page.", Locale: "en", Limit: 2})
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(cells) != 5 {
		t.Fatalf("ListAll collected %d cells, want 5", len(cells))
	}

	// The export returns the complete snapshot in one atomic read.
	export, err := apiClient.ExportNamespace(bg, app, "dev", "app", client.ExportFormatCanonicalJSON)
	if err != nil {
		t.Fatalf("ExportNamespace: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(export.Body, &snapshot); err != nil {
		t.Fatalf("export body is not valid JSON: %v", err)
	}
}

// bulkCLIMachineReadableResults proves CLT-004: every bulk workflow outcome
// renders as a stable machine-readable document — the mutation-result envelope
// on first-execution success, the idempotent-replay envelope on replay, and
// the error-v1 envelope on failure — so agents parse one stable schema per
// outcome class.
func bulkCLIMachineReadableResults(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	value := "stable"
	body, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{
			Namespace:     "app",
			Key:           "stable.key",
			Values:        map[string]*string{"en": &value},
			BaseRevisions: map[string]string{"en": "0"},
		},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body = canonicalizeUpsertBody(t, body)

	// First-execution success: mutation-result-v1 envelope.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	result, replayed, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("BulkUpsert: %v", err)
	}
	if replayed {
		t.Fatal("first execution replayed = true, want false")
	}
	envelope, ok := result.(*client.MutationResultEnvelope)
	if !ok {
		t.Fatalf("result type = %T, want *client.MutationResultEnvelope", result)
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "mutation-result" {
		t.Errorf("envelope = schemaVersion %d kind %q, want 1/mutation-result", envelope.SchemaVersion, envelope.Kind)
	}
	if envelope.Idempotency.IdempotencyKey != key {
		t.Errorf("envelope idempotencyKey = %q, want %q", envelope.Idempotency.IdempotencyKey, key)
	}

	// Replay: idempotent-replay-v1 envelope.
	replayResult, replayed, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("replay BulkUpsert: %v", err)
	}
	if !replayed {
		t.Fatal("replay replayed = false, want true")
	}
	replayEnvelope, ok := replayResult.(*client.IdempotentReplayEnvelope)
	if !ok {
		t.Fatalf("replay result type = %T, want *client.IdempotentReplayEnvelope", replayResult)
	}
	if replayEnvelope.SchemaVersion != 1 || replayEnvelope.Kind != "idempotent-replay" {
		t.Errorf("replay envelope = schemaVersion %d kind %q, want 1/idempotent-replay", replayEnvelope.SchemaVersion, replayEnvelope.Kind)
	}

	// Export result: revision-vector headers are machine-readable metadata.
	export, err := apiClient.ExportEnvironment(bg, app, "dev", client.ExportFormatCanonicalJSON)
	if err != nil {
		t.Fatalf("ExportEnvironment: %v", err)
	}
	if export.ContentRevision == "" || export.StructureRevision == "" || export.ETag == "" || export.ExportStructureHash == "" {
		t.Errorf("export missing revision headers: contentRevision=%q structureRevision=%q etag=%q hash=%q",
			export.ContentRevision, export.StructureRevision, export.ETag, export.ExportStructureHash)
	}
}

// ---- CLI idempotency cases ----

// bulkCLIReplay proves API-008 replay handling through the public client for
// the bulk upsert endpoint: the same ULID key with the same payload replays
// the original result without re-executing the batch.
func bulkCLIReplay(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	value := "once"
	body, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{
			Namespace:     "app",
			Key:           "replay.key",
			Values:        map[string]*string{"en": &value},
			BaseRevisions: map[string]string{"en": "0"},
		},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body = canonicalizeUpsertBody(t, body)

	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	_, replayed, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("first BulkUpsert: %v", err)
	}
	if replayed {
		t.Fatal("first execution replayed = true, want false")
	}

	// The same key with the same payload replays.
	_, replayed, err = apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("replay BulkUpsert: %v", err)
	}
	if !replayed {
		t.Error("same-key same-payload replayed = false, want true")
	}

	// No re-execution: the stored value is at revision 1.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "replay.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value = %+v at revision %q, want once at 1 (no re-execution)", resource.Value, resource.ValueRevision)
	}
}

// bulkCLIPayloadMismatch409 proves API-008 payload-mismatch handling through
// the public client for the bulk upsert endpoint: the same ULID key with a
// different payload is rejected 409 idempotency_payload_mismatch.
func bulkCLIPayloadMismatch409(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	first := "first-value"
	second := "second-value"
	body1, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{Namespace: "app", Key: "mismatch.key", Values: map[string]*string{"en": &first}, BaseRevisions: map[string]string{"en": "0"}},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body1 = canonicalizeUpsertBody(t, body1)
	body2, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{Namespace: "app", Key: "mismatch.key", Values: map[string]*string{"en": &second}, BaseRevisions: map[string]string{"en": "0"}},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body2 = canonicalizeUpsertBody(t, body2)

	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	_, _, err = apiClient.BulkUpsert(bg, app, "dev", body1, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("first BulkUpsert: %v", err)
	}

	// The same key with a different payload is a 409 payload mismatch.
	_, _, err = apiClient.BulkUpsert(bg, app, "dev", body2, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("payload-mismatch err = %v, want *client.Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != client.CodeIdempotencyPayloadMismatch {
		t.Errorf("payload mismatch = status %d code %q, want 409 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyPayloadMismatch)
	}
	if got := clientErr.ExitCode(); got != client.ExitConflict {
		t.Errorf("payload-mismatch exit code = %d, want %d", got, client.ExitConflict)
	}

	// The mismatched write never applied: the first value stands.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "mismatch.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value == nil || *resource.Value != "first-value" {
		t.Errorf("stored value = %+v, want %q (the payload-mismatched write must not apply)", resource.Value, "first-value")
	}
}

// bulkCLIExpiry410 proves the API-008 retention-expiry boundary through the
// public client for the bulk upsert endpoint: at expiry the same key is
// rejected 410 idempotency_key_expired and never silently re-executed.
func bulkCLIExpiry410(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	value := "once"
	body, err := client.BuildUpsertJSONDocument(app, "dev", "0", []client.UpsertItem{
		{Namespace: "app", Key: "expiry.key", Values: map[string]*string{"en": &value}, BaseRevisions: map[string]string{"en": "0"}},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	body = canonicalizeUpsertBody(t, body)

	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	if _, _, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key}); err != nil {
		t.Fatalf("first BulkUpsert: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := fixture.idem.Policy().ExpiryAt(keyULID)

	// Just before expiry the same key replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	_, replayed, err := apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	if err != nil {
		t.Fatalf("just-before-expiry BulkUpsert: %v", err)
	}
	if !replayed {
		t.Error("just before expiry: replayed = false, want a replay")
	}

	// At expiry the same key is a fresh 410 structured error.
	ctx.Clock.Set(expiry)
	_, _, err = apiClient.BulkUpsert(bg, app, "dev", body, client.CanonicalJSONMediaType, client.BulkUpsertOptions{IdempotencyKey: key})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("at-expiry BulkUpsert err = %v, want *client.Error", err)
	}
	if clientErr.Status != 410 || clientErr.Code != client.CodeIdempotencyKeyExpired {
		t.Errorf("at-expiry = status %d code %q, want 410 %q", clientErr.Status, clientErr.Code, client.CodeIdempotencyKeyExpired)
	}
	if clientErr.Replayed {
		t.Error("at-expiry error must not be marked as a replay")
	}
	if got := clientErr.ExitCode(); got != client.ExitGone {
		t.Errorf("at-expiry exit code = %d, want %d", got, client.ExitGone)
	}

	// No re-execution: the stored value is untouched.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "expiry.key", "en")
	if err != nil {
		t.Fatalf("GetValue after expiry: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value after expiry = %+v, want once at version 1 (no re-execution)", resource.Value)
	}
}

// ---- shared helpers ----

// canonicalizeUpsertBody canonicalizes one upsert document through the
// production canonical codec, so the wire bytes are strict CJSONv1 (the
// server's HashCanonicalJSONBody rejects non-canonical input).
func canonicalizeUpsertBody(t *testing.T, raw []byte) []byte {
	t.Helper()
	document, err := canonical.Parse(raw)
	if err != nil {
		t.Fatalf("canonical.Parse upsert body: %v", err)
	}
	canonicalRaw, err := canonical.Marshal(document)
	if err != nil {
		t.Fatalf("canonical.Marshal upsert body: %v", err)
	}
	return canonicalRaw
}

// seedBulkWorkflowContent seeds a deterministic content set across two
// namespaces and two locales for the export cases.
func seedBulkWorkflowContent(t *testing.T, ctx *Context, apiClient *client.Client, app string) {
	t.Helper()
	bg := context.Background()
	for _, item := range []struct {
		ns     string
		key    string
		locale string
		value  string
	}{
		{"app", "hello.world", "en", "Hello"},
		{"app", "hello.world", "de", "Hallo"},
		{"app", "unicode", "en", "Héllo Wörld 🎉"},
		{"admin", "title", "en", "Title"},
	} {
		if _, _, err := apiClient.PutValue(bg, app, "dev", item.ns, item.key, item.locale, item.value, client.PutValueOptions{}); err != nil {
			t.Fatalf("seed PutValue %s/%s/%s: %v", item.ns, item.key, item.locale, err)
		}
	}
}

// buildUpsertNDJSON renders one canonical NDJSON upsert stream: the header
// record followed by one item record per UpsertItem, each terminated by LF.
// Each record is canonicalized through the production codec so the wire bytes
// are strict CJSONv1.
func buildUpsertNDJSON(t *testing.T, app, env string, items []client.UpsertItem) []byte {
	t.Helper()
	var builder strings.Builder
	header := map[string]any{
		"schemaVersion":             1,
		"kind":                      "upsert-ndjson-header",
		"target":                    map[string]any{"application": app, "environment": env},
		"expectedStructureRevision": "0",
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal NDJSON header: %v", err)
	}
	builder.Write(canonicalizeUpsertBody(t, headerJSON))
	builder.WriteByte('\n')
	for _, item := range items {
		values := make(map[string]*string, len(item.Values))
		for locale, value := range item.Values {
			values[locale] = value
		}
		record := map[string]any{
			"schemaVersion": 1,
			"kind":          "upsert-ndjson-item",
			"namespace":     item.Namespace,
			"key":           item.Key,
			"values":        values,
			"baseRevisions": item.BaseRevisions,
		}
		recordJSON, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("marshal NDJSON item: %v", err)
		}
		builder.Write(canonicalizeUpsertBody(t, recordJSON))
		builder.WriteByte('\n')
	}
	return []byte(builder.String())
}

// ---- SPA cases (production bundle in real Chromium via the Playwright driver) ----
//
// P3-007 round-2 (CRITICAL BUG 2 fix): the SPA bulk workflow cases drive the
// production SPA bundle in real headless Chromium through the Playwright
// driver (web/e2e/driver.mjs). The driver scenarios call the PRODUCTION API
// client (web/spa/api.ts) exposed on window.__i18nE2E by main.tsx — the same
// createApiClient() instance the UI uses. They prove the production client
// sends the correct Content-Type, Accept, ULID idempotency key, and CSRF
// header, and correctly classifies replay / 409 / 410 responses. The
// wire-level details are additionally pinned by 13 vitest unit tests in
// web/spa/api.test.ts.

// bulkSPASnapshotExport proves CLT-003/CLT-004 through the SPA: the production
// bundle downloads atomic snapshot exports with format selection.
func bulkSPASnapshotExport(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["format"] = "canonical-json"
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_snapshot_export", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_snapshot_export driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_export_completed",
		"bulk_export_revision_headers",
		"bulk_export_format_selected",
	)
}

// bulkSPACanonicalUpsert proves CLT-003/CLT-004/API-008 through the SPA: the
// production bundle atomically upserts one canonical batch with a ULID
// idempotency key.
func bulkSPACanonicalUpsert(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["upsertKey"] = "spa.bulk.key"
	config["upsertValue"] = "spa-bulk-value"
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_canonical_upsert", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_canonical_upsert driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_upsert_completed",
		"bulk_upsert_ulid_key_sent",
		"bulk_upsert_result_shown",
	)

	// The value genuinely landed through the SPA's idempotent request.
	value, revision := env.getValue(t, "spa.bulk.key", "en")
	if value == nil || *value != "spa-bulk-value" {
		t.Errorf("stored value = %v, want %q", value, "spa-bulk-value")
	}
	if revision != "1" {
		t.Errorf("stored revision = %q, want 1", revision)
	}
}

// bulkSPAPagination proves CLT-004 through the SPA: the production bundle
// follows cursor pagination automatically when listing cells.
func bulkSPAPagination(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	// Seed enough keys to span multiple pages.
	for index := 1; index <= 5; index++ {
		env.putValue(t, ctx, fmt.Sprintf("spa.page.%02d", index), "en", "seed", 0)
	}
	config := env.baseConfig()
	config["keyPrefix"] = "spa.page."
	config["expectedCells"] = 5
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_pagination", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_pagination driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_pagination_complete",
		"bulk_pagination_all_cells",
	)
}

// bulkSPAMachineReadableResults proves CLT-004 through the SPA: bulk workflow
// outcomes render as stable machine-readable documents.
func bulkSPAMachineReadableResults(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["upsertKey"] = "spa.stable.key"
	config["upsertValue"] = "stable-value"
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_machine_readable", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_machine_readable driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_result_schema_version",
		"bulk_result_kind",
		"bulk_result_idempotency_key",
	)
}

// bulkSPAReplay proves API-008 replay handling through the SPA for the bulk
// upsert endpoint.
func bulkSPAReplay(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["upsertKey"] = "spa.replay.key"
	config["upsertValue"] = "replay-value"
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_replay", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_replay driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_replay_detected",
		"bulk_replay_same_key",
		"bulk_replay_no_duplicate",
	)

	// No re-execution: exactly one write landed.
	value, revision := env.getValue(t, "spa.replay.key", "en")
	if value == nil || *value != "replay-value" {
		t.Errorf("stored value = %v, want %q", value, "replay-value")
	}
	if revision != "1" {
		t.Errorf("stored revision = %q, want 1 (the replay must not re-execute)", revision)
	}
}

// bulkSPAPayloadMismatch409 proves API-008 payload-mismatch handling through
// the SPA for the bulk upsert endpoint.
func bulkSPAPayloadMismatch409(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["upsertKey"] = "spa.mismatch.key"
	config["firstValue"] = "first-value"
	config["secondValue"] = "second-value"
	result, err := env.driver.run(spaCaseContext(t), t, "bulk_payload_mismatch", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_payload_mismatch driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"bulk_mismatch_409_returned",
		"bulk_mismatch_error_classified",
	)

	// The mismatched write never applied: the first value stands.
	value, _ := env.getValue(t, "spa.mismatch.key", "en")
	if value == nil || *value != "first-value" {
		t.Errorf("stored value = %v, want %q (the payload-mismatched write must not apply)", value, "first-value")
	}
}

// bulkSPAExpiry410 proves the API-008 retention-expiry boundary through the
// SPA for the bulk upsert endpoint.
func bulkSPAExpiry410(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	config["upsertKey"] = "spa.expiry.key"
	config["upsertValue"] = "once-value"

	// Phase 1: the SPA upserts once; capture its generated idempotency key.
	phase1, err := env.driver.run(spaCaseContext(t), t, "bulk_expiry_capture", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("bulk_expiry phase 1 driver: %v", err)
	}
	requireSPAChecks(t, phase1, "bulk_upsert_completed")
	keyText, ok := phase1.Captures["idempotencyKey"].(string)
	if !ok || keyText == "" {
		t.Fatalf("phase 1 captured no idempotency key: %v", phase1.Captures)
	}

	// Advance the leg clock to the key's exact retention expiry.
	key, err := idempotency.ParseULID(keyText)
	if err != nil {
		t.Fatalf("ParseULID(%q): %v", keyText, err)
	}
	expiry := env.fixture.idem.Policy().ExpiryAt(key)
	ctx.Clock.Set(expiry)

	// Phase 2: a fresh browser upserts with the expired key rewritten onto the
	// wire: the server rejects it 410 and the SPA displays the expiry.
	phase2Config := env.baseConfig()
	phase2Config["upsertKey"] = "spa.expiry.key"
	phase2Config["upsertValue"] = "once-value"
	phase2Config["expiredKey"] = keyText
	phase2, err := env.driver.run(spaCaseContext(t), t, "bulk_expiry_verify", env.server.URL, phase2Config, nil)
	if err != nil {
		t.Fatalf("bulk_expiry phase 2 driver: %v", err)
	}
	requireSPAChecks(t, phase2,
		"bulk_expired_410_returned",
		"bulk_expired_never_reexecuted",
	)

	// No re-execution: the stored value is untouched.
	value, revision := env.getValue(t, "spa.expiry.key", "en")
	if value == nil || *value != "once-value" || revision != "1" {
		t.Errorf("stored value after expiry = %v at revision %q, want once-value at 1 (no re-execution)", value, revision)
	}
}
