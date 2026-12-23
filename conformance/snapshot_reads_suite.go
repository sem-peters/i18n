package conformance

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// SnapshotReadsSuite is the executable mapping for
// `make conformance SUITE=snapshot_reads` (implementation plan P3-001, REQ
// API-002, DOM-011, DFF-004). It runs the revisioned snapshot export endpoints
// — GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/export
// and GET .../namespaces/{namespaceSlug}/export mounted on the
// internal/api/translationapi Handler over the internal/translations
// ExportSnapshot read — through real HTTP requests against the real production
// migrations, real credentials, real grants, and the real P2-001 engine on
// every selected backend leg.
//
// Per the P3-001 plan text the suite proves: environment and namespace exports
// capture ONE atomic revision vector (relevant content revision + application
// structure revision + export-scoped exportStructureHash computed over the
// exact ordered locale list and ASCII-sorted namespace slugs the export
// declares); environment exports declare the complete application
// locale/namespace sets and namespace exports their selected namespace set;
// canonical.ValidateSnapshot recomputes the hash from each declared export;
// uncompressed canonical responses carry the strong exact-byte ETag algorithm
// v1 over the actual response bytes and gzip representations the corresponding
// weak ETag with correct conditional requests; an old validator receives 200
// with a new coherent body/revision while the current validator may receive
// 304; environment-only reordering increments the application structure
// revision and changes the exact body bytes/ETag while leaving
// exportStructureHash unchanged (ADR-0019 section 5); golden actual-byte
// revision-vector/ETag/structure-reorder fixtures pin the wire bytes; the
// never-written scope captures revision "0" end-to-end; and conditional polls
// short-circuit through the revision-vector validator cache with exactly the
// full-path validator (P3-001 round-1 MAJOR-4). Live copy-receipt
// verification against these vectors is P4-003 scope.
func SnapshotReadsSuite() Suite {
	return Suite{
		Name: "snapshot_reads",
		Cases: []Case{
			{Name: "environment_export_revision_vector", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotEnvironmentExportRevisionVector},
			{Name: "namespace_export_declares_selected_set", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotNamespaceExportSelectedSet},
			{Name: "ndjson_representation_format_bound_etag", Requirements: []string{"API-002"}, Run: snapshotNDJSONRepresentation},
			{Name: "conditional_requests_strong_weak_wildcard", Requirements: []string{"API-002"}, Run: snapshotConditionalRequests},
			{Name: "gzip_weak_etag_and_vary", Requirements: []string{"API-002"}, Run: snapshotGzipWeakETag},
			{Name: "stale_validator_200_new_coherent_body", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotStaleValidatorNewBody},
			{Name: "concurrent_writers_atomic_snapshot", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotConcurrentWriters},
			{Name: "structure_only_locale_reorder_changes_hash", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotLocaleReorder},
			{Name: "structure_only_namespace_add_changes_hash", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotNamespaceAdd},
			{Name: "environment_reorder_same_hash_new_body", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotEnvironmentReorder},
			{Name: "export_authorization_fail_closed", Requirements: []string{"AUTH-003", "AUTH-009"}, Run: snapshotExportAuthorization},
			{Name: "export_negotiation_errors", Requirements: []string{"API-002", "API-006"}, Run: snapshotNegotiationErrors},
			{Name: "never_written_scope_revision_zero", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotNeverWrittenScopeRevisionZero},
			{Name: "conditional_short_circuit_coherence", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotConditionalShortCircuitCoherence},
			{Name: "export_golden_actual_byte_fixtures", Requirements: []string{"API-002", "DOM-011"}, Run: snapshotGoldenFixtures},
			{Name: "export_openapi_contract", Requirements: []string{"API-002"}, Run: snapshotOpenAPIContract},
		},
	}
}

// ---- path + request helpers ----

func exportEnvPath(app, env string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/export"
}

func exportNSPath(app, env, ns string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/namespaces/" + ns + "/export"
}

// getExport executes one GET export request with the given extra headers.
func getExport(t *testing.T, handler http.Handler, secret, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, handler, http.MethodGet, path, "", mergeHeaders(bearerAuth(secret), headers))
}

// doRequestBackground is the goroutine-safe request helper for the concurrent
// case: it touches no testing.T state, so writer and reader goroutines can run
// it while the test goroutine waits.
func doRequestBackground(handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// seedValue writes one value through the real HTTP mutation surface.
func (f *p2_009Fixture) seedValue(t *testing.T, ctx *Context, handler http.Handler, secret, app, env, ns, key, locale, value string) {
	t.Helper()
	recorder := putValue(t, handler, secret, app, env, ns, key, locale, valueBodyJSON(t, value, nil), f.nextKey(t, ctx))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT value %s/%s/%s/%s: status %d (body %s)", env, ns, key, locale, recorder.Code, recorder.Body.String())
	}
}

// seedKey creates one key presence through the real HTTP mutation surface.
func (f *p2_009Fixture) seedKey(t *testing.T, ctx *Context, handler http.Handler, secret, app, env, ns, key string) {
	t.Helper()
	recorder := doRequest(t, handler, http.MethodPut, keyPath(app, env, ns, key), "",
		mergeHeaders(bearerAuth(secret), withIdempotencyKey(f.nextKey(t, ctx))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("seed PUT key %s/%s/%s: status %d (body %s)", env, ns, key, recorder.Code, recorder.Body.String())
	}
}

// setupExportApp creates the standard structure (locales en+de, namespaces
// app+admin, environments dev+prod) with one API key holding application-scope
// content.read and content.write, and returns app, secret, handler.
func (f *p2_009Fixture) setupExportApp(t *testing.T, ctx *Context, appSlug string) (domain.Application, string, http.Handler) {
	t.Helper()
	application, secret := f.setupAPIKey(t, appSlug, domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := f.api(t, ctx, identity.ModeLoopbackHTTP, false)
	return application, secret, handler
}

// seedDeterministicContent writes the fixed content set the golden fixtures
// pin: in namespace app, key hello.world with en="Hello" (present) and de=""
// (present empty), plus key all-missing with every value missing; in namespace
// admin, key title with en="Title" and de missing.
func (f *p2_009Fixture) seedDeterministicContent(t *testing.T, ctx *Context, handler http.Handler, secret, app string) {
	t.Helper()
	f.seedKey(t, ctx, handler, secret, app, "dev", "app", "hello.world")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "hello.world", "en", "Hello")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "hello.world", "de", "")
	f.seedKey(t, ctx, handler, secret, app, "dev", "app", "all-missing")
	f.seedValue(t, ctx, handler, secret, app, "dev", "admin", "title", "en", "Title")
}

// ---- coherence assertion helpers ----

// exportFormatWire mirrors the handler's negotiation result for assertions.
type exportFormatWire struct {
	name      string
	mediaType string
}

var (
	wireJSON   = exportFormatWire{name: "canonical-json", mediaType: canonical.JSONMediaType}
	wireNDJSON = exportFormatWire{name: "canonical-ndjson", mediaType: canonical.NDJSONMediaType}
)

// exportResponse is one decoded export response with its independently
// recomputed validators.
type exportResponse struct {
	snapshot canonical.Snapshot
	etag     canonical.ETag
	body     []byte   // exact uncompressed response bytes
	reprHash string   // representation hash over the actual bytes
	declared []string // namespace slugs declared by the body
}

