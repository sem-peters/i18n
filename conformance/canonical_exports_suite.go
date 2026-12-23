package conformance

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
)

// CanonicalExportsSuite is the executable mapping for
// `make conformance SUITE=canonical_exports` (implementation plan P3-003, REQ
// API-002, API-007). It proves the canonical bulk export FORMAT is complete
// and lossless: complete environment and namespace canonical exports preserve
// keys (including dotted keys), locales, per-value revisions, missing values
// (null), and empty strings ("") in one atomic snapshot, in both the canonical
// JSON and canonical NDJSON representations, with gzip coding preserving the
// exact uncompressed bytes.
//
// The export endpoints and the canonical codec were implemented in P3-001
// (consistent snapshot reads) and P3-002 (disk-backed materialization); this
// suite is the format-completeness evidence API-007 requires: golden exports
// cover missing, empty, dotted keys, Unicode, revisions, and gzip. The
// per-locale convenience JSON format is P3-004 scope and deliberately not
// served here.
//
// Each case drives the real production export endpoints over HTTP through the
// full P2-009 stack (real identity, API keys, grants, authorization engine,
// idempotency, translations service, and translationapi handler) against the
// real production migrations on every selected backend leg, exactly like the
// sibling snapshot_reads and snapshot_files suites.
func CanonicalExportsSuite() Suite {
	return Suite{
		Name: "canonical_exports",
		Cases: []Case{
			{Name: "environment_export_preserves_all_states", Requirements: []string{"API-002", "API-007"}, Run: canonicalEnvironmentExportPreservesAllStates},
			{Name: "namespace_export_preserves_all_states", Requirements: []string{"API-002", "API-007"}, Run: canonicalNamespaceExportPreservesAllStates},
			{Name: "ndjson_export_preserves_all_states", Requirements: []string{"API-002", "API-007"}, Run: canonicalNDJSONExportPreservesAllStates},
			{Name: "missing_vs_empty_byte_distinct", Requirements: []string{"API-007"}, Run: canonicalMissingVsEmptyByteDistinct},
			{Name: "per_value_revisions_preserved", Requirements: []string{"API-007"}, Run: canonicalPerValueRevisionsPreserved},
			{Name: "unicode_dotted_keys_byte_exact", Requirements: []string{"API-007"}, Run: canonicalUnicodeDottedKeysByteExact},
			{Name: "json_ndjson_semantic_equivalence", Requirements: []string{"API-002", "API-007"}, Run: canonicalJSONNDJSONSemanticEquivalence},
			{Name: "gzip_preserves_exact_bytes", Requirements: []string{"API-002", "API-007"}, Run: canonicalGzipPreservesExactBytes},
			{Name: "canonical_export_golden_files", Requirements: []string{"API-002", "API-007"}, Run: canonicalExportGoldenFiles},
		},
	}
}

// ---- deterministic seed for format-completeness evidence ----

// seedCanonicalFormatContent writes the fixed content set the canonical
// export format cases and golden files pin. It exercises every format
// dimension API-007 names — missing, empty, dotted keys, Unicode, revisions —
// across two namespaces and two locales in one environment:
//
//   - namespace "app":
//   - key "all-missing":  key presence only; en and de both missing (rev "0")
//   - key "hello.world":  dotted key; en="Hello" (v1), de="" (present empty, v1)
//   - key "unicode":      en="Héllo Wörld 🎉" (v1), de="Γειά σου Κόσμε" (v1)
//   - key "versioned":    en written twice (v2), de written once (v1)
//   - namespace "admin":
//   - key "title":        en="Title" (v1), de missing (rev "0")
//
// The write ORDER is deterministic so the per-value revisions and the
// environment/namespace content revisions are reproducible across backends
// for the golden files.
func (f *p2_009Fixture) seedCanonicalFormatContent(t *testing.T, ctx *Context, handler http.Handler, secret, app string) {
	t.Helper()
	// all-missing: key presence with no values at all.
	f.seedKey(t, ctx, handler, secret, app, "dev", "app", "all-missing")
	// hello.world: dotted key, present value + present empty string.
	f.seedKey(t, ctx, handler, secret, app, "dev", "app", "hello.world")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "hello.world", "en", "Hello")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "hello.world", "de", "")
	// unicode: non-ASCII values in both locales (Unicode normalization and
	// multi-byte UTF-8 must survive the export byte-exactly).
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "unicode", "en", "Héllo Wörld 🎉")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "unicode", "de", "Γειά σου Κόσμε")
	// versioned: en updated twice (version 2), de written once (version 1),
	// so one snapshot carries per-value revisions 0, 1, and 2.
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "versioned", "en", "first")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "versioned", "en", "second")
	f.seedValue(t, ctx, handler, secret, app, "dev", "app", "versioned", "de", "einmal")
	// admin/title: present in en, missing in de (cross-namespace missing).
	f.seedValue(t, ctx, handler, secret, app, "dev", "admin", "title", "en", "Title")
}

