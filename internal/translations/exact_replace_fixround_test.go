package translations

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// These tests pin the P4-007 FIX-ROUND rulings at the service/parser level:
// B-1 (the exact locale-SET validation — the data-loss blocker), M-1(b/c)
// (the single-pass wire-hash binding and the memory instrumentation), M-2(d)
// (the near-linear crafted-payload proof), and M-4 (the apply statement-count
// pin). The flow-level pins live in the conformance exact_replace suite.

// fixRoundKeySpec is one key of a desired payload under construction in these
// tests: the namespace, the key, and its values (locale → *string; nil =
// explicit null). Unlike the conformance helper, vals may deliberately
// deviate from the payload locale set (the B-1 negative cases).
type fixRoundKeySpec struct {
	ns   string
	key  string
	vals map[string]*string
}

// fixRoundStr returns a *string helper for value maps.
func fixRoundStr(s string) *string { return &s }

// fixRoundSortedKeys orders keys by (namespace, key) — the canonical record
// order both representations enforce.
func fixRoundSortedKeys(keys []fixRoundKeySpec) []fixRoundKeySpec {
	sorted := make([]fixRoundKeySpec, len(keys))
	copy(sorted, keys)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && (sorted[j].ns < sorted[j-1].ns || sorted[j].ns == sorted[j-1].ns && sorted[j].key < sorted[j-1].key); j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	return sorted
}

// fixRoundNamespaceSlugs returns the sorted distinct namespace slugs of the
// key set.
func fixRoundNamespaceSlugs(keys []fixRoundKeySpec) []string {
	seen := map[string]bool{}
	var slugs []string
	for _, key := range keys {
		if !seen[key.ns] {
			seen[key.ns] = true
			slugs = append(slugs, key.ns)
		}
	}
	for i := 1; i < len(slugs); i++ {
		for j := i; j > 0 && slugs[j] < slugs[j-1]; j-- {
			slugs[j], slugs[j-1] = slugs[j-1], slugs[j]
		}
	}
	return slugs
}

// fixRoundValuesObject renders one key's values map exactly as supplied
// (including deliberate set deviations for the negative cases).
func fixRoundValuesObject(vals map[string]*string) canonical.Object {
	values := canonical.Object{}
	for locale, cell := range vals {
		if cell == nil {
			values[locale] = nil
		} else {
			values[locale] = *cell
		}
	}
	return values
}

// buildFixRoundDesiredJSONWithBasis renders a canonical desired-state JSON
// payload with the given payload locale list, keys, and declared basis
// revisions (namespaces and keys sorted).
func buildFixRoundDesiredJSONWithBasis(t *testing.T, locales []string, keys []fixRoundKeySpec, contentRevision, structureRevision string) []byte {
	t.Helper()
	byNamespace := map[string][]fixRoundKeySpec{}
	for _, key := range keys {
		byNamespace[key.ns] = append(byNamespace[key.ns], key)
	}
	namespaceObjects := make([]any, 0, len(byNamespace))
	for _, ns := range fixRoundNamespaceSlugs(keys) {
		nsKeys := fixRoundSortedKeys(byNamespace[ns])
		keyObjects := make([]any, 0, len(nsKeys))
		for _, key := range nsKeys {
			keyObjects = append(keyObjects, canonical.Object{"key": key.key, "values": fixRoundValuesObject(key.vals)})
		}
		namespaceObjects = append(namespaceObjects, canonical.Object{"slug": ns, "keys": keyObjects})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": "acme", "environment": "prod"},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   locales,
		"namespaces":                namespaceObjects,
	})
	if err != nil {
		t.Fatalf("marshal desired payload: %v", err)
	}
	return raw
}

// buildFixRoundDesiredJSON renders a canonical desired-state JSON payload
// declaring the basis revisions "1"/"1" (parser-level tests that never reach
// a revision check).
func buildFixRoundDesiredJSON(t *testing.T, locales []string, keys []fixRoundKeySpec) []byte {
	t.Helper()
	return buildFixRoundDesiredJSONWithBasis(t, locales, keys, "1", "1")
}

// buildFixRoundDesiredNDJSON renders the same logical desired state in the
// canonical NDJSON representation: one header record (with the namespace slug
// list) then one key record per key, strictly sorted by (namespace, key).
func buildFixRoundDesiredNDJSON(t *testing.T, locales []string, keys []fixRoundKeySpec) []byte {
	t.Helper()
	header, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state-ndjson-header",
		"target":                    canonical.Object{"application": "acme", "environment": "prod"},
		"expectedContentRevision":   "1",
		"expectedStructureRevision": "1",
		"locales":                   locales,
		"namespaces":                fixRoundNamespaceSlugs(keys),
	})
	if err != nil {
		t.Fatalf("marshal NDJSON header: %v", err)
	}
	lines := []string{string(header)}
	for _, key := range fixRoundSortedKeys(keys) {
		record, err := canonical.Marshal(canonical.Object{
			"schemaVersion": 1,
			"kind":          "desired-state-ndjson-key",
			"namespace":     key.ns,
			"key":           key.key,
			"values":        fixRoundValuesObject(key.vals),
		})
		if err != nil {
			t.Fatalf("marshal NDJSON key record: %v", err)
		}
		lines = append(lines, string(record))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// requireFixRoundServiceError asserts one classified service rejection with
// the expected status and code and returns the *Error for detail assertions.
func requireFixRoundServiceError(t *testing.T, err error, status int, code, what string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: succeeded, want %d %s", what, status, code)
	}
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("%s: error %v is not a *translations.Error", what, err)
	}
	if svcErr.Status != status || svcErr.Code != code {
		t.Fatalf("%s: error = %d %q, want %d %q (cause %v)", what, svcErr.Status, svcErr.Code, status, code, svcErr.Err)
	}
	return svcErr
}