// checkCoherentExport is the error-returning core of the API-002 coherence
// assertion, safe to call from any goroutine. It verifies:
//
//   - status 200 with the negotiated canonical Content-Type;
//   - Content-Revision, Structure-Revision, Export-Structure-Hash, ETag, and
//     Vary: Accept, Accept-Encoding headers present (both negotiation inputs
//     are declared, P3-001 round-1 UX M1);
//   - the body parses under the closed canonical codec, which recomputes the
//     exportStructureHash from the DECLARED export (canonical.ValidateSnapshot
//     inside ParseSnapshot / ParseSnapshotNDJSON);
//   - the body's revisionVector equals the revision headers (one coherent
//     snapshot, ADR-0019 section 5);
//   - the ETag header equals the strong exact-byte algorithm v1 recomputed
//     from the ACTUAL response bytes;
//   - the Export-Structure-Hash header equals an independent
//     canonical.ExportStructureHash recomputation over the declared ordered
//     locales and ASCII-sorted namespace slugs.
func checkCoherentExport(recorder *httptest.ResponseRecorder, wantFormat exportFormatWire) (exportResponse, error) {
	var result exportResponse
	if recorder.Code != http.StatusOK {
		return result, fmt.Errorf("export status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	header := recorder.Header()
	for _, name := range []string{"Content-Revision", "Structure-Revision", "Export-Structure-Hash", "ETag", "Vary"} {
		if header.Get(name) == "" {
			return result, fmt.Errorf("export response missing %s header", name)
		}
	}
	if vary := header.Get("Vary"); !strings.Contains(vary, "Accept") || !strings.Contains(vary, "Accept-Encoding") {
		return result, fmt.Errorf("Vary = %q, want it to include both Accept and Accept-Encoding", vary)
	}
	if got := header.Get("Content-Type"); got != wantFormat.mediaType {
		return result, fmt.Errorf("Content-Type = %q, want %q", got, wantFormat.mediaType)
	}
	body := recorder.Body.Bytes()

	var snapshot canonical.Snapshot
	var reprHash string
	switch wantFormat.name {
	case "canonical-json":
		parsed, err := canonical.ParseSnapshot(body)
		if err != nil {
			return result, fmt.Errorf("export body fails canonical snapshot validation (ValidateSnapshot recomputation): %w", err)
		}
		snapshot = parsed
		reprHash = canonical.SHA256(body)
	case "canonical-ndjson":
		parsed, hashes, err := canonical.ParseSnapshotNDJSON(body)
		if err != nil {
			return result, fmt.Errorf("export body fails canonical NDJSON validation: %w", err)
		}
		snapshot = parsed
		reprHash = hashes.RepresentationSHA256
		if reprHash != canonical.SHA256(body) {
			return result, fmt.Errorf("NDJSON representation hash does not cover the actual bytes including LFs")
		}
	default:
		return result, fmt.Errorf("unknown wire format %q", wantFormat.name)
	}

	// The revision headers and the body's embedded revisionVector describe the
	// same snapshot.
	vector := snapshot.RevisionVector
	if header.Get("Content-Revision") != vector.ContentRevision ||
		header.Get("Structure-Revision") != vector.StructureRevision ||
		header.Get("Export-Structure-Hash") != vector.ExportStructureHash {
		return result, fmt.Errorf("revision headers (%q/%q/%q) disagree with body revisionVector %+v",
			header.Get("Content-Revision"), header.Get("Structure-Revision"), header.Get("Export-Structure-Hash"), vector)
	}

	// Independent export-structure-hash recomputation from the declared
	// export: the exact ordered locale list and the ASCII-sorted namespace
	// slugs the body declares.
	slugs := make([]string, len(snapshot.Namespaces))
	for i, namespace := range snapshot.Namespaces {
		slugs[i] = namespace.Slug
	}
	recomputedHash, err := canonical.ExportStructureHash(snapshot.Locales, slugs)
	if err != nil {
		return result, fmt.Errorf("recompute export structure hash: %w", err)
	}
	if recomputedHash != vector.ExportStructureHash {
		return result, fmt.Errorf("exportStructureHash %q does not match recomputation %q over declared locales %v namespaces %v",
			vector.ExportStructureHash, recomputedHash, snapshot.Locales, slugs)
	}

	// Independent exact-byte ETag algorithm v1 recomputation from the actual
	// response bytes.
	etag, err := canonical.ComputeETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target: canonical.ETagTarget{
			Application: snapshot.Target.Application,
			Environment: snapshot.Target.Environment,
			Namespace:   snapshot.Namespace,
		},
		Format:               wantFormat.name,
		ContentRevision:      vector.ContentRevision,
		ExportStructureHash:  vector.ExportStructureHash,
		RepresentationSHA256: reprHash,
	})
	if err != nil {
		return result, fmt.Errorf("recompute ETag: %w", err)
	}
	if header.Get("ETag") != etag.Strong {
		return result, fmt.Errorf("ETag header = %q, want strong exact-byte %q recomputed from the actual body bytes", header.Get("ETag"), etag.Strong)
	}
	return exportResponse{snapshot: snapshot, etag: etag, body: body, reprHash: reprHash, declared: slugs}, nil
}

// requireCoherentExport is the testing.T wrapper over checkCoherentExport for
// the test goroutine.
func requireCoherentExport(t *testing.T, recorder *httptest.ResponseRecorder, wantFormat exportFormatWire) exportResponse {
	t.Helper()
	result, err := checkCoherentExport(recorder, wantFormat)
	if err != nil {
		t.Fatalf("incoherent export response: %v", err)
	}
	return result
}

// requireRevisionHeaders asserts the three revision headers equal the wanted
// decimal strings.
func requireRevisionHeaders(t *testing.T, recorder *httptest.ResponseRecorder, contentRevision, structureRevision, exportHash string) {
	t.Helper()
	header := recorder.Header()
	if got := header.Get("Content-Revision"); got != contentRevision {
		t.Errorf("Content-Revision = %q, want %q", got, contentRevision)
	}
	if got := header.Get("Structure-Revision"); got != structureRevision {
		t.Errorf("Structure-Revision = %q, want %q", got, structureRevision)
	}
	if got := header.Get("Export-Structure-Hash"); got != exportHash {
		t.Errorf("Export-Structure-Hash = %q, want %q", got, exportHash)
	}
}

// environmentContentRevision reads the environment content revision straight
// from the domain store, independent of the export path.
func (f *p2_009Fixture) environmentContentRevision(t *testing.T, applicationID, env string) int64 {
	t.Helper()
	environment, err := f.environments.Get(context.Background(), applicationID, env)
	if err != nil {
		t.Fatalf("read environment %q: %v", env, err)
	}
	return environment.ContentRevision
}

// structureRevision reads the application structure revision straight from the
// domain store, independent of the export path.
func (f *p2_009Fixture) structureRevision(t *testing.T, applicationID string) int64 {
	t.Helper()
	revisions, err := f.applications.Revisions(context.Background(), applicationID)
	if err != nil {
		t.Fatalf("read application revisions: %v", err)
	}
	return revisions.StructureRevision
}

// namespaceContentRevision reads one namespace content revision straight from
// the domain store, independent of the export path.
func (f *p2_009Fixture) namespaceContentRevision(t *testing.T, ctx *Context, applicationID, env, ns string) int64 {
	t.Helper()
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend)
	revision, err := store.NamespaceContentRevision(context.Background(), applicationID, env, ns)
	if err != nil {
		t.Fatalf("read namespace content revision %q/%q: %v", env, ns, err)
	}
	return revision
}

// ---- cases ----

