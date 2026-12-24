package translations

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// These tests pin the P4-007 exact-replace implementation against the P3-006
// golden fixtures (docs/contract/fixtures/exact-replace/) — independent
// stored expectations, not server-mirrored logic (lesson 7/9): the parser
// must reproduce the golden desiredPayloadHash, the desired→current diff must
// reproduce the golden change counts, and the canonical change-set document
// must reproduce the golden changeSetHash byte-for-byte.

func exactReplaceGoldenFixture(t *testing.T, name string) []byte {
	t.Helper()
	root := filepath.Join("..", "..", "docs", "contract", "fixtures", "exact-replace", name)
	raw, err := os.ReadFile(root)
	if err != nil {
		t.Fatalf("read golden fixture %s: %v", name, err)
	}
	return raw
}

// TestExactReplaceGoldenDesiredPayloadHash proves the strict parser accepts
// the golden desired-state JSON document and that the DFF-007
// desiredPayloadHash is the SHA-256 over the exact wire bytes (the golden
// receipt and change-set fixtures bind sha256:d32e8a29…).
func TestExactReplaceGoldenDesiredPayloadHash(t *testing.T) {
	raw := exactReplaceGoldenFixture(t, "desired-v1.json")
	parsed, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	if err != nil {
		t.Fatalf("ParseDesiredStatePayload(JSON): %v", err)
	}
	const want = "sha256:d32e8a291518fd11c1fae85d056b214c092bbe5344ce5964eb5cc868e9feabb7"
	if parsed.DesiredPayloadHash != want {
		t.Errorf("desiredPayloadHash = %q, want %q", parsed.DesiredPayloadHash, want)
	}
	if parsed.Body.PayloadSHA256 != want {
		t.Errorf("envelope body PayloadSHA256 = %q, want %q (JSON: same wire bytes)", parsed.Body.PayloadSHA256, want)
	}
	desired := parsed.Desired
	if desired.Target.Application != "acme" || desired.Target.Environment != "prod" {
		t.Errorf("target = %+v, want acme/prod", desired.Target)
	}
	if desired.ExpectedContentRevision != "42" || desired.ExpectedStructureRevision != "7" {
		t.Errorf("declared basis = %q/%q, want 42/7", desired.ExpectedContentRevision, desired.ExpectedStructureRevision)
	}
	if len(desired.Locales) != 3 || desired.Locales[0] != "en" || desired.Locales[1] != "fr" || desired.Locales[2] != "de" {
		t.Errorf("locales = %v, want [en fr de]", desired.Locales)
	}
	if len(desired.Namespaces) != 2 || desired.Namespaces[0].Slug != "empty" || desired.Namespaces[1].Slug != "web" {
		t.Fatalf("namespaces = %+v, want [empty web]", desired.Namespaces)
	}
	if len(desired.Namespaces[0].Keys) != 0 {
		t.Errorf("empty namespace has %d keys, want 0", len(desired.Namespaces[0].Keys))
	}
	web := desired.Namespaces[1]
	if len(web.Keys) != 4 {
		t.Fatalf("web namespace has %d keys, want 4", len(web.Keys))
	}
	// all-missing: every locale explicitly null — the key remains present.
	allMissing := web.Keys[1]
	if allMissing.Key != "all-missing" {
		t.Fatalf("web.Keys[1] = %q, want all-missing", allMissing.Key)
	}
	for _, locale := range desired.Locales {
		if cell, ok := allMissing.Values[locale]; !ok || cell.Present {
			t.Errorf("all-missing values[%q] = %+v (present %v), want explicit null", locale, cell, cell.Present)
		}
	}
	// a.literal: de is the present EMPTY string, fr is null — null versus
	// empty stays distinct (DFF-007).
	literal := web.Keys[0]
	if cell := literal.Values["de"]; !cell.Present || cell.Text != "" {
		t.Errorf("a.literal de = %+v, want present empty string", cell)
	}
	if cell := literal.Values["fr"]; cell.Present {
		t.Errorf("a.literal fr = %+v, want null", cell)
	}
}