// canonicalExpectedSnapshot returns the exact canonical.Snapshot the seeded
// content must produce for a complete-environment export of acme/dev, with
// the revision vector filled in from the caller's independent store reads.
// Keys are listed in canonical ASCII sort order within each namespace;
// namespaces are ASCII-sorted (admin < app).
func canonicalExpectedSnapshot(contentRevision, structureRevision, exportStructureHash string) canonical.Snapshot {
	value := func(text string) canonical.Value { return canonical.Value{Text: text, Present: true} }
	missing := canonical.Value{Present: false}
	return canonical.Snapshot{
		Target:         canonical.Target{Application: "acme", Environment: "dev"},
		Namespace:      nil,
		RevisionVector: canonical.RevisionVector{ContentRevision: contentRevision, StructureRevision: structureRevision, ExportStructureHash: exportStructureHash},
		Locales:        []string{"en", "de"},
		Namespaces: []canonical.Namespace{
			{
				Slug: "admin",
				Keys: []canonical.Key{
					{
						Key:       "title",
						Values:    map[string]canonical.Value{"en": value("Title"), "de": missing},
						Revisions: map[string]string{"en": "1", "de": "0"},
					},
				},
			},
			{
				Slug: "app",
				Keys: []canonical.Key{
					{
						Key:       "all-missing",
						Values:    map[string]canonical.Value{"en": missing, "de": missing},
						Revisions: map[string]string{"en": "0", "de": "0"},
					},
					{
						Key:       "hello.world",
						Values:    map[string]canonical.Value{"en": value("Hello"), "de": value("")},
						Revisions: map[string]string{"en": "1", "de": "1"},
					},
					{
						Key:       "unicode",
						Values:    map[string]canonical.Value{"en": value("Héllo Wörld 🎉"), "de": value("Γειά σου Κόσμε")},
						Revisions: map[string]string{"en": "1", "de": "1"},
					},
					{
						Key:       "versioned",
						Values:    map[string]canonical.Value{"en": value("second"), "de": value("einmal")},
						Revisions: map[string]string{"en": "2", "de": "1"},
					},
				},
			},
		},
	}
}