// TestExactReplaceLocaleSetExactMatch pins the fix-round BLOCKER B-1: every
// included key's values map must contain EXACTLY the payload locale set —
// compared as a SET, unconditionally (never gated on cardinality). The
// equal-cardinality/different-set map (payload locales [de,en]; values
// {en,fr}) previously passed validation and made apply DELETE existing target
// values; it must now be rejected 400 before any state read, on BOTH
// representations.
func TestExactReplaceLocaleSetExactMatch(t *testing.T) {
	ctx := context.Background()
	locales := []string{"de", "en"} // canonical sorted order

	representations := []struct {
		name      string
		mediaType string
		build     func(t *testing.T, locales []string, keys []fixRoundKeySpec) []byte
	}{
		{"JSON", idempotency.MediaTypeCanonicalJSON, buildFixRoundDesiredJSON},
		{"NDJSON", idempotency.MediaTypeCanonicalNDJSON, buildFixRoundDesiredNDJSON},
	}

	for _, rep := range representations {
		t.Run(rep.name, func(t *testing.T) {
			parse := func(keys []fixRoundKeySpec) (*Error, DesiredStatePayload) {
				t.Helper()
				raw := rep.build(t, locales, keys)
				parsed, err := ParseDesiredStatePayload(ctx, rep.mediaType, raw, "")
				if err == nil {
					return nil, parsed
				}
				var svcErr *Error
				if !errors.As(err, &svcErr) {
					t.Fatalf("parse error %v is not a *Error", err)
				}
				return svcErr, DesiredStatePayload{}
			}

			// (a) EXACT set → accepted (the control; null, empty string, and
			// string cells are all valid per DFF-007).
			svcErr, parsed := parse([]fixRoundKeySpec{
				{ns: "app", key: "k", vals: map[string]*string{"de": fixRoundStr(""), "en": nil}},
			})
			if svcErr != nil {
				t.Fatalf("exact-set payload rejected: %v", svcErr)
			}
			if len(parsed.Desired.Namespaces) != 1 || len(parsed.Desired.Namespaces[0].Keys) != 1 {
				t.Fatalf("exact-set parse staged %+v, want one namespace with one key", parsed.Desired.Namespaces)
			}

			// (b) MISSING locale (cardinality differs): values {en} against
			// locales [de,en] → 400 desired_state_incomplete with a
			// structured detail naming the client's own payload position.
			svcErr, _ = parse([]fixRoundKeySpec{
				{ns: "app", key: "k", vals: map[string]*string{"en": fixRoundStr("x")}},
			})
			if svcErr == nil {
				t.Fatal("missing-locale payload accepted, want 400 desired_state_incomplete")
			}
			if svcErr.Status != 400 || svcErr.Code != CodeDesiredStateIncomplete {
				t.Errorf("missing-locale = %d %q, want 400 %s", svcErr.Status, svcErr.Code, CodeDesiredStateIncomplete)
			}
			if len(svcErr.Details) != 1 || svcErr.Details[0].Reason != "omits_locale" || !strings.Contains(svcErr.Details[0].Message, "de") {
				t.Errorf("missing-locale details = %+v, want one detail {reason omits_locale, message naming de}", svcErr.Details)
			}

			// (c) UNKNOWN locale (cardinality differs): values {de,en,fr}
			// against locales [de,en] → 400 validation_failed (the registered
			// semantic-validation code; ruling B-1 leaves the code choice to
			// the implementer — logged in the decisions record).
			svcErr, _ = parse([]fixRoundKeySpec{
				{ns: "app", key: "k", vals: map[string]*string{"de": nil, "en": nil, "fr": fixRoundStr("x")}},
			})
			if svcErr == nil {
				t.Fatal("unknown-locale payload accepted, want 400 validation_failed")
			}
			if svcErr.Status != 400 || svcErr.Code != CodeValidationFailed {
				t.Errorf("unknown-locale = %d %q, want 400 %s", svcErr.Status, svcErr.Code, CodeValidationFailed)
			}

			// (d) THE DATA-LOSS PIN — equal cardinality, DIFFERENT set:
			// values {en,fr} against locales [de,en]. The old cardinality
			// gate let this through and desiredSideRows silently treated the
			// omitted locale as null and dropped the unknown one, so apply
			// DELETED existing target values. Now: 400, the unknown locale
			// detected first (deterministic), before any state read.
			svcErr, _ = parse([]fixRoundKeySpec{
				{ns: "app", key: "k", vals: map[string]*string{"en": fixRoundStr("x"), "fr": fixRoundStr("y")}},
			})
			if svcErr == nil {
				t.Fatal("equal-cardinality/different-set payload accepted — the B-1 data-loss path is still open")
			}
			if svcErr.Status != 400 || svcErr.Code != CodeValidationFailed {
				t.Errorf("equal-cardinality/different-set = %d %q, want 400 %s (unknown locale fr)", svcErr.Status, svcErr.Code, CodeValidationFailed)
			}
			if len(svcErr.Details) != 1 || svcErr.Details[0].Reason != "unknown_locale" || !strings.Contains(svcErr.Details[0].Message, "fr") {
				t.Errorf("equal-cardinality details = %+v, want one detail {reason unknown_locale, message naming fr}", svcErr.Details)
			}

			// (e) A second key smuggling the swapped set behind a valid first
			// key — the rejection must name the offending key's field
			// position inside the client's own payload.
			svcErr, _ = parse([]fixRoundKeySpec{
				{ns: "app", key: "a", vals: map[string]*string{"de": nil, "en": nil}},
				{ns: "app", key: "b", vals: map[string]*string{"en": nil, "fr": nil}},
			})
			if svcErr == nil {
				t.Fatal("smuggled second-key different-set payload accepted")
			}
			if len(svcErr.Details) != 1 || !strings.Contains(svcErr.Details[0].Field, "b") {
				t.Errorf("smuggled-set details = %+v, want the field naming key b", svcErr.Details)
			}
		})
	}
}

