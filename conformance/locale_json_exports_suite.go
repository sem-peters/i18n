package conformance

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// LocaleJSONExportsSuite is the executable mapping for
// `make conformance SUITE=locale_json_exports` (implementation plan P3-004,
// REQ API-007). It proves the per-locale nested JSON convenience format:
// one locale per export, dotted keys become nested objects, missing values
// are OMITTED (never null), empty strings are preserved, and Unicode is
// emitted as raw UTF-8 — across both the environment scope (namespace slugs
// as top-level objects) and the namespace scope (keys as top-level objects).
//
// The format is deliberately NOT round-trip-safe and has documented
// dotted-key limitations (ADR-0047); the canonical formats remain the
// lossless representation (proven by the sibling canonical_exports suite).
// This suite proves the convenience format's own contract over HTTP through
// the full P2-009 stack on every selected backend leg, exactly like the
// sibling snapshot_reads, snapshot_files, and canonical_exports suites.
func LocaleJSONExportsSuite() Suite {
	return Suite{
		Name: "locale_json_exports",
		Cases: []Case{
			{Name: "environment_locale_export_nested_structure", Requirements: []string{"API-007"}, Run: localeEnvironmentExportNestedStructure},
			{Name: "namespace_locale_export_nested_structure", Requirements: []string{"API-007"}, Run: localeNamespaceExportNestedStructure},
			{Name: "missing_values_omitted_not_null", Requirements: []string{"API-007"}, Run: localeMissingValuesOmitted},
			{Name: "empty_strings_preserved", Requirements: []string{"API-007"}, Run: localeEmptyStringsPreserved},
			{Name: "unicode_raw_utf8_byte_exact", Requirements: []string{"API-007"}, Run: localeUnicodeRawUTF8},
			{Name: "dotted_keys_become_nested_objects", Requirements: []string{"API-007"}, Run: localeDottedKeysNested},
			{Name: "undeclared_locale_rejected", Requirements: []string{"API-007"}, Run: localeUndeclaredLocaleRejected},
			{Name: "revision_headers_and_conditional_requests", Requirements: []string{"API-007"}, Run: localeRevisionHeadersConditional},
			{Name: "gzip_preserves_exact_bytes", Requirements: []string{"API-007"}, Run: localeGzipPreservesExactBytes},
			{Name: "authorization_fail_closed", Requirements: []string{"API-007", "AUTH-009"}, Run: localeAuthorizationFailClosed},
			{Name: "declared_locale_with_no_values_exports_empty_object", Requirements: []string{"API-007"}, Run: localeNoValuesExportsEmptyObject},
		},
	}
}

// ---- path + request helpers ----

func exportLocalePath(app, env, locale string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/locales/" + locale + "/export"
}

func exportNSLocalePath(app, env, ns, locale string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/namespaces/" + ns + "/locales/" + locale + "/export"
}

// localeExportResponse is one decoded per-locale export response.
type localeExportResponse struct {
	body   []byte
	header http.Header
}

// getLocaleExport executes one GET per-locale export request and asserts the
// basic response contract: status 200, Content-Type application/json, and
// the revision-vector headers present.
func getLocaleExport(t *testing.T, handler http.Handler, secret, path string, headers map[string]string) localeExportResponse {
	t.Helper()
	recorder := getExport(t, handler, secret, path, headers)
	if recorder.Code != http.StatusOK {
		t.Fatalf("locale export %s status = %d, want 200 (body %s)", path, recorder.Code, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("locale export %s Content-Type = %q, want application/json", path, ct)
	}
	for _, name := range []string{"Content-Revision", "Structure-Revision", "Export-Structure-Hash", "ETag", "Vary"} {
		if recorder.Header().Get(name) == "" {
			t.Fatalf("locale export %s missing %s header", path, name)
		}
	}
	return localeExportResponse{body: recorder.Body.Bytes(), header: recorder.Header()}
}

// decodeLocaleExport decodes the nested JSON body into a generic map.
func decodeLocaleExport(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("decode locale export body %q: %v", body, err)
	}
	return document
}