// requireSnapshotMatchesExpected asserts the exported snapshot equals the
// expected one field by field, with descriptive failures, and that the
// revision vector matches independent store reads.
func requireSnapshotMatchesExpected(t *testing.T, got canonical.Snapshot, want canonical.Snapshot) {
	t.Helper()
	if got.Target != want.Target {
		t.Errorf("target = %+v, want %+v", got.Target, want.Target)
	}
	if (got.Namespace == nil) != (want.Namespace == nil) ||
		(got.Namespace != nil && want.Namespace != nil && *got.Namespace != *want.Namespace) {
		t.Errorf("namespace scope = %v, want %v", got.Namespace, want.Namespace)
	}
	if got.RevisionVector != want.RevisionVector {
		t.Errorf("revision vector = %+v, want %+v", got.RevisionVector, want.RevisionVector)
	}
	if strings.Join(got.Locales, ",") != strings.Join(want.Locales, ",") {
		t.Errorf("locales = %v, want %v", got.Locales, want.Locales)
	}
	if len(got.Namespaces) != len(want.Namespaces) {
		t.Fatalf("namespaces count = %d, want %d", len(got.Namespaces), len(want.Namespaces))
	}
	for i, wantNS := range want.Namespaces {
		gotNS := got.Namespaces[i]
		if gotNS.Slug != wantNS.Slug {
			t.Errorf("namespaces[%d].slug = %q, want %q", i, gotNS.Slug, wantNS.Slug)
			continue
		}
		if len(gotNS.Keys) != len(wantNS.Keys) {
			t.Errorf("namespace %q keys count = %d, want %d", wantNS.Slug, len(gotNS.Keys), len(wantNS.Keys))
			continue
		}
		for j, wantKey := range wantNS.Keys {
			gotKey := gotNS.Keys[j]
			if gotKey.Key != wantKey.Key {
				t.Errorf("namespace %q keys[%d].key = %q, want %q", wantNS.Slug, j, gotKey.Key, wantKey.Key)
				continue
			}
			for _, locale := range want.Locales {
				gotValue, gotOK := gotKey.Values[locale]
				wantValue, wantOK := wantKey.Values[locale]
				if !gotOK || !wantOK || gotValue != wantValue {
					t.Errorf("namespace %q key %q values[%q] = %+v (present=%t), want %+v (present=%t)",
						wantNS.Slug, wantKey.Key, locale, gotValue, gotOK, wantValue, wantOK)
				}
				if gotKey.Revisions[locale] != wantKey.Revisions[locale] {
					t.Errorf("namespace %q key %q revisions[%q] = %q, want %q",
						wantNS.Slug, wantKey.Key, locale, gotKey.Revisions[locale], wantKey.Revisions[locale])
				}
			}
		}
	}
}

// ---- cases ----

// canonicalEnvironmentExportPreservesAllStates proves a complete-environment
// canonical JSON export preserves every datum in one snapshot: all keys
// (including the dotted key), all locales, per-value revisions, missing
// values as null, and empty strings as "", across both namespaces. The
// exported snapshot is compared field-by-field against the independently
// constructed expectation, and the revision vector against independent store
// reads.
func canonicalEnvironmentExportPreservesAllStates(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)

	wantContent := fixture.environmentContentRevision(t, application.ID, "dev")
	wantStructure := fixture.structureRevision(t, application.ID)
	want := canonicalExpectedSnapshot(
		strconv.FormatInt(wantContent, 10),
		strconv.FormatInt(wantStructure, 10),
		result.snapshot.RevisionVector.ExportStructureHash,
	)
	requireSnapshotMatchesExpected(t, result.snapshot, want)

	// The environment export declares the complete application sets.
	if result.snapshot.Namespace != nil {
		t.Fatalf("environment export declares namespace %q, want null", *result.snapshot.Namespace)
	}
	if strings.Join(result.declared, ",") != "admin,app" {
		t.Fatalf("declared namespaces = %v, want [admin app]", result.declared)
	}
}