// TestDesiredSideRowsFailClosed pins the B-1 defense-in-depth backstop: plan
// construction NEVER silently drops or nulls an unexpected locale, even for a
// hand-built DesiredState that bypassed the strict parser (service-direct
// callers). Any unexpected locale or any omitted payload locale fails closed.
func TestDesiredSideRowsFailClosed(t *testing.T) {
	base := func(values map[string]canonical.Value) *DesiredState {
		return &DesiredState{
			Target:                    canonical.Target{Application: "acme", Environment: "prod"},
			ExpectedContentRevision:   "1",
			ExpectedStructureRevision: "1",
			Locales:                   []string{"de", "en"},
			Namespaces: []DesiredStateNamespace{{
				Slug: "app",
				Keys: []DesiredStateKey{{Namespace: "app", Key: "k", Values: values}},
			}},
		}
	}

	// (a) The exact set stages cleanly (control).
	if _, _, err := desiredSideRows(base(map[string]canonical.Value{
		"de": {Present: false},
		"en": {Present: true, Text: "x"},
	}), "prod"); err != nil {
		t.Fatalf("exact-set desiredSideRows: %v", err)
	}

	// (b) An unexpected locale in the values map fails closed (the smuggled
	// different-set map that once silently dropped data).
	_, _, err := desiredSideRows(base(map[string]canonical.Value{
		"en": {Present: true, Text: "x"},
		"fr": {Present: true, Text: "y"},
	}), "prod")
	requireFixRoundServiceError(t, err, 400, CodeValidationFailed, "desiredSideRows unexpected locale")

	// (c) An omitted payload locale fails closed (never silently nulled).
	_, _, err = desiredSideRows(base(map[string]canonical.Value{
		"en": {Present: true, Text: "x"},
	}), "prod")
	requireFixRoundServiceError(t, err, 400, CodeDesiredStateIncomplete, "desiredSideRows omitted locale")
}

// TestExactReplaceWireHashBinding pins the fix-round M-1(b) single-pass hash
// binding: the HTTP layer hashes the exact wire bytes once (io.TeeReader
// during the read) and hands the digest to the parser; the parser uses it
// as-is for JSON and cross-checks it against the NDJSON representation hash
// computed in the same single parse pass — a mismatch is a 500 internal
// error (two passes over the same bytes can never legitimately disagree).
func TestExactReplaceWireHashBinding(t *testing.T) {
	ctx := context.Background()
	locales := []string{"de", "en"}
	keys := []fixRoundKeySpec{
		{ns: "app", key: "k", vals: map[string]*string{"de": nil, "en": fixRoundStr("x")}},
	}

	// (a) JSON: a non-empty wire hash is used as the desiredPayloadHash
	// as-is (the handler computed it over the exact bytes read).
	rawJSON := buildFixRoundDesiredJSON(t, locales, keys)
	wireHash := canonical.SHA256(rawJSON)
	parsed, err := ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalJSON, rawJSON, wireHash)
	if err != nil {
		t.Fatalf("JSON parse with wire hash: %v", err)
	}
	if parsed.DesiredPayloadHash != wireHash {
		t.Errorf("JSON desiredPayloadHash = %q, want the wire hash %q", parsed.DesiredPayloadHash, wireHash)
	}

	// (b) NDJSON: the wire hash must equal the representation hash computed
	// in the single parse pass (sha256 over the exact wire bytes incl. LFs).
	rawNDJSON := buildFixRoundDesiredNDJSON(t, locales, keys)
	ndjsonWireHash := canonical.SHA256(rawNDJSON)
	parsed, err = ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalNDJSON, rawNDJSON, ndjsonWireHash)
	if err != nil {
		t.Fatalf("NDJSON parse with matching wire hash: %v", err)
	}
	if parsed.DesiredPayloadHash != ndjsonWireHash {
		t.Errorf("NDJSON desiredPayloadHash = %q, want %q", parsed.DesiredPayloadHash, ndjsonWireHash)
	}

	// (c) NDJSON with a MISMATCHED wire hash → 500 internal_error (fail
	// closed: the read-time and parse-time hashes of the same bytes can
	// never legitimately disagree).
	_, err = ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalNDJSON, rawNDJSON, canonical.SHA256(rawJSON))
	requireFixRoundServiceError(t, err, 500, CodeInternalError, "NDJSON wire-hash mismatch")
}