// snapshotEnvironmentExportRevisionVector proves a complete-environment export
// captures one atomic revision vector: the environment content revision, the
// application structure revision, and the exportStructureHash computed over
// the complete ordered locale list and the complete ASCII-sorted namespace
// set, with the body declaring exactly those sets and ValidateSnapshot
// recomputing the hash from them.
func snapshotEnvironmentExportRevisionVector(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)
	snapshot := result.snapshot

	// The declared target and scope: whole environment (namespace null).
	if snapshot.Target.Application != "acme" || snapshot.Target.Environment != "dev" {
		t.Fatalf("target = %+v, want acme/dev", snapshot.Target)
	}
	if snapshot.Namespace != nil {
		t.Fatalf("environment export declares namespace %q, want null", *snapshot.Namespace)
	}
	// The complete application sets, in their canonical orders: locales in
	// application order (en default source first), namespaces sorted ASCII.
	if strings.Join(snapshot.Locales, ",") != "en,de" {
		t.Fatalf("locales = %v, want [en de]", snapshot.Locales)
	}
	if strings.Join(result.declared, ",") != "admin,app" {
		t.Fatalf("declared namespaces = %v, want [admin app] (ASCII sorted)", result.declared)
	}
	// The revision vector matches independent store reads.
	wantContent := fixture.environmentContentRevision(t, application.ID, "dev")
	wantStructure := fixture.structureRevision(t, application.ID)
	requireRevisionHeaders(t, recorder,
		strconv.FormatInt(wantContent, 10), strconv.FormatInt(wantStructure, 10), snapshot.RevisionVector.ExportStructureHash)
	if wantContent == 0 {
		t.Fatalf("seeded environment content revision is 0; the fixture did not write content")
	}

	// Content semantics: missing vs empty vs present, exact bytes, per-value
	// revisions (DOM-009, DOM-011). namespaces[0]=admin, namespaces[1]=app.
	admin, appNS := snapshot.Namespaces[0], snapshot.Namespaces[1]
	if admin.Slug != "admin" || len(admin.Keys) != 1 || admin.Keys[0].Key != "title" {
		t.Fatalf("admin namespace = %+v, want one key title", admin)
	}
	title := admin.Keys[0]
	if title.Values["en"] != (canonical.Value{Text: "Title", Present: true}) || title.Revisions["en"] != "1" {
		t.Fatalf("title.en = %+v rev %q, want present \"Title\" at version 1", title.Values["en"], title.Revisions["en"])
	}
	if title.Values["de"].Present || title.Revisions["de"] != "0" {
		t.Fatalf("title.de = %+v rev %q, want missing at revision 0", title.Values["de"], title.Revisions["de"])
	}
	if appNS.Slug != "app" || len(appNS.Keys) != 2 {
		t.Fatalf("app namespace keys = %+v, want 2 keys", appNS)
	}
	// Keys sorted ASCII: all-missing < hello.world.
	if appNS.Keys[0].Key != "all-missing" || appNS.Keys[1].Key != "hello.world" {
		t.Fatalf("app keys = %q, %q, want all-missing then hello.world", appNS.Keys[0].Key, appNS.Keys[1].Key)
	}
	allMissing := appNS.Keys[0]
	for _, locale := range []string{"en", "de"} {
		if allMissing.Values[locale].Present || allMissing.Revisions[locale] != "0" {
			t.Fatalf("all-missing.%s = %+v rev %q, want missing/0", locale, allMissing.Values[locale], allMissing.Revisions[locale])
		}
	}
	hello := appNS.Keys[1]
	if hello.Values["en"] != (canonical.Value{Text: "Hello", Present: true}) || hello.Revisions["en"] != "1" {
		t.Fatalf("hello.world.en = %+v rev %q", hello.Values["en"], hello.Revisions["en"])
	}
	// A present empty string is distinct from missing (DOM-009).
	if hello.Values["de"] != (canonical.Value{Text: "", Present: true}) || hello.Revisions["de"] != "1" {
		t.Fatalf("hello.world.de = %+v rev %q, want present empty at version 1", hello.Values["de"], hello.Revisions["de"])
	}
}

// snapshotNamespaceExportSelectedSet proves a namespace export declares its
// selected namespace set: the same complete ordered locale list, exactly the
// one namespace, the per-(environment, namespace) content revision as the
// relevant content revision, and an exportStructureHash computed over the
// declared (locales, [namespace]) pair — distinct from the environment
// export's hash over the complete namespace set.
func snapshotNamespaceExportSelectedSet(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")

	envRecorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	envResult := requireCoherentExport(t, envRecorder, wireJSON)

	recorder := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)
	snapshot := result.snapshot

	if snapshot.Namespace == nil || *snapshot.Namespace != "app" {
		t.Fatalf("namespace export declares namespace %v, want \"app\"", snapshot.Namespace)
	}
	if len(snapshot.Namespaces) != 1 || snapshot.Namespaces[0].Slug != "app" {
		t.Fatalf("namespace export declares namespaces %+v, want exactly [app]", snapshot.Namespaces)
	}
	if strings.Join(snapshot.Locales, ",") != "en,de" {
		t.Fatalf("namespace export locales = %v, want the complete ordered list [en de]", snapshot.Locales)
	}
	// The relevant content revision is the namespace content revision, which
	// differs from the environment content revision once another namespace was
	// written.
	wantNSRevision := fixture.namespaceContentRevision(t, ctx, application.ID, "dev", "app")
	wantEnvRevision := fixture.environmentContentRevision(t, application.ID, "dev")
	if wantNSRevision == wantEnvRevision {
		t.Fatalf("fixture did not diverge namespace and environment content revisions")
	}
	requireRevisionHeaders(t, recorder,
		strconv.FormatInt(wantNSRevision, 10),
		strconv.FormatInt(fixture.structureRevision(t, application.ID), 10),
		snapshot.RevisionVector.ExportStructureHash)
	// The export-scoped hash covers the declared selected set, so it differs
	// from the environment export's hash over the complete set.
	if snapshot.RevisionVector.ExportStructureHash == envResult.snapshot.RevisionVector.ExportStructureHash {
		t.Fatalf("namespace export hash equals environment export hash; the declared sets must scope the hash")
	}
	wantHash, err := canonical.ExportStructureHash([]string{"en", "de"}, []string{"app"})
	if err != nil {
		t.Fatalf("compute expected namespace export hash: %v", err)
	}
	if snapshot.RevisionVector.ExportStructureHash != wantHash {
		t.Fatalf("namespace export hash = %q, want %q over (locales, [app])", snapshot.RevisionVector.ExportStructureHash, wantHash)
	}
	// Only the selected namespace's keys appear.
	keys := snapshot.Namespaces[0].Keys
	if len(keys) != 2 || keys[0].Key != "all-missing" || keys[1].Key != "hello.world" {
		t.Fatalf("namespace export keys = %+v, want all-missing + hello.world", keys)
	}

	// A missing namespace answers 404 resource_not_found (post-gate existence
	// classification), never an empty export.
	missing := getExport(t, handler, secret, exportNSPath("acme", "dev", "nope"), nil)
	requireAPIError(t, missing, http.StatusNotFound, "resource_not_found")
}

// snapshotNDJSONRepresentation proves the NDJSON representation: the header
// record declares the revision vector and namespace slug list, every key
// record follows in sorted order with exactly one LF each, the representation
// hash covers the actual bytes including LFs, and the format is bound into the
// ETag (same snapshot, different format → different ETag).
func snapshotNDJSONRepresentation(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")

	jsonRecorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	jsonResult := requireCoherentExport(t, jsonRecorder, wireJSON)

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	ndjsonResult := requireCoherentExport(t, recorder, wireNDJSON)

	// Same snapshot semantics in both representations.
	if !canonical.Equal(jsonResult.snapshot, ndjsonResult.snapshot) {
		t.Fatalf("JSON and NDJSON representations disagree:\njson: %+v\nndjson: %+v", jsonResult.snapshot, ndjsonResult.snapshot)
	}
	// The representation bytes differ (NDJSON framing + LFs) and the format is
	// bound into the ETag, so the validators differ while the revision vector
	// and exportStructureHash stay identical.
	if jsonResult.reprHash == ndjsonResult.reprHash {
		t.Fatalf("JSON and NDJSON representation hashes are identical")
	}
	if jsonResult.etag.Strong == ndjsonResult.etag.Strong {
		t.Fatalf("format is not bound into the ETag: both representations share %q", jsonResult.etag.Strong)
	}
	if jsonResult.snapshot.RevisionVector != ndjsonResult.snapshot.RevisionVector {
		t.Fatalf("revision vectors differ across formats: %+v vs %+v",
			jsonResult.snapshot.RevisionVector, ndjsonResult.snapshot.RevisionVector)
	}
	// Every record ends with exactly one LF, including the last.
	if !bytes.HasSuffix(ndjsonResult.body, []byte("\n")) || bytes.Contains(ndjsonResult.body, []byte("\n\n")) {
		t.Fatalf("NDJSON framing is not exactly one LF per record")
	}
	if lines := bytes.Count(ndjsonResult.body, []byte("\n")); lines != 1+3 {
		// 1 header + 3 key records (admin/title, app/all-missing, app/hello.world).
		t.Fatalf("NDJSON record count = %d, want 4 (header + 3 keys)", lines)
	}
}