// canonicalNamespaceExportPreservesAllStates proves a namespace-scoped
// canonical JSON export preserves every datum of the selected namespace in
// one snapshot — keys, locales, per-value revisions, missing values, and
// empty strings — while declaring exactly the selected namespace set and the
// per-(environment, namespace) content revision as the relevant revision.
func canonicalNamespaceExportPreservesAllStates(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	recorder := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)
	snapshot := result.snapshot

	// Scope: exactly the "app" namespace, complete locale list.
	if snapshot.Namespace == nil || *snapshot.Namespace != "app" {
		t.Fatalf("namespace export declares namespace %v, want \"app\"", snapshot.Namespace)
	}
	if len(snapshot.Namespaces) != 1 || snapshot.Namespaces[0].Slug != "app" {
		t.Fatalf("namespace export declares namespaces %+v, want exactly [app]", snapshot.Namespaces)
	}
	if strings.Join(snapshot.Locales, ",") != "en,de" {
		t.Fatalf("namespace export locales = %v, want [en de]", snapshot.Locales)
	}

	// The relevant content revision is the namespace content revision.
	wantNSRevision := fixture.namespaceContentRevision(t, ctx, application.ID, "dev", "app")
	if snapshot.RevisionVector.ContentRevision != strconv.FormatInt(wantNSRevision, 10) {
		t.Fatalf("namespace export content revision = %q, want store revision %d",
			snapshot.RevisionVector.ContentRevision, wantNSRevision)
	}

	// Every key of the "app" namespace with all states preserved.
	keys := snapshot.Namespaces[0].Keys
	if len(keys) != 4 {
		t.Fatalf("namespace export keys count = %d, want 4", len(keys))
	}
	wantKeys := []struct {
		key     string
		enValue canonical.Value
		enRev   string
		deValue canonical.Value
		deRev   string
	}{
		{"all-missing", canonical.Value{Present: false}, "0", canonical.Value{Present: false}, "0"},
		{"hello.world", canonical.Value{Text: "Hello", Present: true}, "1", canonical.Value{Text: "", Present: true}, "1"},
		{"unicode", canonical.Value{Text: "Héllo Wörld 🎉", Present: true}, "1", canonical.Value{Text: "Γειά σου Κόσμε", Present: true}, "1"},
		{"versioned", canonical.Value{Text: "second", Present: true}, "2", canonical.Value{Text: "einmal", Present: true}, "1"},
	}
	for i, want := range wantKeys {
		got := keys[i]
		if got.Key != want.key {
			t.Errorf("keys[%d] = %q, want %q", i, got.Key, want.key)
			continue
		}
		if got.Values["en"] != want.enValue || got.Revisions["en"] != want.enRev {
			t.Errorf("key %q en = %+v rev %q, want %+v rev %q", want.key, got.Values["en"], got.Revisions["en"], want.enValue, want.enRev)
		}
		if got.Values["de"] != want.deValue || got.Revisions["de"] != want.deRev {
			t.Errorf("key %q de = %+v rev %q, want %+v rev %q", want.key, got.Values["de"], got.Revisions["de"], want.deValue, want.deRev)
		}
	}
}

// canonicalNDJSONExportPreservesAllStates proves the canonical NDJSON
// representation preserves the same complete data as the JSON representation:
// the header record declares the revision vector, ordered locales, and
// namespace slug list; every key record carries its namespace, key, full
// values map (null for missing, "" for empty), and per-value revisions; and
// the decoded snapshot is semantically identical to the JSON export.
func canonicalNDJSONExportPreservesAllStates(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	result := requireCoherentExport(t, recorder, wireNDJSON)

	wantContent := fixture.environmentContentRevision(t, application.ID, "dev")
	wantStructure := fixture.structureRevision(t, application.ID)
	want := canonicalExpectedSnapshot(
		strconv.FormatInt(wantContent, 10),
		strconv.FormatInt(wantStructure, 10),
		result.snapshot.RevisionVector.ExportStructureHash,
	)
	requireSnapshotMatchesExpected(t, result.snapshot, want)

	// NDJSON framing: 1 header + 5 key records (admin/title + 4 app keys),
	// each terminated by exactly one LF.
	if lines := bytes.Count(result.body, []byte("\n")); lines != 6 {
		t.Fatalf("NDJSON record count = %d, want 6 (header + 5 keys)", lines)
	}
	if !bytes.HasSuffix(result.body, []byte("\n")) || bytes.Contains(result.body, []byte("\n\n")) {
		t.Fatalf("NDJSON framing is not exactly one LF per record")
	}

	// Each key record carries its namespace (the JSON representation omits
	// it because keys are nested inside their namespace object).
	for _, line := range bytes.Split(result.body, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("NDJSON record is not valid JSON: %v", err)
		}
		if record["kind"] == "snapshot-ndjson-key" {
			if _, ok := record["namespace"]; !ok {
				t.Fatalf("NDJSON key record missing namespace field: %s", line)
			}
		}
	}
}