// fixRoundLocales generates n distinct valid canonical locales in sorted
// order (three-letter primary subtags: aaa..zzz, skipping the reserved und).
func fixRoundLocales(n int) []string {
	locales := make([]string, 0, n)
	for i := 0; len(locales) < n; i++ {
		locale := string([]byte{byte('a' + i/676), byte('a' + (i/26)%26), byte('a' + i%26)})
		if locale == "und" {
			continue
		}
		locales = append(locales, locale)
	}
	return locales
}

// TestExactReplaceParseNearLinear pins the fix-round M-2(d) shipped-parse
// behavior on a many-locales-many-keys payload: the parse of an 840,000-cell
// crafted payload (12,000 locales × 70 keys, every key carrying EXACTLY the
// payload locale set) completes within a defined, logged wall-clock ceiling
// (20 s; measured ~3.7 s under -race on the reference machine, logged below).
//
// WHAT THIS LEG DOES AND DOES NOT PROVE (round-2 correction, D-44 — the
// earlier comment overclaimed, lesson 12): every key of this matrix has
// len(values) == len(locales), so the LITERAL pre-fix checkDesiredStateKeyValues
// (512c857) — whose entire O(L×V) nested loop sat behind the cardinality gate
// `if len(values) != len(locales)` — executes that loop ZERO times here and
// parses this payload in about the same time as the shipped code. This leg
// therefore does NOT discriminate shipped-vs-literal-pre-fix; it proves the
// shipped parse is near-linear overall and catches an UNGATED quadratic
// re-introduction (temporarily restoring the nested loop WITHOUT the gate
// measured ~55 s here — 70 × 12,000 × 12,000 ≈ 10^10 comparisons — and fails
// the ceiling). The literal gated pre-fix loop is exercised by the
// mismatched-cardinality legs below (TestExactReplaceParseMismatched-
// CardinalityRejects, TestExactReplaceCheckKeyValuesUnknownFirstMismatched,
// TestExactReplaceCheckKeyValuesMismatchedNearLinear), and the pre-fix
// function's acceptance defect is independently caught by the B-1 parse pins
// (TestExactReplaceLocaleSetExactMatch: the equal-cardinality/different-set
// map the pre-fix gate accepted and apply then silently deleted).
func TestExactReplaceParseNearLinear(t *testing.T) {
	const (
		localeCount = 12000
		keyCount    = 70
		// ceilingSeconds is the defined near-linear bound (ruling M-2d:
		// define the bound, log it). Linear parse: 3.7s measured under
		// -race; the quadratic pre-fix scan: 55s measured. 20s is the
		// asserted ceiling.
		ceilingSeconds = 20
	)
	locales := fixRoundLocales(localeCount)
	keys := make([]fixRoundKeySpec, 0, keyCount)
	for i := 0; i < keyCount; i++ {
		vals := make(map[string]*string, localeCount)
		for _, locale := range locales {
			vals[locale] = nil
		}
		keys = append(keys, fixRoundKeySpec{ns: "app", key: fmt.Sprintf("k%04d", i), vals: vals})
	}
	raw := buildFixRoundDesiredJSON(t, locales, keys)
	if int64(len(raw)) > MaxExactReplaceBodyBytes {
		t.Fatalf("crafted payload %d bytes exceeds the ceiling — shrink the matrix", len(raw))
	}

	start := time.Now()
	parsed, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("crafted many-locales-many-keys payload rejected: %v", err)
	}
	if len(parsed.Desired.Namespaces) != 1 || len(parsed.Desired.Namespaces[0].Keys) != keyCount {
		t.Fatalf("staged %d namespaces / %d keys, want 1 / %d", len(parsed.Desired.Namespaces), len(parsed.Desired.Namespaces[0].Keys), keyCount)
	}
	t.Logf("near-linear evidence: %d locales × %d keys = %d cells, %d payload bytes, parsed in %s (ceiling %ds)",
		localeCount, keyCount, localeCount*keyCount, len(raw), elapsed, ceilingSeconds)
	if elapsed > ceilingSeconds*time.Second {
		t.Errorf("parse took %s, over the %ds near-linear ceiling — the per-key locale validation regressed toward O(L×V)", elapsed, ceilingSeconds)
	}
}