// snapshotConditionalRequests proves conditional GET/HEAD semantics with HTTP
// weak comparison: the current strong validator, the current weak validator,
// the wildcard, and a listed validator each answer 304 with the revision
// headers and no payload; a stale or malformed validator answers 200 with the
// full coherent body.
func snapshotConditionalRequests(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")

	base := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	result := requireCoherentExport(t, base, wireJSON)
	path := exportEnvPath("acme", "dev")

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for name, validator := range map[string]string{
			"strong":   result.etag.Strong,
			"weak":     result.etag.Weak,
			"wildcard": "*",
			"list":     `"v1-other", ` + result.etag.Weak,
		} {
			recorder := doRequest(t, handler, method, path, "",
				mergeHeaders(bearerAuth(secret), map[string]string{"If-None-Match": validator}))
			if recorder.Code != http.StatusNotModified {
				t.Fatalf("%s If-None-Match %s (%s): status %d, want 304 (body %s)", method, name, validator, recorder.Code, recorder.Body.String())
			}
			if recorder.Body.Len() != 0 {
				t.Fatalf("%s If-None-Match %s: 304 carries a payload", method, name)
			}
			// The 304 carries the applicable validator and current revision
			// headers with no body.
			if got := recorder.Header().Get("ETag"); got != result.etag.Strong {
				t.Fatalf("%s If-None-Match %s: 304 ETag = %q, want %q", method, name, got, result.etag.Strong)
			}
			requireRevisionHeaders(t, recorder,
				result.snapshot.RevisionVector.ContentRevision,
				result.snapshot.RevisionVector.StructureRevision,
				result.snapshot.RevisionVector.ExportStructureHash)
			if vary := recorder.Header().Get("Vary"); !strings.Contains(vary, "Accept") || !strings.Contains(vary, "Accept-Encoding") {
				t.Fatalf("%s If-None-Match %s: 304 Vary = %q, want Accept and Accept-Encoding", method, name, vary)
			}
		}
		// A stale validator and a malformed validator both answer 200 with the
		// full coherent body (HEAD: same headers, no body).
		for name, validator := range map[string]string{
			"stale":     `"v1-ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"`,
			"malformed": `W/"v1-unterminated`,
		} {
			recorder := doRequest(t, handler, method, path, "",
				mergeHeaders(bearerAuth(secret), map[string]string{"If-None-Match": validator}))
			if recorder.Code != http.StatusOK {
				t.Fatalf("%s If-None-Match %s: status %d, want 200", method, name, recorder.Code)
			}
			if method == http.MethodGet {
				requireCoherentExport(t, recorder, wireJSON)
			} else if recorder.Body.Len() != 0 {
				t.Fatalf("HEAD %s answers a body", name)
			}
		}
	}
}

// snapshotGzipWeakETag proves the gzip representation: Content-Encoding: gzip
// with the corresponding WEAK ETag and Vary: Accept, Accept-Encoding, the same
// base tag as the identity strong ETag (the representation hash covers the
// uncompressed bytes), a gunzipped body byte-identical to the identity body,
// and weak-comparison conditional requests in both variants.
func snapshotGzipWeakETag(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	identity := getExport(t, handler, secret, path, nil)
	identityResult := requireCoherentExport(t, identity, wireJSON)

	recorder := getExport(t, handler, secret, path, map[string]string{"Accept-Encoding": "gzip"})
	if recorder.Code != http.StatusOK {
		t.Fatalf("gzip export status = %d, want 200", recorder.Code)
	}
	header := recorder.Header()
	if got := header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := header.Get("ETag"); got != identityResult.etag.Weak {
		t.Fatalf("gzip ETag = %q, want the corresponding weak tag %q", got, identityResult.etag.Weak)
	}
	if strings.HasPrefix(header.Get("ETag"), `"`) {
		t.Fatalf("gzip response emitted a strong ETag %q", header.Get("ETag"))
	}
	if vary := header.Get("Vary"); !strings.Contains(vary, "Accept") || !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("gzip Vary = %q, want Accept and Accept-Encoding", vary)
	}
	// The revision headers describe the same snapshot as the identity response.
	requireRevisionHeaders(t, recorder,
		identityResult.snapshot.RevisionVector.ContentRevision,
		identityResult.snapshot.RevisionVector.StructureRevision,
		identityResult.snapshot.RevisionVector.ExportStructureHash)
	// Gunzip yields exactly the identity bytes, and the weak ETag recomputes
	// from those uncompressed bytes.
	reader, err := gzip.NewReader(bytes.NewReader(recorder.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	gunzipped, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gunzip body: %v", err)
	}
	if !bytes.Equal(gunzipped, identityResult.body) {
		t.Fatalf("gunzipped body differs from the identity representation")
	}
	recomputed, err := canonical.ComputeETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target: canonical.ETagTarget{
			Application: identityResult.snapshot.Target.Application,
			Environment: identityResult.snapshot.Target.Environment,
			Namespace:   identityResult.snapshot.Namespace,
		},
		Format:               "canonical-json",
		ContentRevision:      identityResult.snapshot.RevisionVector.ContentRevision,
		ExportStructureHash:  identityResult.snapshot.RevisionVector.ExportStructureHash,
		RepresentationSHA256: canonical.SHA256(gunzipped),
	})
	if err != nil {
		t.Fatalf("recompute gzip ETag: %v", err)
	}
	if header.Get("ETag") != recomputed.Weak {
		t.Fatalf("gzip ETag %q does not recompute from the uncompressed bytes (%q)", header.Get("ETag"), recomputed.Weak)
	}

	// Conditional requests use weak comparison in both variants: the identity
	// strong tag and the gzip weak tag each answer 304 for a gzip-negotiated
	// request, and the gzip weak tag answers 304 for an identity request.
	for name, headers := range map[string]map[string]string{
		"gzip request + strong tag":   {"Accept-Encoding": "gzip", "If-None-Match": identityResult.etag.Strong},
		"gzip request + weak tag":     {"Accept-Encoding": "gzip", "If-None-Match": identityResult.etag.Weak},
		"identity request + weak tag": {"If-None-Match": identityResult.etag.Weak},
	} {
		conditional := getExport(t, handler, secret, path, headers)
		if conditional.Code != http.StatusNotModified {
			t.Fatalf("%s: status %d, want 304", name, conditional.Code)
		}
		if conditional.Body.Len() != 0 {
			t.Fatalf("%s: 304 carries a payload", name)
		}
	}
	// The gzip-negotiated 304 emits the weak (applicable) validator.
	gzipConditional := getExport(t, handler, secret, path,
		map[string]string{"Accept-Encoding": "gzip", "If-None-Match": identityResult.etag.Weak})
	if got := gzipConditional.Header().Get("ETag"); got != identityResult.etag.Weak {
		t.Fatalf("gzip 304 ETag = %q, want the weak applicable validator %q", got, identityResult.etag.Weak)
	}
}

// snapshotStaleValidatorNewBody proves the ADR-0019 section 5 rule on a
// content change: after a write advances the content revision, the OLD
// validator receives 200 with the new coherent body and revision headers (never
// a stale-body 304), and the NEW current validator may receive 304.
func snapshotStaleValidatorNewBody(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	before := getExport(t, handler, secret, path, nil)
	beforeResult := requireCoherentExport(t, before, wireJSON)

	// A content write advances the environment content revision.
	fixture.seedValue(t, ctx, handler, secret, "acme", "dev", "app", "hello.world", "en", "Hello v2")

	// The old validator receives 200 with the new coherent body.
	stale := getExport(t, handler, secret, path, map[string]string{"If-None-Match": beforeResult.etag.Strong})
	afterResult := requireCoherentExport(t, stale, wireJSON)
	if afterResult.snapshot.RevisionVector.ContentRevision == beforeResult.snapshot.RevisionVector.ContentRevision {
		t.Fatalf("content revision did not advance after the write")
	}
	if afterResult.etag.Strong == beforeResult.etag.Strong {
		t.Fatalf("ETag did not change after the content write")
	}
	if !bytes.Contains(afterResult.body, []byte("Hello v2")) {
		t.Fatalf("new body does not contain the written value")
	}
	// The new current validator may receive 304.
	current := getExport(t, handler, secret, path, map[string]string{"If-None-Match": afterResult.etag.Strong})
	if current.Code != http.StatusNotModified {
		t.Fatalf("current validator status = %d, want 304", current.Code)
	}
}