// canonicalMissingVsEmptyByteDistinct proves the canonical export format
// keeps missing values (null) and empty strings ("") byte-distinct in the
// actual response bytes — the DOM-009 distinction the format must preserve
// losslessly. It checks the raw bytes of both the JSON and NDJSON
// representations, not just the decoded model.
func canonicalMissingVsEmptyByteDistinct(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	// JSON representation: hello.world has en="Hello" (present), de="" (empty),
	// while all-missing has both null. The raw bytes must show the difference.
	jsonRecorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	jsonResult := requireCoherentExport(t, jsonRecorder, wireJSON)
	body := string(jsonResult.body)

	// The empty string appears as a JSON string "": hello.world.de="".
	if !strings.Contains(body, `"de":""`) {
		t.Fatalf("JSON export does not contain the empty string \"\" for hello.world.de:\n%s", body)
	}
	// Missing values appear as null: all-missing has "de":null and "en":null.
	if !strings.Contains(body, `"de":null`) {
		t.Fatalf("JSON export does not contain null for missing values:\n%s", body)
	}
	// The two are byte-distinct: "" (2 bytes) vs null (4 bytes).
	if strings.Contains(body, `"de":"null"`) {
		t.Fatalf("JSON export encodes missing as the string \"null\" instead of JSON null:\n%s", body)
	}

	// NDJSON representation: same distinction in the key records.
	ndjsonRecorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	ndjsonResult := requireCoherentExport(t, ndjsonRecorder, wireNDJSON)
	ndjsonBody := string(ndjsonResult.body)
	if !strings.Contains(ndjsonBody, `"de":""`) {
		t.Fatalf("NDJSON export does not contain the empty string for hello.world.de:\n%s", ndjsonBody)
	}
	if !strings.Contains(ndjsonBody, `"de":null`) {
		t.Fatalf("NDJSON export does not contain null for missing values:\n%s", ndjsonBody)
	}

	// Semantic check: the decoded model distinguishes them too.
	for _, namespace := range jsonResult.snapshot.Namespaces {
		for _, key := range namespace.Keys {
			if key.Key == "hello.world" {
				if !key.Values["de"].Present || key.Values["de"].Text != "" {
					t.Fatalf("hello.world.de = %+v, want present empty string", key.Values["de"])
				}
			}
			if key.Key == "all-missing" {
				if key.Values["de"].Present || key.Values["en"].Present {
					t.Fatalf("all-missing values = %+v, want both missing", key.Values)
				}
			}
		}
	}
}

// canonicalPerValueRevisionsPreserved proves every value in the export
// carries its own per-value revision (DOM-011): a value written twice carries
// revision "2", a value written once carries "1", and a missing value carries
// "0" — all within one snapshot.
func canonicalPerValueRevisionsPreserved(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	result := requireCoherentExport(t, recorder, wireJSON)

	revisions := make(map[string]map[string]string) // key -> locale -> revision
	for _, namespace := range result.snapshot.Namespaces {
		for _, key := range namespace.Keys {
			revisions[namespace.Slug+"/"+key.Key] = key.Revisions
		}
	}

	// versioned.en was written twice -> revision "2"; versioned.de once -> "1".
	if got := revisions["app/versioned"]["en"]; got != "2" {
		t.Fatalf("versioned.en revision = %q, want \"2\" (written twice)", got)
	}
	if got := revisions["app/versioned"]["de"]; got != "1" {
		t.Fatalf("versioned.de revision = %q, want \"1\" (written once)", got)
	}
	// hello.world.en and hello.world.de each written once -> "1".
	if got := revisions["app/hello.world"]["en"]; got != "1" {
		t.Fatalf("hello.world.en revision = %q, want \"1\"", got)
	}
	if got := revisions["app/hello.world"]["de"]; got != "1" {
		t.Fatalf("hello.world.de revision = %q, want \"1\" (empty string still has a revision)", got)
	}
	// Missing values carry revision "0".
	if got := revisions["app/all-missing"]["en"]; got != "0" {
		t.Fatalf("all-missing.en revision = %q, want \"0\" (missing)", got)
	}
	if got := revisions["admin/title"]["de"]; got != "0" {
		t.Fatalf("title.de revision = %q, want \"0\" (missing)", got)
	}
	// Present values carry non-zero revisions.
	if got := revisions["admin/title"]["en"]; got != "1" {
		t.Fatalf("title.en revision = %q, want \"1\"", got)
	}
}