// TestExactReplaceParseMismatchedCardinalityRejects is the round-2 D-44
// mismatched-cardinality leg at PAYLOAD level: one key carries all 12,000
// declared locales PLUS one extra valid-shape locale ("qx" — a 2-letter base,
// guaranteed outside the 3-letter generated set), so len(values) !=
// len(locales) and the pre-fix cardinality gate is TRUE — the path the
// equal-cardinality near-linear matrix never exercises. The shipped parser
// must reject 400 validation_failed with Details {reason unknown_locale}
// naming the extra locale within the defined ceiling (the same 20 s bound as
// the near-linear leg; the shipped unknown-first scan is O(V) map lookups and
// measures in the low milliseconds, logged below). What this leg proves: the
// gate-true path rejects correctly with details at payload level. What it
// does not prove alone: the literal pre-fix gated loop also rejects this
// payload with the same code (its nested loop rejects at the first unknown
// value in map order), so the code assertion is not the discriminator — the
// deterministic discriminator is the both-wrong leg below, and the
// performance discriminator is the large-L unit leg below that.
func TestExactReplaceParseMismatchedCardinalityRejects(t *testing.T) {
	const (
		localeCount    = 12000
		ceilingSeconds = 20 // defined bound (ruling M-2d: define the bound, log it)
	)
	locales := fixRoundLocales(localeCount)
	vals := make(map[string]*string, localeCount+1)
	for _, locale := range locales {
		vals[locale] = nil
	}
	vals["qx"] = nil // the extra unknown locale (2-letter base, outside the 3-letter set)
	keys := []fixRoundKeySpec{{ns: "app", key: "k0000", vals: vals}}
	raw := buildFixRoundDesiredJSON(t, locales, keys)

	start := time.Now()
	_, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("mismatched-cardinality payload (all locales + 1 extra) accepted, want a 400 rejection")
	}
	var svcErr *Error
	if !errors.As(err, &svcErr) || svcErr.Code != CodeValidationFailed {
		t.Fatalf("mismatched-cardinality rejection = %v, want 400 %s", err, CodeValidationFailed)
	}
	if len(svcErr.Details) != 1 || svcErr.Details[0].Reason != "unknown_locale" {
		t.Fatalf("mismatched-cardinality details = %+v, want one {reason unknown_locale}", svcErr.Details)
	}
	if !strings.Contains(svcErr.Details[0].Message, "qx") {
		t.Errorf("mismatched-cardinality detail message = %q, want it to name the extra locale qx", svcErr.Details[0].Message)
	}
	t.Logf("mismatched-cardinality evidence: %d locales + 1 extra, %d payload bytes, rejected in %s (ceiling %ds)",
		localeCount, len(raw), elapsed, ceilingSeconds)
	if elapsed > ceilingSeconds*time.Second {
		t.Errorf("mismatched-cardinality rejection took %s, over the %ds ceiling", elapsed, ceilingSeconds)
	}
}

// TestExactReplaceCheckKeyValuesUnknownFirstMismatched is the round-2 D-44
// DETERMINISTIC discriminator between the shipped validation and the literal
// pre-fix gated loop, on a BOTH-WRONG mismatched-cardinality map: the values
// map omits declared locales AND carries an unknown locale. The shipped
// unknown-first ordering (D-23: unknown-locale is checked first so a
// both-wrong map deterministically reports the unknown locale) answers 400
// validation_failed with Details {reason unknown_locale} naming the extra;
// the literal pre-fix loop checks the missing locales FIRST and answers 400
// desired_state_incomplete naming a missing locale. The codes differ, so
// temporarily restoring the pre-fix gated loop makes this test FAIL
// deterministically (mutation-verified, no timing involved).
func TestExactReplaceCheckKeyValuesUnknownFirstMismatched(t *testing.T) {
	localeSet := map[string]struct{}{"en": {}, "de": {}, "fr": {}}
	values := map[string]canonical.Value{
		"en": {},                         // present
		"qx": {Present: true, Text: "x"}, // unknown extra; de and fr are missing
	}
	err := checkDesiredStateKeyValues("app", "k", values, localeSet)
	if err == nil {
		t.Fatal("both-wrong mismatched map accepted, want a 400 rejection")
	}
	var svcErr *Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("rejection is not a service *Error: %T %v", err, err)
	}
	if svcErr.Code != CodeValidationFailed {
		t.Errorf("both-wrong mismatched code = %q, want %s (unknown-first, D-23); the literal pre-fix gated loop answers %s here — mutation-verified",
			svcErr.Code, CodeValidationFailed, CodeDesiredStateIncomplete)
	}
	if len(svcErr.Details) != 1 || svcErr.Details[0].Reason != "unknown_locale" {
		t.Errorf("both-wrong mismatched details = %+v, want one {reason unknown_locale}", svcErr.Details)
	} else if !strings.Contains(svcErr.Details[0].Message, "qx") {
		t.Errorf("both-wrong detail message = %q, want it to name the unknown locale qx", svcErr.Details[0].Message)
	}
}

// TestExactReplaceCheckKeyValuesMismatchedNearLinear is the round-2 D-44
// PERFORMANCE discriminator on the gate-true path, at unit level so the
// matrix size is not payload-bound: L locales with each value map carrying
// all L locales plus one extra (cardinality mismatched → the pre-fix gate is
// TRUE). The shipped validation is O(V+L) hash lookups and rejects at the
// first unknown locale in map order — measured in the low milliseconds,
// logged below — within the defined bound. The literal pre-fix gated loop
// (temporarily restored for the mutation check, adapted to the set signature
// with the locale slice rebuilt from the set) burns O(position × L)
// comparisons before rejecting at the first unknown value in map order —
// expected ~L²/4 comparisons, orders of magnitude over the bound — so the
// mutation run fails this leg's ceiling (mutation-verified; the measured
// pre-fix elapsed is recorded in the decisions log D-44). The bound is
// defined and logged here per ruling M-2(d).
func TestExactReplaceCheckKeyValuesMismatchedNearLinear(t *testing.T) {
	const (
		localeCount    = 200000
		ceilingSeconds = 2 // defined bound; shipped measures in the low tens of ms (logged)
	)
	localeSet := make(map[string]struct{}, localeCount)
	values := make(map[string]canonical.Value, localeCount+1)
	for i := 0; i < localeCount; i++ {
		locale := fmt.Sprintf("l%06d", i)
		localeSet[locale] = struct{}{}
		values[locale] = canonical.Value{}
	}
	values["zz-extra"] = canonical.Value{} // the one unknown extra (gate TRUE)

	start := time.Now()
	err := checkDesiredStateKeyValues("app", "k", values, localeSet)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("large-L mismatched map accepted, want a 400 rejection")
	}
	var svcErr *Error
	if !errors.As(err, &svcErr) || svcErr.Code != CodeValidationFailed {
		t.Fatalf("large-L mismatched rejection = %v, want 400 %s", err, CodeValidationFailed)
	}
	if len(svcErr.Details) != 1 || svcErr.Details[0].Reason != "unknown_locale" {
		t.Errorf("large-L mismatched details = %+v, want one {reason unknown_locale}", svcErr.Details)
	}
	t.Logf("large-L mismatched evidence: %d locales + 1 extra, rejected in %s (ceiling %ds)",
		localeCount, elapsed, ceilingSeconds)
	if elapsed > ceilingSeconds*time.Second {
		t.Errorf("large-L mismatched rejection took %s, over the %ds ceiling — the per-key validation regressed toward O(V×L)", elapsed, ceilingSeconds)
	}
}