// TestExactReplaceGoldenNDJSONPayload proves the NDJSON representation parses
// to the same logical desired state and that its desiredPayloadHash binds the
// NDJSON wire bytes (a different hash than the JSON representation — the
// representation-binding rule).
func TestExactReplaceGoldenNDJSONPayload(t *testing.T) {
	raw := exactReplaceGoldenFixture(t, "desired-v1.ndjson")
	parsed, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalNDJSON, raw, "")
	if err != nil {
		t.Fatalf("ParseDesiredStatePayload(NDJSON): %v", err)
	}
	const want = "sha256:c69fac17f66d992c87803713703851f7cc481af89310c15811af24352372ff7a"
	if parsed.DesiredPayloadHash != want {
		t.Errorf("NDJSON desiredPayloadHash = %q, want %q", parsed.DesiredPayloadHash, want)
	}
	if parsed.Body.MediaType != idempotency.MediaTypeCanonicalNDJSON {
		t.Errorf("envelope media type = %q, want canonical NDJSON", parsed.Body.MediaType)
	}
	if parsed.Body.RecordCount == nil || *parsed.Body.RecordCount != 4 {
		t.Errorf("envelope recordCount = %v, want 4 (key records excluding the header)", parsed.Body.RecordCount)
	}
	// The same logical state as the JSON representation.
	jsonParsed, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, exactReplaceGoldenFixture(t, "desired-v1.json"), "")
	if err != nil {
		t.Fatalf("ParseDesiredStatePayload(JSON): %v", err)
	}
	if len(parsed.Desired.Namespaces) != len(jsonParsed.Desired.Namespaces) {
		t.Fatalf("NDJSON namespaces %d != JSON %d", len(parsed.Desired.Namespaces), len(jsonParsed.Desired.Namespaces))
	}
	for i, namespace := range parsed.Desired.Namespaces {
		other := jsonParsed.Desired.Namespaces[i]
		if namespace.Slug != other.Slug || len(namespace.Keys) != len(other.Keys) {
			t.Errorf("namespace %d: NDJSON %q/%d keys != JSON %q/%d keys", i, namespace.Slug, len(namespace.Keys), other.Slug, len(other.Keys))
			continue
		}
		for j, key := range namespace.Keys {
			if key.Key != other.Keys[j].Key {
				t.Errorf("namespace %q key %d: NDJSON %q != JSON %q", namespace.Slug, j, key.Key, other.Keys[j].Key)
				continue
			}
			for locale, cell := range key.Values {
				otherCell := other.Keys[j].Values[locale]
				if cell.Present != otherCell.Present || cell.Text != otherCell.Text {
					t.Errorf("key %q locale %q: NDJSON %+v != JSON %+v", key.Key, locale, cell, otherCell)
				}
			}
		}
	}
}

// goldenBeforeRows builds the current-target snapshot rows from the golden
// before-v1.json snapshot fixture (independent stored state).
func goldenBeforeRows(t *testing.T) (locales []string, namespaces []string, keys []domain.TranslationKey, values []domain.TranslationValue) {
	t.Helper()
	snapshot, err := canonical.ParseSnapshot(exactReplaceGoldenFixture(t, "before-v1.json"))
	if err != nil {
		t.Fatalf("ParseSnapshot(before-v1.json): %v", err)
	}
	locales = snapshot.Locales
	for _, namespace := range snapshot.Namespaces {
		namespaces = append(namespaces, namespace.Slug)
		for _, key := range namespace.Keys {
			keys = append(keys, domain.TranslationKey{NamespaceSlug: namespace.Slug, Key: key.Key})
			for locale, cell := range key.Values {
				if !cell.Present {
					continue
				}
				values = append(values, domain.TranslationValue{
					NamespaceSlug: namespace.Slug,
					Key:           key.Key,
					Locale:        locale,
					Value:         cell.Text,
				})
			}
		}
	}
	return locales, namespaces, keys, values
}