// ---- cases ----

// localeEnvironmentExportNestedStructure proves the environment-scope
// per-locale export renders one locale's values as nested JSON with
// namespace slugs as top-level objects. For locale "en" the seeded content
// produces: admin={title:"Title"}, app={hello:{world:"Hello"},
// unicode:"Héllo Wörld 🎉", versioned:"second"}. The all-missing key
// (no values in any locale) is omitted entirely.
func localeEnvironmentExportNestedStructure(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	result := getLocaleExport(t, handler, secret, exportLocalePath("acme", "dev", "en"), nil)
	document := decodeLocaleExport(t, result.body)

	// Top-level objects are the namespace slugs. "admin" has exactly one key.
	admin, ok := document["admin"].(map[string]any)
	if !ok {
		t.Fatalf("document[admin] = %T, want object (body %s)", document["admin"], result.body)
	}
	if len(admin) != 1 || admin["title"] != "Title" {
		t.Fatalf("admin = %v, want {title: \"Title\"}", admin)
	}

	// "app" has the nested hello.world, the unicode value, and versioned.
	app, ok := document["app"].(map[string]any)
	if !ok {
		t.Fatalf("document[app] = %T, want object (body %s)", document["app"], result.body)
	}
	// Dotted key "hello.world" became a nested object.
	hello, ok := app["hello"].(map[string]any)
	if !ok {
		t.Fatalf("app[hello] = %T, want nested object (body %s)", app["hello"], result.body)
	}
	if hello["world"] != "Hello" {
		t.Fatalf("app[hello][world] = %v, want \"Hello\"", hello["world"])
	}
	if app["unicode"] != "Héllo Wörld 🎉" {
		t.Fatalf("app[unicode] = %v, want \"Héllo Wörld 🎉\"", app["unicode"])
	}
	if app["versioned"] != "second" {
		t.Fatalf("app[versioned] = %v, want \"second\" (latest value)", app["versioned"])
	}
	// "all-missing" has no value in en — it must be OMITTED, not null.
	if _, present := app["all-missing"]; present {
		t.Fatalf("app[all-missing] is present but must be omitted (missing value): %s", result.body)
	}

	// Exactly two top-level namespaces (admin, app) — no extra keys.
	if len(document) != 2 {
		t.Fatalf("top-level key count = %d, want 2 (admin, app): %s", len(document), result.body)
	}
}

// localeNamespaceExportNestedStructure proves the namespace-scope per-locale
// export renders one locale's values with keys as top-level objects (no
// namespace wrapper). For namespace "app" / locale "en" the result is
// {hello:{world:"Hello"}, unicode:"...", versioned:"second"}.
func localeNamespaceExportNestedStructure(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	result := getLocaleExport(t, handler, secret, exportNSLocalePath("acme", "dev", "app", "en"), nil)
	document := decodeLocaleExport(t, result.body)

	// Keys are top-level — no namespace wrapper object.
	if _, hasNamespaceWrapper := document["app"]; hasNamespaceWrapper {
		t.Fatalf("namespace-scope export must not wrap keys in a namespace object: %s", result.body)
	}
	hello, ok := document["hello"].(map[string]any)
	if !ok {
		t.Fatalf("document[hello] = %T, want nested object (body %s)", document["hello"], result.body)
	}
	if hello["world"] != "Hello" {
		t.Fatalf("hello[world] = %v, want \"Hello\"", hello["world"])
	}
	if document["unicode"] != "Héllo Wörld 🎉" {
		t.Fatalf("unicode = %v, want \"Héllo Wörld 🎉\"", document["unicode"])
	}
	if document["versioned"] != "second" {
		t.Fatalf("versioned = %v, want \"second\"", document["versioned"])
	}
	// all-missing omitted (no en value).
	if _, present := document["all-missing"]; present {
		t.Fatalf("all-missing present but must be omitted: %s", result.body)
	}
	// Exactly 3 top-level keys (hello, unicode, versioned).
	if len(document) != 3 {
		t.Fatalf("top-level key count = %d, want 3: %s", len(document), result.body)
	}
}