// TestExactReplaceParseMemoryBounded pins the fix-round M-1(c) memory
// instrumentation: a near-ceiling payload (32 MiB — the ruling's 16-32 MiB
// band against the 64 MiB normative ceiling) parses with a HeapAlloc delta
// bounded by a small multiple of the payload size. The multiple is DEFINED
// and logged here per the ruling: 6× covers the staged desired-state
// representation (map/slice/string overhead per cell — measured at 4.24× the
// payload on the reference machine under -race, logged as evidence below)
// plus parse transients and allocator headroom; the wire buffer itself is
// bounded by the LimitReader ceiling (≤ 1× payload) by construction and
// cancels out of the measured delta. The residual term is the staged
// representation itself (ADR-0056: "bounded" = payload size × a small proven
// constant; the 200k-value DFF-006 budgets remain P4-010 scope).
func TestExactReplaceParseMemoryBounded(t *testing.T) {
	const (
		// memoryMultiple is the defined bound: HeapAlloc delta ≤
		// memoryMultiple × payload size (ruling M-1c: define the multiple,
		// log it).
		memoryMultiple = 6
		targetBytes    = 32 << 20 // 32 MiB — the ruling's near-ceiling band
	)
	// One namespace, keys carrying one ~256 KiB value each (under the DOM-013
	// 1 MiB per-value bound) plus an explicit null for the second locale:
	// 128 keys ≈ 32 MiB of payload.
	locales := []string{"de", "en"}
	bigValue := strings.Repeat("a", 256<<10)
	keys := make([]fixRoundKeySpec, 0, 128)
	for i := 0; i < 128; i++ {
		keys = append(keys, fixRoundKeySpec{
			ns:  "app",
			key: fmt.Sprintf("k%04d", i),
			vals: map[string]*string{
				"de": nil,
				"en": fixRoundStr(bigValue),
			},
		})
	}

	// The wire buffer is built BEFORE the measurement window and stays live
	// across it (it cancels out of the delta): the measured delta is the
	// parse window's own allocations — the staged desired-state
	// representation plus parse transients, the residual term ADR-0056
	// records. The buffer itself is bounded by the LimitReader ceiling
	// (≤ 1× payload) by construction.
	raw := buildFixRoundDesiredJSON(t, locales, keys)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	parsed, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	if err != nil {
		t.Fatalf("near-ceiling payload rejected: %v", err)
	}
	// Keep both the wire bytes and the staged representation live across the
	// measurement.
	runtime.KeepAlive(raw)
	runtime.KeepAlive(parsed)

	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	ratio := float64(delta) / float64(len(raw))
	t.Logf("memory evidence: payload %d bytes (%.1f MiB), HeapAlloc delta %d bytes (%.2f× payload; bound %d×)",
		len(raw), float64(len(raw))/(1<<20), delta, ratio, memoryMultiple)
	if len(raw) < targetBytes/2 {
		t.Fatalf("payload %d bytes is below the near-ceiling band — grow the matrix", len(raw))
	}
	if delta > memoryMultiple*int64(len(raw)) {
		t.Errorf("HeapAlloc delta %d bytes = %.2f× the %d-byte payload, over the defined %d× bound — the parse retains more than the staged representation", delta, ratio, len(raw), memoryMultiple)
	}
}

// currentFixRoundBasis reads the target environment's current content
// revision and the application structure revision for building a desired
// payload that declares the current basis.
func currentFixRoundBasis(t *testing.T, fixture *copyTestFixture, handle *contract.Handle, applicationID, envSlug string) (contentRevision, structureRevision string) {
	t.Helper()
	bg := context.Background()
	content, err := domain.EnvironmentContentRevisionOn(bg, handle.DB, handle.Backend, applicationID, envSlug)
	if err != nil {
		t.Fatalf("content revision: %v", err)
	}
	revisions, err := fixture.applications.Revisions(bg, applicationID)
	if err != nil {
		t.Fatalf("application revisions: %v", err)
	}
	return fmt.Sprintf("%d", content), fmt.Sprintf("%d", revisions.StructureRevision)
}