// snapshotConcurrentWriters proves snapshot consistency under concurrent
// writers: while several goroutines write values, every export returns one
// coherent atomic revision vector — the body validates, the revision headers
// match the body's embedded vector, and the ETag recomputes from the actual
// bytes. After the writers quiesce, a final export matches independent store
// reads exactly.
func snapshotConcurrentWriters(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	const writers = 3
	const writesPerWriter = 4
	const readers = 2
	const readsPerReader = 6

	// Pre-generate the idempotency keys and request bodies so the goroutines
	// share no fixture state mid-flight.
	keys := make([][]string, writers)
	bodies := make([][]string, writers)
	for w := 0; w < writers; w++ {
		for i := 0; i < writesPerWriter; i++ {
			keys[w] = append(keys[w], fixture.nextKey(t, ctx))
			bodies[w] = append(bodies[w], valueBodyJSON(t, "value-"+strconv.Itoa(w)+"-"+strconv.Itoa(i), nil))
		}
	}

	start := make(chan struct{})
	errs := make(chan string, writers*writesPerWriter+readers*readsPerReader)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < writesPerWriter; i++ {
				recorder := doRequestBackground(handler, http.MethodPut,
					valuePath("acme", "dev", "app", "hello.world", "en"), bodies[w][i],
					mergeHeaders(bearerAuth(secret), withIdempotencyKey(keys[w][i])))
				if recorder.Code != http.StatusOK {
					errs <- fmt.Sprintf("writer %d write %d: status %d (body %s)", w, i, recorder.Code, recorder.Body.String())
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			<-start
			for i := 0; i < readsPerReader; i++ {
				recorder := doRequestBackground(handler, http.MethodGet, path, "", bearerAuth(secret))
				if _, err := checkCoherentExport(recorder, wireJSON); err != nil {
					errs <- fmt.Sprintf("reader %d read %d: %v", r, i, err)
				}
			}
		}(r)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		t.Fatal("concurrent export coherence failures above")
	}

	// After quiescing, the final export matches independent store reads
	// exactly: the environment content revision equals the store's.
	final := getExport(t, handler, secret, path, nil)
	finalResult := requireCoherentExport(t, final, wireJSON)
	wantContent := fixture.environmentContentRevision(t, application.ID, "dev")
	if finalResult.snapshot.RevisionVector.ContentRevision != strconv.FormatInt(wantContent, 10) {
		t.Fatalf("final export content revision = %q, want store revision %d",
			finalResult.snapshot.RevisionVector.ContentRevision, wantContent)
	}
}

// snapshotLocaleReorder proves an export-affecting structure-only change:
// reordering the ordered locale list increments the application structure
// revision, changes the exportStructureHash (locale order is significant) and
// the ETag, leaves the content revision untouched, and gives the old validator
// a 200 with the new coherent body while the new validator may receive 304.
func snapshotLocaleReorder(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	before := getExport(t, handler, secret, path, nil)
	beforeResult := requireCoherentExport(t, before, wireJSON)

	// Structure-only change: reorder locales de,en (no content write).
	if err := fixture.languages.Reorder(context.Background(), application.ID, []string{"de", "en"}); err != nil {
		t.Fatalf("reorder languages: %v", err)
	}

	after := getExport(t, handler, secret, path, map[string]string{"If-None-Match": beforeResult.etag.Strong})
	afterResult := requireCoherentExport(t, after, wireJSON)

	// Structure revision incremented; content revision untouched.
	if afterResult.snapshot.RevisionVector.StructureRevision == beforeResult.snapshot.RevisionVector.StructureRevision {
		t.Fatalf("locale reorder did not increment the structure revision")
	}
	if afterResult.snapshot.RevisionVector.ContentRevision != beforeResult.snapshot.RevisionVector.ContentRevision {
		t.Fatalf("locale reorder changed the content revision: %q -> %q",
			beforeResult.snapshot.RevisionVector.ContentRevision, afterResult.snapshot.RevisionVector.ContentRevision)
	}
	// Locale order is significant for the export-structure hash.
	if afterResult.snapshot.RevisionVector.ExportStructureHash == beforeResult.snapshot.RevisionVector.ExportStructureHash {
		t.Fatalf("locale reorder left exportStructureHash unchanged")
	}
	if strings.Join(afterResult.snapshot.Locales, ",") != "de,en" {
		t.Fatalf("reordered locales = %v, want [de en]", afterResult.snapshot.Locales)
	}
	// The old validator received 200 with the new coherent body (not a stale
	// 304), and the ETag changed.
	if after.Code != http.StatusOK {
		t.Fatalf("old validator after locale reorder: status %d, want 200", after.Code)
	}
	if afterResult.etag.Strong == beforeResult.etag.Strong {
		t.Fatalf("locale reorder left the ETag unchanged")
	}
	// The new current validator may receive 304.
	current := getExport(t, handler, secret, path, map[string]string{"If-None-Match": afterResult.etag.Strong})
	if current.Code != http.StatusNotModified {
		t.Fatalf("current validator after locale reorder: status %d, want 304", current.Code)
	}
}

// snapshotNamespaceAdd proves a namespace-set structure-only change changes
// the exportStructureHash and ETag while leaving the content revision
// untouched, and that the new empty namespace is declared in the export.
func snapshotNamespaceAdd(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	before := getExport(t, handler, secret, path, nil)
	beforeResult := requireCoherentExport(t, before, wireJSON)

	if _, err := fixture.namespaces.Add(context.Background(), application.ID, "zeta", "Zeta"); err != nil {
		t.Fatalf("add namespace: %v", err)
	}

	after := getExport(t, handler, secret, path, map[string]string{"If-None-Match": beforeResult.etag.Strong})
	afterResult := requireCoherentExport(t, after, wireJSON)

	if afterResult.snapshot.RevisionVector.ExportStructureHash == beforeResult.snapshot.RevisionVector.ExportStructureHash {
		t.Fatalf("namespace add left exportStructureHash unchanged")
	}
	if afterResult.snapshot.RevisionVector.ContentRevision != beforeResult.snapshot.RevisionVector.ContentRevision {
		t.Fatalf("namespace add changed the content revision")
	}
	if afterResult.snapshot.RevisionVector.StructureRevision == beforeResult.snapshot.RevisionVector.StructureRevision {
		t.Fatalf("namespace add did not increment the structure revision")
	}
	if strings.Join(afterResult.declared, ",") != "admin,app,zeta" {
		t.Fatalf("declared namespaces = %v, want [admin app zeta]", afterResult.declared)
	}
	// The new namespace is declared with zero keys.
	for _, namespace := range afterResult.snapshot.Namespaces {
		if namespace.Slug == "zeta" && len(namespace.Keys) != 0 {
			t.Fatalf("new namespace zeta declares %d keys, want 0", len(namespace.Keys))
		}
	}
	if afterResult.etag.Strong == beforeResult.etag.Strong {
		t.Fatalf("namespace add left the ETag unchanged")
	}
}