// localeMissingValuesOmitted proves missing values are OMITTED from the
// per-locale export — never rendered as null. For locale "de": admin/title
// is missing (so the entire "admin" namespace object is omitted),
// all-missing is missing (omitted), while hello.world.de="" (present empty)
// IS included.
func localeMissingValuesOmitted(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	result := getLocaleExport(t, handler, secret, exportLocalePath("acme", "dev", "de"), nil)
	body := string(result.body)

	// No null anywhere in the body — missing values are omitted, not null.
	if strings.Contains(body, "null") {
		t.Fatalf("locale export contains null; missing values must be omitted: %s", body)
	}

	document := decodeLocaleExport(t, result.body)

	// admin/title is missing in de → the entire "admin" namespace is omitted.
	if _, present := document["admin"]; present {
		t.Fatalf("admin namespace present but all its values are missing in de: %s", body)
	}

	// app namespace is present (it has values in de).
	app, ok := document["app"].(map[string]any)
	if !ok {
		t.Fatalf("document[app] = %T, want object (body %s)", document["app"], body)
	}
	// all-missing has no de value → omitted.
	if _, present := app["all-missing"]; present {
		t.Fatalf("all-missing present but has no de value: %s", body)
	}
	// hello.world.de = "" (present empty) → included.
	hello, ok := app["hello"].(map[string]any)
	if !ok {
		t.Fatalf("app[hello] = %T, want object (body %s)", app["hello"], body)
	}
	if world, present := hello["world"]; !present || world != "" {
		t.Fatalf("app[hello][world] = %v (present=%t), want present empty string", world, present)
	}
}

// localeEmptyStringsPreserved proves a present empty string renders as ""
// in the per-locale export — byte-distinct from an omitted (missing) value.
// The seeded hello.world.de = "" must appear as a present empty string,
// while all-missing (truly missing) must not appear at all.
func localeEmptyStringsPreserved(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	// Namespace scope for precision: app/de.
	result := getLocaleExport(t, handler, secret, exportNSLocalePath("acme", "dev", "app", "de"), nil)
	body := string(result.body)

	// The empty string appears as "" in the raw bytes.
	if !strings.Contains(body, `"world":""`) {
		t.Fatalf("locale export does not contain the present empty string: %s", body)
	}
	// It is NOT rendered as null.
	if strings.Contains(body, `"world":null`) {
		t.Fatalf("empty string rendered as null: %s", body)
	}

	document := decodeLocaleExport(t, result.body)
	hello, ok := document["hello"].(map[string]any)
	if !ok {
		t.Fatalf("document[hello] = %T, want object (body %s)", document["hello"], body)
	}
	world, present := hello["world"]
	if !present {
		t.Fatalf("hello.world missing from de export; present empty string must be preserved: %s", body)
	}
	if world != "" {
		t.Fatalf("hello.world = %v, want empty string", world)
	}
}