// TestExactReplaceApplyStatementCountContentIndependent pins the fix-round
// M-4: the exact-replace apply's write transaction (phase C) performs ZERO
// in-transaction SELECTs over the O(K×L) content tables (translation_keys,
// translation_values) and its in-transaction statement total is IDENTICAL
// between a small-content run and a grown-content run carrying the same
// one-cell delta — the set-based staged writes and bound-revision
// revalidation never degrade toward per-row round trips. The pin reuses the
// P4-006 copy_apply statement-counter infrastructure (same package) at the
// SQLite driver seam; the PostgreSQL driver is not injectable through
// contract.Config — the same accepted seam limitation P4-006 recorded.
func TestExactReplaceApplyStatementCountContentIndependent(t *testing.T) {
	counter := &copyPlanStatementCounter{}
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:    contract.BackendSQLite,
		Directory:  t.TempDir(),
		DriverName: registerCopyPlanCountingDriver(t, counter),
	})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	defer func() { _ = handle.Close() }()
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	fixture := newCopyTestFixture(t, handle)
	bg := context.Background()
	application, user, actor := fixture.setup(t)
	// The AUTH-003 exact-replace row grant on top of the standard
	// content.read + content.write the fixture setup grants.
	if _, err := fixture.grants.Grant(bg, application.ID, user.ID, domain.ScopeEnvironmentExactReplace); err != nil {
		t.Fatalf("Grant environment.exact-replace: %v", err)
	}

	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := fixture.store.PutValue(bg, application.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("PutValue %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}

	// The counter resets inside the before-tx hook (after phase A/B planning,
	// before the DoTx), so the counted statements are exactly the phase-C
	// window — the same seam P4-006's copy apply pin uses.
	fixture.service.exactReplaceApplyBeforeTxHook = func(ctx context.Context) { counter.reset() }
	defer func() { fixture.service.exactReplaceApplyBeforeTxHook = nil }()

	// apply runs one full preview→apply round whose desired state carries the
	// given keys (every application namespace present, every key's values map
	// exactly the locale set) against the current prod content. The payload
	// locale list must be in APPLICATION order (en, de — the order the
	// fixture setup added them), per the DFF-007 completeness rule.
	apply := func(desiredKeys []fixRoundKeySpec) {
		t.Helper()
		contentRev, structRev := currentFixRoundBasis(t, fixture, handle, application.ID, "prod")
		raw := buildFixRoundDesiredJSONWithBasis(t, []string{"en", "de"}, desiredKeys, contentRev, structRev)
		parsed, err := ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON, raw, "")
		if err != nil {
			t.Fatalf("parse desired payload: %v", err)
		}
		preview, err := fixture.service.PreviewExactReplace(bg, actor, ExactReplacePreviewCommand{
			ApplicationSlug:       "acme",
			TargetEnvironmentSlug: "prod",
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
			IdempotencyKey:        fixture.nextKey(t),
		})
		if err != nil {
			t.Fatalf("PreviewExactReplace: %v", err)
		}
		if preview.Status != 200 {
			t.Fatalf("preview status = %d code %q, want 200", preview.Status, preview.Code)
		}
		result, err := fixture.service.ApplyExactReplace(bg, actor, ExactReplaceApplyCommand{
			ApplicationSlug:       "acme",
			TargetEnvironmentSlug: "prod",
			Desired:               parsed.Desired,
			Body:                  parsed.Body,
			DesiredPayloadHash:    parsed.DesiredPayloadHash,
			IdempotencyKey:        fixture.nextKey(t),
			ReceiptToken:          preview.Receipt.Token,
		})
		if err != nil {
			t.Fatalf("ApplyExactReplace: %v", err)
		}
		if result.Status != 200 {
			t.Fatalf("apply status = %d code %q, want 200 (summary %s)", result.Status, result.Code, result.Summary)
		}
	}

	// Run 1: small content — prod holds app/hello (en+de) and admin/hello
	// (en+de); the desired state modifies exactly one cell (app/hello/en)
	// and leaves every other cell untouched (a pure one-cell modification
	// delta, no key or value creations/deletions).
	put("prod", "app", "hello", "en", "Hello prod")
	put("prod", "app", "hello", "de", "Hallo")
	put("prod", "admin", "hello", "en", "Admin")
	put("prod", "admin", "hello", "de", "Admin-de")
	apply([]fixRoundKeySpec{
		{ns: "admin", key: "hello", vals: map[string]*string{"de": fixRoundStr("Admin-de"), "en": fixRoundStr("Admin")}},
		{ns: "app", key: "hello", vals: map[string]*string{"de": fixRoundStr("Hallo"), "en": fixRoundStr("Hello v2")}},
	})
	smallInTx := counter.inTx.Load()
	smallContentSelects := counter.inTxContentSelect.Load()
	if smallContentSelects != 0 {
		t.Fatalf("small run: in-tx content-table SELECTs = %d, want 0 (phase C must not read the O(K×L) content rows)", smallContentSelects)
	}
	if smallInTx == 0 {
		t.Fatal("small run: the in-tx counter never fired — the reset hook window was not exercised")
	}

	// Grow the application to 50 namespaces / 200 keys of content on prod;
	// the desired state mirrors every cell EXCEPT the same one modified cell
	// (app/hello/en moves again: "Hello v2" → "Hello v3") — the delta stays
	// exactly one modified cell while the row count grows ~200×.
	for i := 0; i < 48; i++ {
		ns := fmt.Sprintf("ns%02d", i)
		if _, err := fixture.namespaces.Add(bg, application.ID, ns, "Name "+ns); err != nil {
			t.Fatalf("Add namespace %s: %v", ns, err)
		}
		for k := 0; k < 4; k++ {
			key := fmt.Sprintf("k%02d", k)
			for _, locale := range []string{"en", "de"} {
				put("prod", ns, key, locale, fmt.Sprintf("%s/%s/%s", ns, key, locale))
			}
		}
	}
	grownDesired := []fixRoundKeySpec{
		{ns: "admin", key: "hello", vals: map[string]*string{"de": fixRoundStr("Admin-de"), "en": fixRoundStr("Admin")}},
		{ns: "app", key: "hello", vals: map[string]*string{"de": fixRoundStr("Hallo"), "en": fixRoundStr("Hello v3")}},
	}
	for i := 0; i < 48; i++ {
		ns := fmt.Sprintf("ns%02d", i)
		for k := 0; k < 4; k++ {
			key := fmt.Sprintf("k%02d", k)
			grownDesired = append(grownDesired, fixRoundKeySpec{
				ns:  ns,
				key: key,
				vals: map[string]*string{
					"de": fixRoundStr(fmt.Sprintf("%s/%s/de", ns, key)),
					"en": fixRoundStr(fmt.Sprintf("%s/%s/en", ns, key)),
				},
			})
		}
	}
	apply(grownDesired)
	bigInTx := counter.inTx.Load()
	bigContentSelects := counter.inTxContentSelect.Load()
	if bigContentSelects != 0 {
		t.Fatalf("grown run: in-tx content-table SELECTs = %d, want 0", bigContentSelects)
	}
	if bigInTx != smallInTx {
		t.Errorf("in-tx statement count grew with content: small = %d, grown (50 namespaces / 200 keys) = %d — the apply's write transaction must be independent of K×L", smallInTx, bigInTx)
	}
	t.Logf("statement-count evidence: phase-C in-tx statements small = %d, grown = %d (identical), in-tx content SELECTs = 0 both runs", smallInTx, bigInTx)
}