// TestExactReplaceGoldenChangeSet proves the desired→current diff reproduces
// the golden change counts and that the canonical exact-replace-change-set
// document hash reproduces the golden changeSetHash bound by the golden
// receipt (sha256:17f2393f…).
func TestExactReplaceGoldenChangeSet(t *testing.T) {
	ctx := context.Background()
	parsed, err := ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalJSON, exactReplaceGoldenFixture(t, "desired-v1.json"), "")
	if err != nil {
		t.Fatalf("ParseDesiredStatePayload: %v", err)
	}
	locales, _, currentKeys, currentValues := goldenBeforeRows(t)
	desiredKeys, desiredValues, err := desiredSideRows(parsed.Desired, "prod")
	if err != nil {
		t.Fatalf("desiredSideRows: %v", err)
	}
	result, err := domain.ComputeExactReplaceDiff(locales,
		domain.DiffSide{EnvironmentSlug: "prod", Keys: desiredKeys, Values: desiredValues},
		domain.DiffSide{EnvironmentSlug: "prod", Keys: currentKeys, Values: currentValues})
	if err != nil {
		t.Fatalf("ComputeExactReplaceDiff: %v", err)
	}
	// The golden change counts (receipt-v1.json changeCounts and
	// apply-contract-cases-v1.json expectedChangeCounts).
	want := domain.DiffResult{
		CreatedKeys: 1, ModifiedKeys: 3, DeletedKeys: 1,
		CreatedValues: 3, ModifiedValues: 2, DeletedValues: 4,
		MissingValues: 6,
	}
	if result.CreatedKeys != want.CreatedKeys || result.ModifiedKeys != want.ModifiedKeys ||
		result.DeletedKeys != want.DeletedKeys || result.CreatedValues != want.CreatedValues ||
		result.ModifiedValues != want.ModifiedValues || result.DeletedValues != want.DeletedValues ||
		result.MissingValues != want.MissingValues {
		t.Errorf("change counts = createdKeys %d modifiedKeys %d deletedKeys %d createdValues %d modifiedValues %d deletedValues %d missingValues %d, want %+v",
			result.CreatedKeys, result.ModifiedKeys, result.DeletedKeys,
			result.CreatedValues, result.ModifiedValues, result.DeletedValues, result.MissingValues, want)
	}
	// The golden change-set hash: the SHA-256 over the canonical
	// exact-replace-change-set document (change-set-v1.json is canonical
	// JSON; its own SHA-256 is the receipt's bound changeSetHash).
	hash, err := computeExactReplaceChangeSetHash(ctx, "acme", "prod", parsed.DesiredPayloadHash, "7", "42", result)
	if err != nil {
		t.Fatalf("computeExactReplaceChangeSetHash: %v", err)
	}
	const wantHash = "sha256:17f2393f37b85161e09a6c533aef340d66e6d85a40508129853b441bd6346dda"
	if hash != wantHash {
		t.Errorf("changeSetHash = %q, want %q (golden change-set-v1.json)", hash, wantHash)
	}
	// The mirror classification must stage exactly the golden after state:
	// delete.me deleted, new-key created, the modified cells rewritten.
	mirror, err := domain.MirrorChangeSetFromDiff(result, currentValues, "app-1", "prod", time.Now().UTC())
	if err != nil {
		t.Fatalf("MirrorChangeSetFromDiff: %v", err)
	}
	if len(mirror.KeysToDelete) != 1 || mirror.KeysToDelete[0] != [2]string{"web", "delete.me"} {
		t.Errorf("KeysToDelete = %v, want [[web delete.me]]", mirror.KeysToDelete)
	}
	if len(mirror.KeysToCreate) != 1 || mirror.KeysToCreate[0] != [2]string{"web", "new-key"} {
		t.Errorf("KeysToCreate = %v, want [[web new-key]]", mirror.KeysToCreate)
	}
	if len(mirror.ValuesToCreate) != 3 || len(mirror.ValuesToModify) != 2 || len(mirror.ValuesToDelete) != 2 {
		t.Errorf("mirror values: create %d modify %d delete %d, want 3/2/2 (delete.me's cells ride the key deletion)",
			len(mirror.ValuesToCreate), len(mirror.ValuesToModify), len(mirror.ValuesToDelete))
	}
}

// TestExactReplaceGoldenInvalidFixtures proves the strict parser rejects each
// golden invalid fixture that is detectable WITHOUT application state with its
// registered contract code. (The omitted-NAMESPACE fixture is rejected by the
// service's completeness validation against the live application structure —
// proven in TestExactReplaceCompletenessValidation — because a namespace
// omission is only knowable against the application's namespace set.)
func TestExactReplaceGoldenInvalidFixtures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		fixture   string
		mediaType string
		wantCode  string
	}{
		{"desired-omitted-locale-invalid-v1.json", idempotency.MediaTypeCanonicalJSON, CodeDesiredStateIncomplete},
		{"desired-unknown-field-invalid-v1.json", idempotency.MediaTypeCanonicalJSON, CodeUnknownField},
		{"desired-duplicate-key-invalid-v1.ndjson", idempotency.MediaTypeCanonicalNDJSON, CodeDuplicateKey},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			_, err := ParseDesiredStatePayload(ctx, tc.mediaType, exactReplaceGoldenFixture(t, tc.fixture), "")
			if err == nil {
				t.Fatalf("fixture %s parsed without error, want %s", tc.fixture, tc.wantCode)
			}
			svcErr, ok := err.(*Error)
			if !ok {
				t.Fatalf("error type %T, want *translations.Error", err)
			}
			if svcErr.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (error: %v)", svcErr.Code, tc.wantCode, err)
			}
			if svcErr.Status != 400 {
				t.Errorf("status = %d, want 400", svcErr.Status)
			}
		})
	}
}