// snapshotEnvironmentReorder proves the ADR-0019 section 5 environment-only
// reorder rule — the same-hash/different-body ETag case: reordering
// environments increments the application structure revision but leaves the
// exportStructureHash unchanged (environment order is excluded from the
// export-structure input); because the body embeds structureRevision, the
// exact body bytes and therefore the ETag change; the old validator receives
// 200 with the new coherent body/revision, and the new current validator may
// receive 304.
func snapshotEnvironmentReorder(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	before := getExport(t, handler, secret, path, nil)
	beforeResult := requireCoherentExport(t, before, wireJSON)

	// Environment-only reorder: swap dev/prod. No content and no locale or
	// namespace change.
	if err := fixture.environments.Reorder(context.Background(), application.ID, []string{"prod", "dev"}); err != nil {
		t.Fatalf("reorder environments: %v", err)
	}

	// The old validator receives 200 with the new coherent body.
	after := getExport(t, handler, secret, path, map[string]string{"If-None-Match": beforeResult.etag.Strong})
	if after.Code != http.StatusOK {
		t.Fatalf("old validator after environment reorder: status %d, want 200 with the new body", after.Code)
	}
	afterResult := requireCoherentExport(t, after, wireJSON)

	// The application structure revision incremented (it still binds
	// copy/receipt coherence — live receipt verification is P4-003 scope).
	if afterResult.snapshot.RevisionVector.StructureRevision == beforeResult.snapshot.RevisionVector.StructureRevision {
		t.Fatalf("environment reorder did not increment the structure revision")
	}
	wantStructure := fixture.structureRevision(t, application.ID)
	if afterResult.snapshot.RevisionVector.StructureRevision != strconv.FormatInt(wantStructure, 10) {
		t.Fatalf("structure revision header = %q, want store revision %d",
			afterResult.snapshot.RevisionVector.StructureRevision, wantStructure)
	}
	// The exportStructureHash is UNCHANGED (environment order is excluded).
	if afterResult.snapshot.RevisionVector.ExportStructureHash != beforeResult.snapshot.RevisionVector.ExportStructureHash {
		t.Fatalf("environment-only reorder changed exportStructureHash: %q -> %q",
			beforeResult.snapshot.RevisionVector.ExportStructureHash, afterResult.snapshot.RevisionVector.ExportStructureHash)
	}
	// The content revision is unchanged.
	if afterResult.snapshot.RevisionVector.ContentRevision != beforeResult.snapshot.RevisionVector.ContentRevision {
		t.Fatalf("environment reorder changed the content revision")
	}
	// Same hash, different body: the embedded structureRevision changed the
	// exact bytes, so the exact-byte ETag changed (MAY change, realized).
	if bytes.Equal(afterResult.body, beforeResult.body) {
		t.Fatalf("environment reorder left the exact body bytes unchanged; the embedded structureRevision must move them")
	}
	if afterResult.reprHash == beforeResult.reprHash {
		t.Fatalf("environment reorder left the representation hash unchanged")
	}
	if afterResult.etag.Strong == beforeResult.etag.Strong {
		t.Fatalf("same-hash/different-body reorder left the ETag unchanged")
	}
	if !bytes.Contains(afterResult.body, []byte(`"structureRevision":"`+afterResult.snapshot.RevisionVector.StructureRevision+`"`)) {
		t.Fatalf("new body does not embed the new structureRevision %q", afterResult.snapshot.RevisionVector.StructureRevision)
	}
	// The new current validator may receive 304.
	current := getExport(t, handler, secret, path, map[string]string{"If-None-Match": afterResult.etag.Strong})
	if current.Code != http.StatusNotModified {
		t.Fatalf("current validator after environment reorder: status %d, want 304", current.Code)
	}
	requireRevisionHeaders(t, current,
		afterResult.snapshot.RevisionVector.ContentRevision,
		afterResult.snapshot.RevisionVector.StructureRevision,
		afterResult.snapshot.RevisionVector.ExportStructureHash)
}