// canonicalUnicodeDottedKeysByteExact proves Unicode values and dotted keys
// survive the canonical export byte-exactly: the raw response bytes contain
// the exact UTF-8 sequences written, with no normalization, escaping, or
// truncation, in both the JSON and NDJSON representations.
func canonicalUnicodeDottedKeysByteExact(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	const (
		unicodeEN = "Héllo Wörld 🎉"
		unicodeDE = "Γειά σου Κόσμε"
	)

	for _, format := range []exportFormatWire{wireJSON, wireNDJSON} {
		var headers map[string]string
		if format.name == "canonical-ndjson" {
			headers = map[string]string{"Accept": canonical.NDJSONMediaType}
		}
		recorder := getExport(t, handler, secret, exportEnvPath("acme", "dev"), headers)
		result := requireCoherentExport(t, recorder, format)
		body := string(result.body)

		// The exact UTF-8 bytes of the Unicode values appear in the body.
		if !strings.Contains(body, unicodeEN) {
			t.Errorf("%s export does not contain the exact Unicode en value %q", format.name, unicodeEN)
		}
		if !strings.Contains(body, unicodeDE) {
			t.Errorf("%s export does not contain the exact Unicode de value %q", format.name, unicodeDE)
		}
		// The dotted key appears verbatim (not split into nested objects).
		if !strings.Contains(body, `"key":"hello.world"`) {
			t.Errorf("%s export does not contain the dotted key \"hello.world\" verbatim", format.name)
		}
		// No Unicode escaping: the canonical codec emits raw UTF-8, not \uXXXX.
		if strings.Contains(body, `\u`) {
			t.Errorf("%s export contains \\uXXXX escapes; canonical format must emit raw UTF-8", format.name)
		}

		// The decoded model carries the exact strings.
		for _, namespace := range result.snapshot.Namespaces {
			for _, key := range namespace.Keys {
				if key.Key == "unicode" {
					if key.Values["en"].Text != unicodeEN {
						t.Errorf("%s unicode.en = %q, want %q", format.name, key.Values["en"].Text, unicodeEN)
					}
					if key.Values["de"].Text != unicodeDE {
						t.Errorf("%s unicode.de = %q, want %q", format.name, key.Values["de"].Text, unicodeDE)
					}
				}
			}
		}
	}
}