// localeUnicodeRawUTF8 proves Unicode values are emitted as raw UTF-8 (no
// \uXXXX escaping, no normalization) in the per-locale export, byte-exact
// against the seeded values.
func localeUnicodeRawUTF8(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	const (
		unicodeEN = "Héllo Wörld 🎉"
		unicodeDE = "Γειά σου Κόσμε"
	)

	// English locale export.
	enResult := getLocaleExport(t, handler, secret, exportLocalePath("acme", "dev", "en"), nil)
	enBody := string(enResult.body)
	if !strings.Contains(enBody, unicodeEN) {
		t.Fatalf("en export does not contain exact Unicode value %q: %s", unicodeEN, enBody)
	}
	if strings.Contains(enBody, `\u`) {
		t.Fatalf("en export contains \\uXXXX escapes; must emit raw UTF-8: %s", enBody)
	}

	// German locale export.
	deResult := getLocaleExport(t, handler, secret, exportLocalePath("acme", "dev", "de"), nil)
	deBody := string(deResult.body)
	if !strings.Contains(deBody, unicodeDE) {
		t.Fatalf("de export does not contain exact Unicode value %q: %s", unicodeDE, deBody)
	}
	if strings.Contains(deBody, `\u`) {
		t.Fatalf("de export contains \\uXXXX escapes; must emit raw UTF-8: %s", deBody)
	}

	// The decoded values match exactly (no normalization).
	enDoc := decodeLocaleExport(t, enResult.body)
	app := enDoc["app"].(map[string]any)
	if app["unicode"] != unicodeEN {
		t.Fatalf("decoded unicode = %q, want %q", app["unicode"], unicodeEN)
	}
}

// localeDottedKeysNested proves dotted keys become nested objects in the
// per-locale export: key "hello.world" renders as {"hello":{"world":...}},
// not as a flat "hello.world" key. This is the defining structural
// difference from the canonical format (which preserves dotted keys
// verbatim).
func localeDottedKeysNested(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	result := getLocaleExport(t, handler, secret, exportNSLocalePath("acme", "dev", "app", "en"), nil)
	body := string(result.body)

	// The flat dotted key must NOT appear as a single JSON name.
	if strings.Contains(body, `"hello.world"`) {
		t.Fatalf("dotted key appears flat; must be nested: %s", body)
	}
	// The nested structure must appear.
	document := decodeLocaleExport(t, result.body)
	hello, ok := document["hello"].(map[string]any)
	if !ok {
		t.Fatalf("document[hello] = %T, want nested object (body %s)", document["hello"], body)
	}
	if hello["world"] != "Hello" {
		t.Fatalf("hello[world] = %v, want \"Hello\"", hello["world"])
	}
}

// localeUndeclaredLocaleRejected proves a locale that is not declared on the
// application answers 400 validation_failed — the convenience format never
// silently falls back to another locale (DOM-009).
func localeUndeclaredLocaleRejected(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	// "fr" is a valid BCP-47 tag but not declared on the application.
	recorder := getExport(t, handler, secret, exportLocalePath("acme", "dev", "fr"), nil)
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// Namespace-scope variant behaves identically.
	recorder = getExport(t, handler, secret, exportNSLocalePath("acme", "dev", "app", "fr"), nil)
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")

	// A malformed locale tag is also 400 (grant-independent validation).
	recorder = getExport(t, handler, secret, exportLocalePath("acme", "dev", "INVALID_LOCALE"), nil)
	requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
}