// TestExactReplaceSortViolationClassification pins the fix-round minor: the
// sort-violation classification is aligned across the two representations —
// a TRUE duplicate identity (duplicate object name, namespace, key, locale,
// or NDJSON record identity) is duplicate_key, while an ORDERING violation
// (out-of-order but unique elements) is the representation's invalid code:
// invalid_canonical_json for JSON, invalid_ndjson for NDJSON (registry
// descriptions verified against docs/contract/error-codes-v1.json).
func TestExactReplaceSortViolationClassification(t *testing.T) {
	ctx := context.Background()
	const head = `{"expectedContentRevision":"1","expectedStructureRevision":"1","kind":"desired-state","locales":["en"],"namespaces":[`
	const tail = `],"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`
	const nsAppEmpty = `{"keys":[],"slug":"app"}`
	const nsAdminEmpty = `{"keys":[],"slug":"admin"}`
	const keyA = `{"key":"a","values":{"en":null}}`
	const keyB = `{"key":"b","values":{"en":null}}`

	jsonCases := []struct {
		name string
		raw  string
		code string
	}{
		// A true duplicate object name (canonical.ErrDuplicateName).
		{"JSON duplicate field", `{"expectedContentRevision":"1","expectedStructureRevision":"1","kind":"desired-state","kind":"desired-state","locales":["en"],"namespaces":[` + nsAppEmpty + `],"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}`, CodeDuplicateKey},
		// Namespace array out of order (unique elements) → ordering violation.
		{"JSON namespaces out of order", head + nsAppEmpty + `,` + nsAdminEmpty + tail, CodeInvalidCanonicalJSON},
		// Duplicate namespace slug → true duplicate identity.
		{"JSON duplicate namespace", head + nsAppEmpty + `,` + nsAppEmpty + tail, CodeDuplicateKey},
		// Keys out of order within a namespace → ordering violation.
		{"JSON keys out of order", head + `{"keys":[` + keyB + `,` + keyA + `],"slug":"app"}` + tail, CodeInvalidCanonicalJSON},
		// Duplicate key within a namespace → true duplicate identity.
		{"JSON duplicate key", head + `{"keys":[` + keyA + `,` + keyA + `],"slug":"app"}` + tail, CodeDuplicateKey},
	}
	for _, tc := range jsonCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalJSON, []byte(tc.raw), "")
			svcErr := requireFixRoundServiceError(t, err, 400, tc.code, tc.name)
			_ = svcErr
		})
	}

	// NDJSON cases: header record + key records, each line canonical JSON.
	ndjsonHeader := func(namespaces string) string {
		return `{"expectedContentRevision":"1","expectedStructureRevision":"1","kind":"desired-state-ndjson-header","locales":["en"],"namespaces":[` + namespaces + `],"schemaVersion":1,"target":{"application":"acme","environment":"prod"}}` + "\n"
	}
	ndjsonKey := func(key string) string {
		return `{"key":"` + key + `","kind":"desired-state-ndjson-key","namespace":"app","schemaVersion":1,"values":{"en":null}}` + "\n"
	}
	ndjsonCases := []struct {
		name string
		raw  string
		code string
	}{
		{"NDJSON header namespaces out of order", ndjsonHeader(`"app","admin"`) + ndjsonKey("a"), CodeInvalidNDJSON},
		{"NDJSON header duplicate namespace", ndjsonHeader(`"app","app"`) + ndjsonKey("a"), CodeDuplicateKey},
		{"NDJSON key records out of order", ndjsonHeader(`"app"`) + ndjsonKey("b") + ndjsonKey("a"), CodeInvalidNDJSON},
		{"NDJSON duplicate key record", ndjsonHeader(`"app"`) + ndjsonKey("a") + ndjsonKey("a"), CodeDuplicateKey},
	}
	for _, tc := range ndjsonCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalNDJSON, []byte(tc.raw), "")
			requireFixRoundServiceError(t, err, 400, tc.code, tc.name)
		})
	}
}