// canonicalJSONNDJSONSemanticEquivalence proves the two canonical
// representations of the same snapshot are semantically identical: decoding
// either one yields the same canonical.Snapshot (canonical.Equal), so a
// consumer can use either format without data loss. The representation bytes
// and ETags differ (format is bound into the ETag), but the data content is
// equivalent.
func canonicalJSONNDJSONSemanticEquivalence(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	jsonRecorder := getExport(t, handler, secret, path, nil)
	jsonResult := requireCoherentExport(t, jsonRecorder, wireJSON)

	ndjsonRecorder := getExport(t, handler, secret, path,
		map[string]string{"Accept": canonical.NDJSONMediaType})
	ndjsonResult := requireCoherentExport(t, ndjsonRecorder, wireNDJSON)

	// Same snapshot semantics in both representations.
	if !canonical.Equal(jsonResult.snapshot, ndjsonResult.snapshot) {
		t.Fatalf("JSON and NDJSON representations disagree:\njson: %+v\nndjson: %+v",
			jsonResult.snapshot, ndjsonResult.snapshot)
	}
	// Same revision vector.
	if jsonResult.snapshot.RevisionVector != ndjsonResult.snapshot.RevisionVector {
		t.Fatalf("revision vectors differ across formats: %+v vs %+v",
			jsonResult.snapshot.RevisionVector, ndjsonResult.snapshot.RevisionVector)
	}
	// Different representation bytes and ETags (format is bound into the
	// ETag algorithm v1 input).
	if jsonResult.reprHash == ndjsonResult.reprHash {
		t.Fatalf("JSON and NDJSON representation hashes are identical")
	}
	if jsonResult.etag.Strong == ndjsonResult.etag.Strong {
		t.Fatalf("format is not bound into the ETag: both share %q", jsonResult.etag.Strong)
	}

	// Also prove equivalence for the namespace-scoped export.
	nsPath := exportNSPath("acme", "dev", "app")
	nsJSON := getExport(t, handler, secret, nsPath, nil)
	nsJSONResult := requireCoherentExport(t, nsJSON, wireJSON)
	nsNDJSON := getExport(t, handler, secret, nsPath,
		map[string]string{"Accept": canonical.NDJSONMediaType})
	nsNDJSONResult := requireCoherentExport(t, nsNDJSON, wireNDJSON)
	if !canonical.Equal(nsJSONResult.snapshot, nsNDJSONResult.snapshot) {
		t.Fatalf("namespace JSON and NDJSON representations disagree")
	}
}

// canonicalGzipPreservesExactBytes proves the gzip-coded export preserves the
// exact uncompressed canonical bytes: gunzipping the response yields
// byte-identical content to the identity representation, for both the JSON
// and NDJSON formats, and the weak ETag recomputes from those uncompressed
// bytes.
func canonicalGzipPreservesExactBytes(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")
	path := exportEnvPath("acme", "dev")

	for _, format := range []exportFormatWire{wireJSON, wireNDJSON} {
		var acceptHeaders map[string]string
		if format.name == "canonical-ndjson" {
			acceptHeaders = map[string]string{"Accept": canonical.NDJSONMediaType}
		}

		identity := getExport(t, handler, secret, path, acceptHeaders)
		identityResult := requireCoherentExport(t, identity, format)

		gzipHeaders := mergeHeaders(acceptHeaders, map[string]string{"Accept-Encoding": "gzip"})
		compressed := getExport(t, handler, secret, path, gzipHeaders)
		if compressed.Code != http.StatusOK {
			t.Fatalf("%s gzip export status = %d, want 200", format.name, compressed.Code)
		}
		if got := compressed.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("%s Content-Encoding = %q, want gzip", format.name, got)
		}
		// The gzip variant carries the weak ETag corresponding to the
		// identity strong ETag (same base tag).
		if got := compressed.Header().Get("ETag"); got != identityResult.etag.Weak {
			t.Fatalf("%s gzip ETag = %q, want weak %q", format.name, got, identityResult.etag.Weak)
		}

		// Gunzip yields exactly the identity bytes.
		reader, err := gzip.NewReader(bytes.NewReader(compressed.Body.Bytes()))
		if err != nil {
			t.Fatalf("%s gzip reader: %v", format.name, err)
		}
		gunzipped, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("%s gunzip body: %v", format.name, err)
		}
		if !bytes.Equal(gunzipped, identityResult.body) {
			t.Fatalf("%s gunzipped body differs from the identity representation", format.name)
		}

		// The gunzipped bytes still parse as a valid canonical snapshot
		// preserving all data.
		var parsed canonical.Snapshot
		if format.name == "canonical-json" {
			parsedSnapshot, err := canonical.ParseSnapshot(gunzipped)
			if err != nil {
				t.Fatalf("%s gunzipped body fails canonical validation: %v", format.name, err)
			}
			parsed = parsedSnapshot
		} else {
			parsedSnapshot, _, err := canonical.ParseSnapshotNDJSON(gunzipped)
			if err != nil {
				t.Fatalf("%s gunzipped body fails canonical NDJSON validation: %v", format.name, err)
			}
			parsed = parsedSnapshot
		}
		if !canonical.Equal(parsed, identityResult.snapshot) {
			t.Fatalf("%s gunzipped snapshot differs from identity snapshot", format.name)
		}
	}
}