// localeRevisionHeadersConditional proves the per-locale export carries the
// same revision-vector headers and conditional-request behavior as the
// canonical exports: Content-Revision, Structure-Revision,
// Export-Structure-Hash, ETag, Vary on every 200; a current If-None-Match
// answers 304 with no payload; a stale validator answers 200 with the new
// body. The revision vector matches the canonical export of the same scope
// (the vector describes the underlying snapshot, not the projection).
func localeRevisionHeadersConditional(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	path := exportLocalePath("acme", "dev", "en")

	// First request: 200 with revision headers and ETag.
	first := getExport(t, handler, secret, path, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first locale export status = %d, want 200", first.Code)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("first locale export missing ETag")
	}
	contentRevision := first.Header().Get("Content-Revision")
	structureRevision := first.Header().Get("Structure-Revision")
	exportHash := first.Header().Get("Export-Structure-Hash")

	// The revision vector matches independent store reads (same scope as
	// the canonical environment export).
	wantContent := fixture.environmentContentRevision(t, application.ID, "dev")
	wantStructure := fixture.structureRevision(t, application.ID)
	if contentRevision != strconv.FormatInt(wantContent, 10) {
		t.Fatalf("Content-Revision = %q, want %d", contentRevision, wantContent)
	}
	if structureRevision != strconv.FormatInt(wantStructure, 10) {
		t.Fatalf("Structure-Revision = %q, want %d", structureRevision, wantStructure)
	}

	// The revision vector matches the canonical export of the same scope.
	canonicalRecorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	if canonicalRecorder.Code != http.StatusOK {
		t.Fatalf("canonical export status = %d, want 200", canonicalRecorder.Code)
	}
	if canonicalRecorder.Header().Get("Content-Revision") != contentRevision {
		t.Fatalf("locale export Content-Revision %q != canonical %q",
			contentRevision, canonicalRecorder.Header().Get("Content-Revision"))
	}
	if canonicalRecorder.Header().Get("Export-Structure-Hash") != exportHash {
		t.Fatalf("locale export Export-Structure-Hash %q != canonical %q",
			exportHash, canonicalRecorder.Header().Get("Export-Structure-Hash"))
	}

	// Conditional request with the current ETag answers 304 with no payload.
	conditional := getExport(t, handler, secret, path, map[string]string{"If-None-Match": etag})
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional locale export status = %d, want 304 (body %s)", conditional.Code, conditional.Body.String())
	}
	if conditional.Body.Len() != 0 {
		t.Fatalf("304 locale export carries a payload: %s", conditional.Body.String())
	}
	if conditional.Header().Get("ETag") != etag {
		t.Fatalf("304 ETag = %q, want %q", conditional.Header().Get("ETag"), etag)
	}

	// A stale validator answers 200 with the new coherent body.
	stale := getExport(t, handler, secret, path, map[string]string{"If-None-Match": `"v1-0000000000000000000000000000000000000000000000000000000000000000"`})
	if stale.Code != http.StatusOK {
		t.Fatalf("stale-validator locale export status = %d, want 200", stale.Code)
	}
	if stale.Body.Len() == 0 {
		t.Fatal("stale-validator locale export returned empty body, want the new coherent body")
	}

	// The locale export ETag differs from the canonical export ETag (format
	// is bound into the ETag algorithm v1 input).
	canonicalETag := canonicalRecorder.Header().Get("ETag")
	if canonicalETag == etag {
		t.Fatalf("locale export ETag %q equals canonical ETag; format must be bound into the validator", etag)
	}
}

// localeGzipPreservesExactBytes proves the gzip-coded per-locale export
// preserves the exact uncompressed bytes: gunzipping yields byte-identical
// content to the identity representation, and the weak ETag corresponds to
// the identity strong ETag.
func localeGzipPreservesExactBytes(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	path := exportLocalePath("acme", "dev", "en")

	identity := getExport(t, handler, secret, path, nil)
	if identity.Code != http.StatusOK {
		t.Fatalf("identity locale export status = %d, want 200", identity.Code)
	}
	identityETag := identity.Header().Get("ETag")

	compressed := getExport(t, handler, secret, path, map[string]string{"Accept-Encoding": "gzip"})
	if compressed.Code != http.StatusOK {
		t.Fatalf("gzip locale export status = %d, want 200", compressed.Code)
	}
	if got := compressed.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}

	// The gzip variant carries the weak ETag (W/"...") form of the same base.
	gzipETag := compressed.Header().Get("ETag")
	if !strings.HasPrefix(gzipETag, "W/") {
		t.Fatalf("gzip ETag = %q, want weak form", gzipETag)
	}
	if strings.TrimPrefix(gzipETag, "W/") != identityETag {
		t.Fatalf("gzip ETag %q does not correspond to identity ETag %q", gzipETag, identityETag)
	}

	// Gunzip yields exactly the identity bytes.
	reader, err := gzip.NewReader(bytes.NewReader(compressed.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	gunzipped, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gunzip body: %v", err)
	}
	if !bytes.Equal(gunzipped, identity.Body.Bytes()) {
		t.Fatalf("gunzipped body differs from identity representation\n got: %s\nwant: %s",
			gunzipped, identity.Body.Bytes())
	}
}