// TestExactReplaceCompletenessValidation proves the DFF-007 completeness
// rules against the application's live structure: the golden
// omitted-namespace fixture is desired_state_incomplete, an unknown namespace
// or locale is validation_failed (namespaces/languages are never created), a
// target mismatch is validation_failed, and a wrong locale order is
// validation_failed.
func TestExactReplaceCompletenessValidation(t *testing.T) {
	ctx := context.Background()
	application := domain.Application{Slug: "acme"}
	locales := []string{"en", "fr", "de"}
	namespaces := []string{"empty", "web"}

	parse := func(t *testing.T, fixture string) *DesiredState {
		t.Helper()
		parsed, err := ParseDesiredStatePayload(ctx, idempotency.MediaTypeCanonicalJSON, exactReplaceGoldenFixture(t, fixture), "")
		if err != nil {
			t.Fatalf("ParseDesiredStatePayload(%s): %v", fixture, err)
		}
		return parsed.Desired
	}
	expectCode := func(t *testing.T, desired *DesiredState, wantCode string) {
		t.Helper()
		err := validateDesiredStateCompleteness(desired, application, "prod", locales, namespaces)
		if err == nil {
			t.Fatalf("completeness validation passed, want %s", wantCode)
		}
		svcErr, ok := err.(*Error)
		if !ok {
			t.Fatalf("error type %T, want *translations.Error", err)
		}
		if svcErr.Code != wantCode {
			t.Errorf("code = %q, want %q (error: %v)", svcErr.Code, wantCode, err)
		}
	}

	// The golden omitted-namespace fixture (only "web", omitting "empty").
	expectCode(t, parse(t, "desired-omitted-namespace-invalid-v1.json"), CodeDesiredStateIncomplete)

	// The golden valid fixture passes against the matching structure.
	valid := parse(t, "desired-v1.json")
	if err := validateDesiredStateCompleteness(valid, application, "prod", locales, namespaces); err != nil {
		t.Errorf("valid fixture rejected: %v", err)
	}

	// A target mismatch (the payload names a different environment).
	mismatched := *valid
	mismatched.Target = canonical.Target{Application: "acme", Environment: "staging"}
	expectCode(t, &mismatched, CodeValidationFailed)

	// An unknown namespace (namespaces are not created).
	extraNamespace := *valid
	extraNamespace.Namespaces = append(append([]DesiredStateNamespace{}, valid.Namespaces...),
		DesiredStateNamespace{Slug: "zzz"})
	expectCode(t, &extraNamespace, CodeValidationFailed)

	// An omitted application locale (the payload locale list drops "de").
	omittedLocale := *valid
	omittedLocale.Locales = []string{"en", "fr"}
	expectCode(t, &omittedLocale, CodeDesiredStateIncomplete)

	// A wrong locale order (same set, not application order).
	wrongOrder := *valid
	wrongOrder.Locales = []string{"fr", "en", "de"}
	expectCode(t, &wrongOrder, CodeValidationFailed)
}

// TestExactReplaceParserRejectsNonCanonical proves the CJSONv1 byte rules are
// enforced (valid JSON in non-canonical form is invalid_canonical_json, not
// silently accepted).
func TestExactReplaceParserRejectsNonCanonical(t *testing.T) {
	raw := []byte(`{ "schemaVersion": 1, "kind": "desired-state" }`)
	_, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	if err == nil {
		t.Fatal("non-canonical JSON parsed without error")
	}
	svcErr, ok := err.(*Error)
	if !ok {
		t.Fatalf("error type %T, want *translations.Error", err)
	}
	if svcErr.Code != CodeInvalidCanonicalJSON && svcErr.Code != CodeValidationFailed {
		t.Errorf("code = %q, want invalid_canonical_json or validation_failed", svcErr.Code)
	}
}

// TestExactReplaceParserBodyCeiling proves the normative body-byte ceiling is
// enforced with the registered 413 payload_too_large.
func TestExactReplaceParserBodyCeiling(t *testing.T) {
	raw := make([]byte, MaxExactReplaceBodyBytes+1)
	_, err := ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	if err == nil {
		t.Fatal("over-ceiling body parsed without error")
	}
	svcErr, ok := err.(*Error)
	if !ok {
		t.Fatalf("error type %T, want *translations.Error", err)
	}
	if svcErr.Status != 413 || svcErr.Code != "payload_too_large" {
		t.Errorf("status/code = %d/%q, want 413 payload_too_large", svcErr.Status, svcErr.Code)
	}
}