// canonicalExportGoldenFiles proves the deterministic seeded scenario
// produces byte-identical canonical export bodies on both backends, pinned in
// docs/contract/fixtures/canonical-exports/. The golden files cover the
// complete environment export (JSON + NDJSON) and the namespace export
// (JSON), exercising missing values, empty strings, dotted keys, Unicode
// values, and per-value revisions in one snapshot.
func canonicalExportGoldenFiles(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret, handler := fixture.setupExportApp(t, ctx, "acme")
	fixture.seedCanonicalFormatContent(t, ctx, handler, secret, "acme")

	envJSON := getExport(t, handler, secret, exportEnvPath("acme", "dev"), nil)
	envJSONResult := requireCoherentExport(t, envJSON, wireJSON)
	envNDJSON := getExport(t, handler, secret, exportEnvPath("acme", "dev"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	envNDJSONResult := requireCoherentExport(t, envNDJSON, wireNDJSON)
	nsJSON := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"), nil)
	nsJSONResult := requireCoherentExport(t, nsJSON, wireJSON)
	nsNDJSON := getExport(t, handler, secret, exportNSPath("acme", "dev", "app"),
		map[string]string{"Accept": canonical.NDJSONMediaType})
	nsNDJSONResult := requireCoherentExport(t, nsNDJSON, wireNDJSON)

	for name, got := range map[string][]byte{
		"environment-export-canonical-v1.json":   envJSONResult.body,
		"environment-export-canonical-v1.ndjson": envNDJSONResult.body,
		"namespace-export-canonical-v1.json":     nsJSONResult.body,
		"namespace-export-canonical-v1.ndjson":   nsNDJSONResult.body,
	} {
		want := loadCanonicalExportFixture(t, name)
		if !bytes.Equal(got, want) {
			t.Errorf("golden fixture %s mismatch\n got: %s\nwant: %s", name, got, want)
		}
	}

	// The revision golden pins the revision vector and both validator forms
	// for each representation; the test recomputes them independently from
	// the actual bytes and compares against the golden values.
	golden := loadCanonicalExportRevisionGolden(t)
	assertGoldenRevision(t, golden, "environmentJson", envJSONResult)
	assertGoldenRevision(t, golden, "environmentNdjson", envNDJSONResult)
	assertGoldenRevision(t, golden, "namespaceJson", nsJSONResult)
	assertGoldenRevision(t, golden, "namespaceNdjson", nsNDJSONResult)
}

// ---- golden fixture loading ----

// loadCanonicalExportFixture reads one golden canonical export body from
// docs/contract/fixtures/canonical-exports/.
func loadCanonicalExportFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(snapshotFixtureRoot(t), "docs", "contract", "fixtures", "canonical-exports", name))
	if err != nil {
		t.Fatalf("read golden canonical export fixture %s: %v", name, err)
	}
	return raw
}

// loadCanonicalExportRevisionGolden reads
// docs/contract/fixtures/canonical-exports/revision-vector-etag-v1.json.
func loadCanonicalExportRevisionGolden(t *testing.T) revisionGolden {
	t.Helper()
	raw := loadCanonicalExportFixture(t, "revision-vector-etag-v1.json")
	var golden revisionGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse canonical export revision golden: %v", err)
	}
	if golden.SchemaVersion != 1 || golden.Kind != "snapshot-revision-vector-etag" {
		t.Fatalf("canonical export revision golden schemaVersion/kind = %d/%q", golden.SchemaVersion, golden.Kind)
	}
	return golden
}