// snapshotExportAuthorization proves the AUTH-003/AUTH-009 export boundary:
// content.read is required (a write-only caller is denied), the direct gate
// answers 403 (never the anti-enumeration 404) on denial, a namespace-scoped
// grant satisfies its namespace export but never a complete-environment
// export (fail closed, never silently narrowed), an environment-scoped grant
// satisfies both, and unknown slugs answer 404.
func snapshotExportAuthorization(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	writer := fixture.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeContentWrite)
	fixture.seedValue(t, ctx, handler, writer, "acme", "dev", "app", "k", "en", "v")

	// Write-only caller: content.write does not imply content.read (AUTH-003).
	writeOnly := fixture.addAPIKey(t, application, domain.ScopeContentWrite)
	recorder := getExport(t, handler, writeOnly, exportEnvPath("acme", "dev"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = getExport(t, handler, writeOnly, exportNSPath("acme", "dev", "app"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Namespace-scoped grant: its namespace export succeeds, the
	// complete-environment export is denied fail-closed (never narrowed), and
	// a different namespace is denied.
	nsReader := fixture.addAPIKey(t, application, domain.Scope("ns:dev:app:content.read"))
	recorder = getExport(t, handler, nsReader, exportNSPath("acme", "dev", "app"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("namespace-scoped grant namespace export: status %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	requireCoherentExport(t, recorder, wireJSON)
	recorder = getExport(t, handler, nsReader, exportEnvPath("acme", "dev"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = getExport(t, handler, nsReader, exportNSPath("acme", "dev", "admin"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Environment-scoped grant: both export shapes succeed in its environment.
	envReader := fixture.addAPIKey(t, application, domain.Scope("env:dev:content.read"))
	recorder = getExport(t, handler, envReader, exportEnvPath("acme", "dev"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment-scoped grant environment export: status %d, want 200", recorder.Code)
	}
	recorder = getExport(t, handler, envReader, exportNSPath("acme", "dev", "app"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment-scoped grant namespace export: status %d, want 200", recorder.Code)
	}
	// ...but not another environment.
	recorder = getExport(t, handler, envReader, exportEnvPath("acme", "prod"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// A caller with no grants is denied 403 by the direct gate — never the
	// anti-enumeration 404 — under BOTH policy settings.
	stranger := fixture.addAPIKey(t, application)
	for _, antiEnumeration := range []bool{false, true} {
		strictHandler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, antiEnumeration)
		recorder = getExport(t, strictHandler, stranger, exportEnvPath("acme", "dev"), nil)
		requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	}

	// Unknown application slug answers 404 at resolution; unknown environment
	// answers 404 post-gate for an authorized caller.
	reader := fixture.addAPIKey(t, application, domain.ScopeContentRead)
	recorder = getExport(t, handler, reader, exportEnvPath("missing", "dev"), nil)
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")
	recorder = getExport(t, handler, reader, exportEnvPath("acme", "missing"), nil)
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")

	// Malformed path segments answer 400 grant-independently.
	recorder = getExport(t, handler, stranger, exportEnvPath("Acme", "dev"), nil)
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// snapshotNegotiationErrors proves the closed negotiation contract: an
// unsupported Accept answers 400, a canonical media type at an unsupported
// schema version answers 400 schema_version_unsupported, an Accept-Encoding
// that excludes every available coding answers 400, and query params or a
// request body on the export routes answer 400 grant-independently.
func snapshotNegotiationErrors(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	recorder := getExport(t, handler, secret, path, map[string]string{"Accept": "text/csv"})
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	recorder = getExport(t, handler, secret, path,
		map[string]string{"Accept": "application/vnd.i18n.canonical+json; schema=2"})
	requireAPIError(t, recorder, http.StatusBadRequest, "schema_version_unsupported")

	recorder = getExport(t, handler, secret, path, map[string]string{"Accept-Encoding": "identity;q=0, gzip;q=0"})
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Wildcard Accept selects the default canonical JSON representation.
	recorder = getExport(t, handler, secret, path, map[string]string{"Accept": "*/*"})
	requireCoherentExport(t, recorder, wireJSON)

	// An explicit q=0 refusal overrides a wildcard (RFC 7231 most-specific
	// match): JSON refused + wildcard still acceptable answers 400 rather
	// than serving the refused representation.
	recorder = getExport(t, handler, secret, path,
		map[string]string{"Accept": "application/vnd.i18n.canonical+json; q=0, */*; q=1"})
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// A lower-q supported range still wins over no match at all.
	recorder = getExport(t, handler, secret, path,
		map[string]string{"Accept": "application/vnd.i18n.canonical+ndjson; schema=1; q=0.5, text/csv; q=1"})
	requireCoherentExport(t, recorder, wireNDJSON)

	// Highest q wins among supported ranges in BOTH directions (round-1
	// minor: the branch was untested).
	recorder = getExport(t, handler, secret, path, map[string]string{"Accept": "application/vnd.i18n.canonical+json; q=0.5, application/vnd.i18n.canonical+ndjson; q=0.9"})
	requireCoherentExport(t, recorder, wireNDJSON)
	recorder = getExport(t, handler, secret, path, map[string]string{"Accept": "application/vnd.i18n.canonical+ndjson; q=0.5, application/vnd.i18n.canonical+json; q=0.9"})
	requireCoherentExport(t, recorder, wireJSON)

	// Out-of-range and non-numeric q values are malformed: the range is
	// skipped, never honored, so an only-malformed Accept list answers 400
	// (round-1 minor: q values are range-checked to [0,1]).
	for _, accept := range []string{
		"application/vnd.i18n.canonical+ndjson; q=2",
		"application/vnd.i18n.canonical+ndjson; q=-1",
		"application/vnd.i18n.canonical+ndjson; q=NaN",
		"application/vnd.i18n.canonical+ndjson; q=abc",
	} {
		recorder = getExport(t, handler, secret, path, map[string]string{"Accept": accept})
		requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
	}
	// A malformed q on one range does not poison a well-formed sibling.
	recorder = getExport(t, handler, secret, path, map[string]string{"Accept": "application/vnd.i18n.canonical+ndjson; q=2, application/vnd.i18n.canonical+json; q=0.5"})
	requireCoherentExport(t, recorder, wireJSON)

	// Query params and request bodies are outside the closed export contract.
	recorder = doRequest(t, handler, http.MethodGet, path+"?limit=1", "", bearerAuth(secret))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
	recorder = doRequest(t, handler, http.MethodGet, path, "{}", bearerAuth(secret))
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// snapshotNeverWrittenScopeRevisionZero proves the never-written scope
// end-to-end (round-1 minor): a fresh environment and namespace export capture
// content revision "0" with the complete declared sets and empty keys arrays,
// the zero validator is stable across conditional polls (304 with the same
// headers), and the first write advances the revision off zero so the old
// validator receives 200 with the new coherent body.
func snapshotNeverWrittenScopeRevisionZero(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	// No content writes: both content revisions are still zero.

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)
	if result.snapshot.RevisionVector.ContentRevision != "0" {
		t.Fatalf("never-written environment export content revision = %q, want \"0\"",
			result.snapshot.RevisionVector.ContentRevision)
	}
	if want := fixture.environmentContentRevision(t, application.ID, "dev"); want != 0 {
		t.Fatalf("fixture environment content revision = %d, want 0 (no content written)", want)
	}
	requireRevisionHeaders(t, recorder, "0",
		strconv.FormatInt(fixture.structureRevision(t, application.ID), 10),
		result.snapshot.RevisionVector.ExportStructureHash)
	// The complete declared sets with empty keys arrays.
	if strings.Join(result.snapshot.Locales, ",") != "en,de" {
		t.Fatalf("locales = %v, want [en de]", result.snapshot.Locales)
	}
	if strings.Join(result.declared, ",") != "admin,app" {
		t.Fatalf("declared namespaces = %v, want [admin app]", result.declared)
	}
	for _, namespace := range result.snapshot.Namespaces {
		if len(namespace.Keys) != 0 {
			t.Fatalf("never-written namespace %q declares %d keys, want 0", namespace.Slug, len(namespace.Keys))
		}
	}

	// The namespace export of the never-written namespace also captures
	// revision "0" (no translation_namespace_revisions row exists yet).
	nsRecorder := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"), nil)
	nsResult := requireCoherentExport(t, nsRecorder, wireJSON)
	if nsResult.snapshot.RevisionVector.ContentRevision != "0" {
		t.Fatalf("never-written namespace export content revision = %q, want \"0\"",
			nsResult.snapshot.RevisionVector.ContentRevision)
	}
	if len(nsResult.snapshot.Namespaces) != 1 || len(nsResult.snapshot.Namespaces[0].Keys) != 0 {
		t.Fatalf("never-written namespace export declares %+v, want one empty namespace", nsResult.snapshot.Namespaces)
	}

	// The zero validator is stable: conditional polls answer 304 carrying
	// exactly the full-path validator and revision headers.
	for i := 0; i < 2; i++ {
		conditional := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
			map[string]string{"If-None-Match": result.etag.Strong})
		if conditional.Code != http.StatusNotModified {
			t.Fatalf("never-written conditional poll %d: status %d, want 304", i, conditional.Code)
		}
		if got := conditional.Header().Get("ETag"); got != result.etag.Strong {
			t.Fatalf("never-written 304 ETag = %q, want %q", got, result.etag.Strong)
		}
		requireRevisionHeaders(t, conditional, "0",
			result.snapshot.RevisionVector.StructureRevision,
			result.snapshot.RevisionVector.ExportStructureHash)
	}

	// The first write advances the revision off zero; the old validator
	// receives 200 with the new coherent body.
	fixture.seedValue(t, ctx, handler, secret, "acme", "dev", "app", "k", "en", "v")
	stale := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"If-None-Match": result.etag.Strong})
	after := requireCoherentExport(t, stale, wireJSON)
	if after.snapshot.RevisionVector.ContentRevision == "0" {
		t.Fatalf("content revision stayed \"0\" after the first write")
	}
	if after.etag.Strong == result.etag.Strong {
		t.Fatalf("ETag did not change after the first write")
	}
}

// snapshotConditionalShortCircuitCoherence proves the P3-001 round-1 MAJOR-4
// conditional short-circuit: once a full read has populated the validator
// cache, conditional polls answer 304 from the cheap revision-vector read
// carrying EXACTLY the validator and revision headers the full path computed;
// the gzip variant shares the cached entry and answers with the weak
// applicable validator; a content write moves the vector so the old validator
// receives 200 with the new coherent body and the new validator 304; and one
// scope's validator never satisfies another scope (cache keys are
// scope-separated).
func snapshotConditionalShortCircuitCoherence(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	// Warm the cache with a full read.
	warm := getExport(t, handler, secret, path, nil)
	warmResult := requireCoherentExport(t, warm, wireJSON)
	vector := warmResult.snapshot.RevisionVector

	// Repeated conditional polls answer 304 through the short-circuit with
	// exactly the full-path validator and revision headers.
	for i := 0; i < 3; i++ {
		conditional := getExport(t, handler, secret, path,
			map[string]string{"If-None-Match": warmResult.etag.Strong})
		if conditional.Code != http.StatusNotModified {
			t.Fatalf("short-circuit poll %d: status %d, want 304 (body %s)", i, conditional.Code, conditional.Body.String())
		}
		if conditional.Body.Len() != 0 {
			t.Fatalf("short-circuit poll %d: 304 carries a payload", i)
		}
		if got := conditional.Header().Get("ETag"); got != warmResult.etag.Strong {
			t.Fatalf("short-circuit poll %d: ETag = %q, want the full-path validator %q", i, got, warmResult.etag.Strong)
		}
		requireRevisionHeaders(t, conditional,
			vector.ContentRevision, vector.StructureRevision, vector.ExportStructureHash)
	}

	// The gzip variant shares the cached entry (the representation hash
	// covers the uncompressed bytes) and answers 304 with the WEAK
	// applicable validator.
	gzipConditional := getExport(t, handler, secret, path,
		map[string]string{"Accept-Encoding": "gzip", "If-None-Match": warmResult.etag.Weak})
	if gzipConditional.Code != http.StatusNotModified {
		t.Fatalf("gzip short-circuit: status %d, want 304", gzipConditional.Code)
	}
	if got := gzipConditional.Header().Get("ETag"); got != warmResult.etag.Weak {
		t.Fatalf("gzip short-circuit ETag = %q, want the weak applicable validator %q", got, warmResult.etag.Weak)
	}

	// The namespace export is a different cache scope: the environment
	// export's validator never satisfies it (200 with the namespace body),
	// and its own current validator answers 304.
	nsPath := exportNSPath("acme", "dev", "app")
	crossScope := getExport(t, handler, secret, nsPath,
		map[string]string{"If-None-Match": warmResult.etag.Strong})
	nsResult := requireCoherentExport(t, crossScope, wireJSON)
	if nsResult.etag.Strong == warmResult.etag.Strong {
		t.Fatalf("namespace export recomputed the environment export's validator; scopes must separate")
	}
	nsConditional := getExport(t, handler, secret, nsPath,
		map[string]string{"If-None-Match": nsResult.etag.Strong})
	if nsConditional.Code != http.StatusNotModified {
		t.Fatalf("namespace short-circuit: status %d, want 304", nsConditional.Code)
	}

	// A content write moves the vector: the old validator receives 200 with
	// the new coherent body (cache miss, full read), which repopulates the
	// cache under the new vector.
	fixture.seedValue(t, ctx, handler, secret, "acme", "dev", "app", "hello.world", "en", "Hello v2")
	stale := getExport(t, handler, secret, path,
		map[string]string{"If-None-Match": warmResult.etag.Strong})
	after := requireCoherentExport(t, stale, wireJSON)
	if after.snapshot.RevisionVector.ContentRevision == vector.ContentRevision {
		t.Fatalf("content revision did not advance after the write")
	}
	if after.etag.Strong == warmResult.etag.Strong {
		t.Fatalf("ETag did not change after the write")
	}
	if !bytes.Contains(after.body, []byte("Hello v2")) {
		t.Fatalf("new body does not contain the written value")
	}

	// The new current validator answers 304 from the repopulated cache,
	// carrying the new vector's headers.
	current := getExport(t, handler, secret, path,
		map[string]string{"If-None-Match": after.etag.Strong})
	if current.Code != http.StatusNotModified {
		t.Fatalf("new current validator: status %d, want 304", current.Code)
	}
	if got := current.Header().Get("ETag"); got != after.etag.Strong {
		t.Fatalf("new current 304 ETag = %q, want %q", got, after.etag.Strong)
	}
	requireRevisionHeaders(t, current,
		after.snapshot.RevisionVector.ContentRevision,
		after.snapshot.RevisionVector.StructureRevision,
		after.snapshot.RevisionVector.ExportStructureHash)
}

// snapshotGoldenFixtures proves the golden actual-byte fixtures: the
// deterministic seeded scenario produces byte-identical canonical bodies on
// both backends, pinned in docs/contract/fixtures/snapshots/, with the
// revision vector and strong/weak ETags pinned in the revision golden and
// independently recomputed from the actual bytes.
func snapshotGoldenFixtures(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedDeterministicContent(t, ctx, handler, secret, "acme")

	envJSON := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	envJSONResult := requireCoherentExport(t, envJSON, wireJSON)
	envNDJSON := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	envNDJSONResult := requireCoherentExport(t, envNDJSON, wireNDJSON)
	nsJSON := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"), nil)
	nsJSONResult := requireCoherentExport(t, nsJSON, wireJSON)

	for name, got := range map[string][]byte{
		"environment-export-v1.json":   envJSONResult.body,
		"environment-export-v1.ndjson": envNDJSONResult.body,
		"namespace-export-v1.json":     nsJSONResult.body,
	} {
		want := loadSnapshotFixture(t, name)
		if !bytes.Equal(got, want) {
			t.Errorf("golden fixture %s mismatch\n got: %s\nwant: %s", name, got, want)
		}
	}

	// The revision golden pins the revision vector and both validator forms
	// for each representation; the test recomputes them independently from
	// the actual bytes and compares against the golden values.
	golden := loadRevisionGolden(t)
	assertGoldenRevision(t, golden, "environmentJson", envJSONResult)
	assertGoldenRevision(t, golden, "environmentNdjson", envNDJSONResult)
	assertGoldenRevision(t, golden, "namespaceJson", nsJSONResult)
}

// snapshotOpenAPIContract proves the two export routes are documented in the
// OpenAPI document with the expected operationIds and snapshot responses,
// complementing the pinned internal/translations operations registry (which
// the P2-009 suite ratifies separately).
func snapshotOpenAPIContract(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI document has no paths object")
	}
	for route, operationID := range map[string]string{
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/export":                            "exportEnvironment",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/export": "exportNamespace",
	} {
		pathItem, ok := paths[route].(map[string]any)
		if !ok {
			t.Errorf("export route %q is not documented in the OpenAPI paths", route)
			continue
		}
		get, ok := pathItem["get"].(map[string]any)
		if !ok {
			t.Errorf("export route %q has no GET operation", route)
			continue
		}
		if get["operationId"] != operationID {
			t.Errorf("export route %q operationId = %v, want %q", route, get["operationId"], operationID)
		}
		responses, ok := get["responses"].(map[string]any)
		if !ok {
			t.Errorf("export route %q has no responses object", route)
			continue
		}
		for _, status := range []string{"200", "304"} {
			if _, ok := responses[status]; !ok {
				t.Errorf("export route %q documents no %s response", route, status)
			}
		}
	}
}

// ---- golden fixture loading ----

// snapshotFixtureRoot locates the repository root by walking up from this
// source file to go.mod (the same working-directory-independent pattern
// loadOpenAPIDocument uses), so the golden fixtures load identically under
// `go test ./conformance/` and the cmd/conformance verification adapter.
func snapshotFixtureRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate conformance test source")
	}
	directory := filepath.Dir(file)
	for {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatalf("could not locate repository go.mod from %s", filepath.Dir(file))
		}
		directory = parent
	}
}

// loadSnapshotFixture reads one golden snapshot body from
// docs/contract/fixtures/snapshots/.
func loadSnapshotFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(snapshotFixtureRoot(t), "docs", "contract", "fixtures", "snapshots", name))
	if err != nil {
		t.Fatalf("read golden snapshot fixture %s: %v", name, err)
	}
	return raw
}

// revisionGolden is the parsed revision-vector/ETag golden document.
type revisionGolden struct {
	SchemaVersion   int                       `json:"schemaVersion"`
	Kind            string                    `json:"kind"`
	Representations map[string]goldenRevision `json:"representations"`
}

// goldenRevision is one representation's pinned revision vector and validators.
type goldenRevision struct {
	ContentRevision      string `json:"contentRevision"`
	StructureRevision    string `json:"structureRevision"`
	ExportStructureHash  string `json:"exportStructureHash"`
	RepresentationSHA256 string `json:"representationSha256"`
	StrongETag           string `json:"strongEtag"`
	WeakETag             string `json:"weakEtag"`
}

// loadRevisionGolden reads docs/contract/fixtures/snapshots/revision-vector-etag-v1.json.
func loadRevisionGolden(t *testing.T) revisionGolden {
	t.Helper()
	raw := loadSnapshotFixture(t, "revision-vector-etag-v1.json")
	var golden revisionGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse revision golden: %v", err)
	}
	if golden.SchemaVersion != 1 || golden.Kind != "snapshot-revision-vector-etag" {
		t.Fatalf("revision golden schemaVersion/kind = %d/%q", golden.SchemaVersion, golden.Kind)
	}
	return golden
}

// assertGoldenRevision asserts one representation's revision vector,
// representation hash, and both validator forms equal the golden values AND
// the independently recomputed values from the actual response.
func assertGoldenRevision(t *testing.T, golden revisionGolden, name string, result exportResponse) {
	t.Helper()
	want, ok := golden.Representations[name]
	if !ok {
		t.Fatalf("revision golden has no representation %q", name)
	}
	vector := result.snapshot.RevisionVector
	if vector.ContentRevision != want.ContentRevision ||
		vector.StructureRevision != want.StructureRevision ||
		vector.ExportStructureHash != want.ExportStructureHash {
		t.Errorf("%s revision vector = %+v, want golden %+v", name, vector, want)
	}
	if result.reprHash != want.RepresentationSHA256 {
		t.Errorf("%s representation hash = %q, want golden %q", name, result.reprHash, want.RepresentationSHA256)
	}
	if result.etag.Strong != want.StrongETag || result.etag.Weak != want.WeakETag {
		t.Errorf("%s validators = %q / %q, want golden %q / %q",
			name, result.etag.Strong, result.etag.Weak, want.StrongETag, want.WeakETag)
	}
}