// localeAuthorizationFailClosed proves the per-locale export authorizes
// content.read at the declared scope fail-closed (AUTH-009): a write-only
// caller is denied 403, a namespace-scoped grant satisfies its namespace
// locale export but never the environment-scope locale export (fail closed,
// never silently narrowed), and an environment-scoped grant satisfies both.
func localeAuthorizationFailClosed(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	writer := fixture.addAPIKey(t, application, domain.ScopeContentRead, domain.ScopeContentWrite)
	fixture.seedValue(t, ctx, handler, writer, "acme", "dev", "app", "k", "en", "v")

	// Write-only caller: content.write does not imply content.read (AUTH-003).
	writeOnly := fixture.addAPIKey(t, application, domain.ScopeContentWrite)
	recorder := getExport(t, handler, writeOnly, exportLocalePath("acme", "dev", "en"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = getExport(t, handler, writeOnly, exportNSLocalePath("acme", "dev", "app", "en"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Namespace-scoped grant: its namespace locale export succeeds, the
	// environment-scope locale export is denied fail-closed (never narrowed).
	nsReader := fixture.addAPIKey(t, application, domain.Scope("ns:dev:app:content.read"))
	recorder = getExport(t, handler, nsReader, exportNSLocalePath("acme", "dev", "app", "en"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("namespace-scoped grant namespace locale export: status %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = getExport(t, handler, nsReader, exportLocalePath("acme", "dev", "en"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")
	recorder = getExport(t, handler, nsReader, exportNSLocalePath("acme", "dev", "admin", "en"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Environment-scoped grant: both locale export shapes succeed in its
	// environment, but not another environment.
	envReader := fixture.addAPIKey(t, application, domain.Scope("env:dev:content.read"))
	recorder = getExport(t, handler, envReader, exportLocalePath("acme", "dev", "en"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment-scoped grant environment locale export: status %d, want 200", recorder.Code)
	}
	recorder = getExport(t, handler, envReader, exportNSLocalePath("acme", "dev", "app", "en"), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("environment-scoped grant namespace locale export: status %d, want 200", recorder.Code)
	}
	recorder = getExport(t, handler, envReader, exportLocalePath("acme", "prod", "en"), nil)
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Unauthenticated: 401.
	unauthenticated := doRequest(t, handler, http.MethodGet, exportLocalePath("acme", "dev", "en"), "", nil)
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated locale export = %d, want 401", unauthenticated.Code)
	}
}

// localeNoValuesExportsEmptyObject proves a declared locale with zero
// present values across the entire scope exports an empty object {} (not an
// error, not null). The "prod" environment has no content seeded, so any
// locale export of prod is empty.
func localeNoValuesExportsEmptyObject(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	// The prod environment has no seeded content at all.
	result := getLocaleExport(t, handler, secret, exportLocalePath("acme", "prod", "en"), nil)
	document := decodeLocaleExport(t, result.body)
	if len(document) != 0 {
		t.Fatalf("empty-scope locale export = %v, want empty object", document)
	}
	// The raw body is exactly {}.
	if strings.TrimSpace(string(result.body)) != "{}" {
		t.Fatalf("empty-scope locale export body = %q, want {}", result.body)
	}

	// Namespace scope on the empty environment is also {}.
	nsResult := getLocaleExport(t, handler, secret, exportNSLocalePath("acme", "prod", "app", "en"), nil)
	if strings.TrimSpace(string(nsResult.body)) != "{}" {
		t.Fatalf("empty-scope namespace locale export body = %q, want {}", nsResult.body)
	}
}
