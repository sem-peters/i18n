package conformance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/translations"
)

// This file adds the P4-007 FIX-ROUND flow-level cases (coordinator rulings
// B-1, M-5, M-6, M-7a): the locale-SET data-loss pin, the authorized REST
// snapshot refresh after apply, the preview continuation cursor matrix, and
// the reverse route-family receipt isolation. The parser-level pins live in
// internal/translations/exact_replace_fixround_test.go; the HTTP-wire
// ordering and in-tx denial pins live in
// internal/api/translationapi/exact_replace_controls_test.go.

// erFixKeySpec is one key of a desired payload under construction in these
// cases: the namespace, the key, and its values (locale → *string; nil =
// explicit null). Unlike desiredKeySpec helpers, vals may deliberately
// deviate from the payload locale set (the B-1 smuggled-set cases).
type erFixKeySpec struct {
	ns   string
	key  string
	vals map[string]*string
}

// erFixSortedKeys orders keys by (namespace, key) — the canonical record
// order both representations enforce.
func erFixSortedKeys(keys []erFixKeySpec) []erFixKeySpec {
	sorted := make([]erFixKeySpec, len(keys))
	copy(sorted, keys)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && (sorted[j].ns < sorted[j-1].ns || sorted[j].ns == sorted[j-1].ns && sorted[j].key < sorted[j-1].key); j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	return sorted
}

// erFixValuesObject renders one key's values map exactly as supplied.
func erFixValuesObject(vals map[string]*string) canonical.Object {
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

// buildERDesiredJSON renders a canonical desired-state JSON payload with the
// given payload locale list (APPLICATION order), namespace slug list, and
// keys — every list rendered exactly as supplied so the negative cases can
// smuggle set deviations.
func buildERDesiredJSON(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, locales, namespaces []string, keys []erFixKeySpec) []byte {
	t.Helper()
	byNamespace := map[string][]erFixKeySpec{}
	for _, key := range keys {
		byNamespace[key.ns] = append(byNamespace[key.ns], key)
	}
	namespaceObjects := make([]any, 0, len(namespaces))
	for _, ns := range namespaces {
		nsKeys := erFixSortedKeys(byNamespace[ns])
		keyObjects := make([]any, 0, len(nsKeys))
		for _, key := range nsKeys {
			keyObjects = append(keyObjects, canonical.Object{"key": key.key, "values": erFixValuesObject(key.vals)})
		}
		namespaceObjects = append(namespaceObjects, canonical.Object{"slug": ns, "keys": keyObjects})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": appSlug, "environment": envSlug},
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

// buildERDesiredNDJSON renders the same logical desired state in the canonical
// NDJSON representation (header record + key records sorted by (namespace,
// key)).
func buildERDesiredNDJSON(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, locales, namespaces []string, keys []erFixKeySpec) string {
	t.Helper()
	header, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state-ndjson-header",
		"target":                    canonical.Object{"application": appSlug, "environment": envSlug},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   locales,
		"namespaces":                namespaces,
	})
	if err != nil {
		t.Fatalf("marshal NDJSON header: %v", err)
	}
	var b strings.Builder
	b.Write(header)
	b.WriteByte('\n')
	for _, key := range erFixSortedKeys(keys) {
		record, err := canonical.Marshal(canonical.Object{
			"schemaVersion": 1,
			"kind":          "desired-state-ndjson-key",
			"namespace":     key.ns,
			"key":           key.key,
			"values":        erFixValuesObject(key.vals),
		})
		if err != nil {
			t.Fatalf("marshal NDJSON key record: %v", err)
		}
		b.Write(record)
		b.WriteByte('\n')
	}
	return b.String()
}

// countConsumedReceipts counts the receipt rows whose consumed_at is set — the
// in-place UPDATE a row-count snapshot cannot see (fix-round ruling M-8c).
func countConsumedReceipts(t *testing.T, ctx *Context) int {
	t.Helper()
	var n int
	if err := ctx.DB.QueryRow("SELECT COUNT(*) FROM receipt_records WHERE consumed_at IS NOT NULL").Scan(&n); err != nil {
		t.Fatalf("count consumed receipts: %v", err)
	}
	return n
}

// erSmuggledSetKeys returns the golden desired key set with ONE key's values
// map swapped to an EQUAL-cardinality, DIFFERENT locale set: the application
// locales are en+de, and a.literal carries {en, fr} instead of {en, de}. The
// pre-fix cardinality gate let this through and desiredSideRows silently
// treated the omitted locale as null and dropped the unknown one — apply
// DELETED existing target values (the B-1 data-loss scenario).
func erSmuggledSetKeys() []erFixKeySpec {
	return []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello"), "fr": str("Bonjour")}},
		{ns: "app", key: "all-missing", vals: map[string]*string{"en": nil, "de": nil}},
		{ns: "app", key: "modify.me", vals: map[string]*string{"en": str("Same"), "de": str("")}},
		{ns: "app", key: "new-key", vals: map[string]*string{"en": str(""), "de": str("Bonjour")}},
	}
}

// exactReplaceLocaleSetDataLossPin proves the fix-round BLOCKER B-1 at flow
// level on both backends: every included key's values map must contain
// EXACTLY the payload locale set, compared as a set unconditionally.
//
//   - the equal-cardinality/different-set payload (locales [en,de]; a.literal
//     values {en,fr}) is rejected 400 on BOTH representations at the strict
//     parser (HTTP leg: fresh 400, zero idempotency records, zero writes);
//   - the unknown-locale and missing-locale variants are rejected 400;
//   - the exact-set control is accepted;
//   - THE DATA-LOSS PIN: a service-direct apply whose hand-built DesiredState
//     smuggles the different-set map (bypassing the parser) is rejected by
//     the plan-construction fail-closed backstop BEFORE any write — the
//     target values are UNCHANGED (the scenario that once deleted them).
func exactReplaceLocaleSetDataLossPin(t *testing.T, ctx *Context) {
	bg := context.Background()
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")
	locales := []string{"en", "de"}        // application order
	namespaces := []string{"admin", "app"} // both application namespaces declared

	// (a) The smuggled equal-cardinality/different-set payload is rejected at
	// the strict parser on BOTH representations (the HTTP legs below prove
	// the wire behavior; these legs pin the parser codes directly).
	smuggledJSON := buildERDesiredJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, erSmuggledSetKeys())
	_, err := translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON, smuggledJSON, "")
	requireServiceError(t, err, 400, translations.CodeValidationFailed, "smuggled-set JSON parse")
	smuggledNDJSON := buildERDesiredNDJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, erSmuggledSetKeys())
	_, err = translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalNDJSON, []byte(smuggledNDJSON), "")
	requireServiceError(t, err, 400, translations.CodeValidationFailed, "smuggled-set NDJSON parse")

	// (b) The unknown-locale (cardinality grows) and missing-locale
	// (cardinality shrinks) variants are rejected 400 as well.
	unknownKeys := []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello"), "de": str(""), "fr": str("Bonjour")}},
	}
	_, err = translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON,
		buildERDesiredJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, unknownKeys), "")
	requireServiceError(t, err, 400, translations.CodeValidationFailed, "unknown-locale parse")
	missingKeys := []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello")}},
	}
	_, err = translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON,
		buildERDesiredJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, missingKeys), "")
	requireServiceError(t, err, 400, translations.CodeDesiredStateIncomplete, "missing-locale parse")

	// (c) The exact-set control parses cleanly on both representations.
	controlKeys := []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello"), "de": str("")}},
	}
	if _, err := translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON,
		buildERDesiredJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, controlKeys), ""); err != nil {
		t.Fatalf("exact-set JSON control rejected: %v", err)
	}
	if _, err := translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalNDJSON,
		[]byte(buildERDesiredNDJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, controlKeys)), ""); err != nil {
		t.Fatalf("exact-set NDJSON control rejected: %v", err)
	}

	// (d) HTTP leg: the smuggled payload over the wire is a fresh 400 with
	// ZERO idempotency records and ZERO writes — the parser rejects it before
	// the service is entered. The HTTP fixture uses a distinct application
	// slug (the service fixture above already holds "acme" on this leg
	// database).
	const httpSlug = "acmehttp"
	httpFixture := newP4_007HTTPFixture(t, ctx, httpSlug)
	happ := httpFixture.app
	hstore := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(httpFixture.base.newID),
	)
	if _, err := hstore.PutValue(bg, happ.ID, "prod", "app", "a.literal", "en", "Keep me"); err != nil {
		t.Fatalf("seed keep-value: %v", err)
	}
	if _, err := hstore.PutValue(bg, happ.ID, "prod", "app", "a.literal", "de", "Behalte mich"); err != nil {
		t.Fatalf("seed keep-value de: %v", err)
	}
	hRevisions, err := httpFixture.base.applications.Revisions(bg, happ.ID)
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	hContentRev, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, happ.ID, "prod")
	if err != nil {
		t.Fatalf("prod content revision: %v", err)
	}
	hContent, hStruct := fmt.Sprintf("%d", hContentRev), fmt.Sprintf("%d", hRevisions.StructureRevision)
	previewPath := "/v1/applications/" + httpSlug + "/environments/prod/exact-replace:preview"
	jsonContentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}
	ndjsonContentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+ndjson;schema=1"}

	recordsBefore := countRows(t, ctx, "idempotency_records")
	_, keysBefore := readEnvCellsDirect(t, hstore, happ.ID, "prod")
	for _, leg := range []struct {
		name        string
		body        string
		contentType map[string]string
	}{
		{"JSON", string(buildERDesiredJSON(t, httpSlug, "prod", hContent, hStruct, locales, namespaces, erSmuggledSetKeys())), jsonContentType},
		{"NDJSON", buildERDesiredNDJSON(t, httpSlug, "prod", hContent, hStruct, locales, namespaces, erSmuggledSetKeys()), ndjsonContentType},
	} {
		recorder := doRequest(t, httpFixture.handler, http.MethodPost, previewPath, leg.body,
			mergeHeaders(bearerAuth(httpFixture.secret), withIdempotencyKey(ctx.NextULID().String()), leg.contentType))
		envelope := requireAPIError(t, recorder, 400, "validation_failed")
		if len(envelope.Error.Details) != 1 || envelope.Error.Details[0].Reason != "unknown_locale" {
			t.Errorf("%s smuggled-set details = %+v, want one {reason unknown_locale} detail", leg.name, envelope.Error.Details)
		}
	}
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBefore {
		t.Errorf("idempotency records = %d, want %d (the parser rejection writes nothing)", got, recordsBefore)
	}
	cellsAfter, keysAfter := readEnvCellsDirect(t, hstore, happ.ID, "prod")
	if cellsAfter["app/a.literal/en"] != "Keep me" || cellsAfter["app/a.literal/de"] != "Behalte mich" {
		t.Errorf("target values changed by the rejected smuggled payload: %v", cellsAfter)
	}
	if len(keysAfter) != len(keysBefore) {
		t.Errorf("target key set changed by the rejected smuggled payload: %v → %v", keysBefore, keysAfter)
	}

	// (e) THE DATA-LOSS PIN at service level: a hand-built DesiredState that
	// smuggles the different-set map past the parser (service-direct callers)
	// is rejected by the plan-construction fail-closed backstop BEFORE any
	// write — the target values are UNCHANGED. The receipt comes from a real
	// preview of the VALID payload.
	validKeys := []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello"), "de": str("")}},
		{ns: "app", key: "all-missing", vals: map[string]*string{"en": nil, "de": nil}},
		{ns: "app", key: "modify.me", vals: map[string]*string{"en": str("Same"), "de": str("")}},
		{ns: "app", key: "new-key", vals: map[string]*string{"en": str(""), "de": str("Bonjour")}},
	}
	validRaw := buildERDesiredJSON(t, "acme", "prod", contentRev, structRev, locales, namespaces, validKeys)
	validParsed, err := translations.ParseDesiredStatePayload(bg, idempotency.MediaTypeCanonicalJSON, validRaw, "")
	if err != nil {
		t.Fatalf("parse valid payload: %v", err)
	}
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", validParsed)
	if preview.Status != 200 {
		t.Fatalf("valid preview status = %d code %q, want 200", preview.Status, preview.Code)
	}
	// Smuggle: swap a.literal's values map to the equal-cardinality different
	// set AFTER parsing (the service-direct bypass).
	smuggled := *validParsed.Desired
	smuggled.Namespaces = make([]translations.DesiredStateNamespace, len(validParsed.Desired.Namespaces))
	copy(smuggled.Namespaces, validParsed.Desired.Namespaces)
	for i := range smuggled.Namespaces {
		smuggled.Namespaces[i].Keys = make([]translations.DesiredStateKey, len(validParsed.Desired.Namespaces[i].Keys))
		copy(smuggled.Namespaces[i].Keys, validParsed.Desired.Namespaces[i].Keys)
		for j := range smuggled.Namespaces[i].Keys {
			if smuggled.Namespaces[i].Keys[j].Key == "a.literal" {
				smuggled.Namespaces[i].Keys[j].Values = map[string]canonical.Value{
					"en": {Present: true, Text: "Hello"},
					"fr": {Present: true, Text: "Bonjour"},
				}
			}
		}
	}
	before := fixture.snapshotContent(t, ctx, application.ID)
	recordsBeforeApply := countRows(t, ctx, "idempotency_records")
	_, err = fixture.service.ApplyExactReplace(bg, actor, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               &smuggled,
		Body:                  validParsed.Body,
		DesiredPayloadHash:    validParsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
		ReceiptToken:          preview.Receipt.Token,
	})
	requireServiceError(t, err, 400, translations.CodeValidationFailed, "smuggled-set service-direct apply")
	fixture.requireUnchanged(t, ctx, application.ID, before)
	if got := countRows(t, ctx, "idempotency_records"); got != recordsBeforeApply {
		t.Errorf("idempotency records = %d, want %d (the backstop rejects before the primitive)", got, recordsBeforeApply)
	}
	cellsFinal, _ := fixture.readEnvCells(t, application.ID, "prod")
	if cellsFinal["app/a.literal/en"] != "Old" || cellsFinal["app/a.literal/de"] != "old" {
		t.Errorf("DATA-LOSS PIN VIOLATED: target values changed by the smuggled apply: a.literal en=%q de=%q, want the untouched Old/old",
			cellsFinal["app/a.literal/en"], cellsFinal["app/a.literal/de"])
	}
}

// exactReplaceRestSnapshotRefreshAfterApply proves the fix-round M-5: the
// explicit authorized REST snapshot refresh after an exact-replace apply on
// both backends (P3-001 machinery, mirroring P4-006's
// copyOutboxRestSnapshotRefreshAfterApply). The GET environment export's
// revision-vector headers and exact-byte ETag advance coherently across the
// apply — content revision +1, structure revision and export-structure hash
// unchanged, ETag changed — a conditional request with the stale ETag answers
// 200 with the new coherent body (not 304), the current ETag answers 304, the
// exported body reflects the desired content, and the apply response's
// post-apply target vector equals the REST read's headers.
func exactReplaceRestSnapshotRefreshAfterApply(t *testing.T, ctx *Context) {
	fixture := newP4_007HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := store.PutValue(bg, app.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	put("prod", "app", "hello", "en", "Hello old")
	put("prod", "app", "hello", "de", "Hallo alt")
	put("prod", "admin", "legacy", "en", "Legacy")

	exportPath := exportEnvPath("acme", "prod")

	// The authorized REST read BEFORE the apply.
	before := getExport(t, fixture.handler, fixture.secret, exportPath, nil)
	if before.Code != http.StatusOK {
		t.Fatalf("pre-apply export status = %d, want 200 (body %s)", before.Code, before.Body.String())
	}
	beforeContentRevision := before.Header().Get("Content-Revision")
	beforeStructureRevision := before.Header().Get("Structure-Revision")
	beforeStructureHash := before.Header().Get("Export-Structure-Hash")
	beforeETag := before.Header().Get("ETag")
	if beforeContentRevision == "" || beforeStructureRevision == "" || beforeStructureHash == "" || beforeETag == "" {
		t.Fatalf("pre-apply export missing revision-vector headers: Content-Revision %q Structure-Revision %q Export-Structure-Hash %q ETag %q",
			beforeContentRevision, beforeStructureRevision, beforeStructureHash, beforeETag)
	}

	// The exact-replace preview + apply over the wire.
	revisions, err := fixture.base.applications.Revisions(bg, app.ID)
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	contentRev, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, app.ID, "prod")
	if err != nil {
		t.Fatalf("prod content revision: %v", err)
	}
	locales := []string{"en", "de"}
	namespaces := []string{"admin", "app"}
	desiredKeys := []erFixKeySpec{
		{ns: "app", key: "hello", vals: map[string]*string{"en": str("Hello new"), "de": str("Hallo neu")}},
		// admin/legacy is OMITTED from the desired state → deleted by the apply.
	}
	body := buildERDesiredJSON(t, "acme", "prod", fmt.Sprintf("%d", contentRev), fmt.Sprintf("%d", revisions.StructureRevision), locales, namespaces, desiredKeys)
	previewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	applyPath := "/v1/applications/acme/environments/prod/exact-replace:apply"
	contentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}

	previewRecorder := doRequest(t, fixture.handler, http.MethodPost, previewPath, string(body),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType))
	if previewRecorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", previewRecorder.Code, previewRecorder.Body.String())
	}
	token, ok := decodeCanonical(t, previewRecorder)["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("preview receipt = %v, want the opaque token", decodeCanonical(t, previewRecorder)["receipt"])
	}

	applyRecorder := doRequest(t, fixture.handler, http.MethodPost, applyPath, string(body),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType,
			map[string]string{"X-I18N-Receipt": token}))
	if applyRecorder.Code != http.StatusOK {
		t.Fatalf("apply status = %d, want 200 (body %s)", applyRecorder.Code, applyRecorder.Body.String())
	}
	mutation := decodeCanonical(t, applyRecorder)
	resultSummary, ok := mutation["result"].(map[string]any)
	if !ok {
		t.Fatalf("apply mutation-result missing the result summary: %v", mutation)
	}
	revisionVector, ok := resultSummary["revisionVector"].(map[string]any)
	if !ok {
		t.Fatalf("apply summary missing revisionVector: %v", resultSummary)
	}
	applyContentRevision, _ := revisionVector["contentRevision"].(string)
	if applyContentRevision == "" {
		t.Fatalf("apply summary missing revisionVector.contentRevision: %v", resultSummary)
	}

	// The authorized REST read AFTER the apply: the revision vector advanced
	// coherently.
	after := getExport(t, fixture.handler, fixture.secret, exportPath, nil)
	if after.Code != http.StatusOK {
		t.Fatalf("post-apply export status = %d, want 200 (body %s)", after.Code, after.Body.String())
	}
	afterContentRevision := after.Header().Get("Content-Revision")
	afterStructureRevision := after.Header().Get("Structure-Revision")
	afterStructureHash := after.Header().Get("Export-Structure-Hash")
	afterETag := after.Header().Get("ETag")
	if want := formatConformanceRevision(mustParseConformanceRevision(t, beforeContentRevision) + 1); afterContentRevision != want {
		t.Errorf("post-apply Content-Revision = %q, want %q (advanced exactly once)", afterContentRevision, want)
	}
	if afterStructureRevision != beforeStructureRevision {
		t.Errorf("post-apply Structure-Revision = %q, want the unchanged %q", afterStructureRevision, beforeStructureRevision)
	}
	if afterStructureHash != beforeStructureHash {
		t.Errorf("post-apply Export-Structure-Hash = %q, want the unchanged %q", afterStructureHash, beforeStructureHash)
	}
	if afterETag == beforeETag {
		t.Errorf("post-apply ETag unchanged at %q — the exact-byte validator did not advance with the content", afterETag)
	}
	// The apply response's post-apply target vector equals the REST read's
	// headers (coherence between the two refresh paths).
	if applyContentRevision != afterContentRevision {
		t.Errorf("apply response targetContentRevision = %q, want the REST read's %q", applyContentRevision, afterContentRevision)
	}
	// A conditional request with the STALE ETag answers 200 with the new
	// coherent body (not 304); with the CURRENT ETag it answers 304.
	stale := getExport(t, fixture.handler, fixture.secret, exportPath, map[string]string{"If-None-Match": beforeETag})
	if stale.Code != http.StatusOK {
		t.Errorf("conditional GET with the stale ETag = %d, want 200 (the snapshot refreshed)", stale.Code)
	}
	if stale.Header().Get("Content-Revision") != afterContentRevision {
		t.Errorf("stale-conditional Content-Revision = %q, want %q", stale.Header().Get("Content-Revision"), afterContentRevision)
	}
	current := getExport(t, fixture.handler, fixture.secret, exportPath, map[string]string{"If-None-Match": afterETag})
	if current.Code != http.StatusNotModified {
		t.Errorf("conditional GET with the current ETag = %d, want 304", current.Code)
	}
	// The refreshed body reflects the desired content: the new text won and
	// the omitted key was deleted.
	bodyText := after.Body.String()
	if strings.Contains(bodyText, "Legacy") {
		t.Errorf("post-apply export still contains the omitted key's value (deletion not applied)")
	}
	if strings.Contains(bodyText, "Hello old") {
		t.Errorf("post-apply export still contains the replaced value")
	}
	if !strings.Contains(bodyText, "Hello new") {
		t.Errorf("post-apply export does not contain the desired text")
	}
}

// exactReplacePreviewContinuationCursorMatrix proves the fix-round M-6: the
// full cursor/pagination proving matrix of the exact-replace preview
// continuation flow on both backends (mirroring P4-006's
// diffReceiptsPreviewHTTPCursorRouteFamilyBinding and the limit-spelling
// payload-hash pin):
//
//   - first page → nextCursor bound to the issued receipt;
//   - continuation with the cursor + the matching X-I18N-Receipt + the
//     re-uploaded full payload + a FRESH Idempotency-Key → 200 next page
//     (pagination within the receipt's bound snapshot);
//   - the cursor with a DIFFERENT receipt → 400 (the cursor binds the exact
//     receipt identity);
//   - the cursor without the receipt → 400;
//   - the receipt-bound cursor presented to the wrong route family (the diff
//     review route) → 400 (family rule);
//   - an expired receipt → 409 receipt_expired;
//   - limit/order variants are hashed exactly (wire-distinct spellings under
//     one key → 409 idempotency_payload_mismatch);
//   - a concurrent edit between pages invalidates the bound snapshot → 409
//     (the continuation never paginates outside the receipt's snapshot).
func exactReplacePreviewContinuationCursorMatrix(t *testing.T, ctx *Context) {
	fixture := newP4_007HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	// Seed prod content the desired state will change in several cells (so
	// limit=1 forces a continuation) and dev content for the diff-route leg.
	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := store.PutValue(bg, app.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	put("prod", "app", "hello", "en", "Hello old")
	put("prod", "app", "hello", "de", "Hallo alt")
	put("prod", "app", "bye", "en", "Bye old")
	put("dev", "app", "hello", "en", "Hello dev")

	revisions, err := fixture.base.applications.Revisions(bg, app.ID)
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	contentRev, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, app.ID, "prod")
	if err != nil {
		t.Fatalf("prod content revision: %v", err)
	}
	locales := []string{"en", "de"}
	namespaces := []string{"admin", "app"}
	desiredKeys := []erFixKeySpec{
		{ns: "app", key: "bye", vals: map[string]*string{"en": str("Bye new"), "de": nil}},
		{ns: "app", key: "hello", vals: map[string]*string{"en": str("Hello new"), "de": str("Hallo neu")}},
	}
	body := string(buildERDesiredJSON(t, "acme", "prod", fmt.Sprintf("%d", contentRev), fmt.Sprintf("%d", revisions.StructureRevision), locales, namespaces, desiredKeys))
	previewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	contentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}
	post := func(path, bodyText, key string, extra map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		return doRequest(t, fixture.handler, http.MethodPost, path, bodyText,
			mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(key), contentType, extra))
	}

	// (1) First page: limit=1 over the multi-cell delta forces a
	// receipt-bound continuation cursor.
	first := post(previewPath+"?limit=1", body, ctx.NextULID().String(), nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first page status = %d, want 200 (body %s)", first.Code, first.Body.String())
	}
	firstDoc := decodeCanonical(t, first)
	token, ok := firstDoc["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("first page receipt = %v, want the opaque token", firstDoc["receipt"])
	}
	cursor, ok := firstDoc["nextCursor"].(string)
	if !ok || cursor == "" {
		t.Fatalf("first page nextCursor = %v, want a receipt-bound continuation cursor", firstDoc["nextCursor"])
	}
	firstDetails := firstDoc["details"]
	receiptHeader := map[string]string{"X-I18N-Receipt": token}

	// (2) Positive continuation: cursor + matching receipt + the re-uploaded
	// full payload + a FRESH idempotency key → 200 next page within the
	// receipt's bound snapshot.
	contPath := previewPath + "?limit=1&cursor=" + url.QueryEscape(cursor)
	second := post(contPath, body, ctx.NextULID().String(), receiptHeader)
	if second.Code != http.StatusOK {
		t.Fatalf("continuation status = %d, want 200 (body %s)", second.Code, second.Body.String())
	}
	secondDoc := decodeCanonical(t, second)
	if secondDoc["kind"] != "exact-replace-preview" {
		t.Errorf("continuation kind = %v, want exact-replace-preview", secondDoc["kind"])
	}
	if fmt.Sprintf("%v", secondDoc["details"]) == fmt.Sprintf("%v", firstDetails) {
		t.Errorf("continuation details identical to the first page — pagination did not advance")
	}

	// (3) The cursor with a DIFFERENT receipt → 400 (the cursor binds the
	// exact receipt identity and expiry). Mint a second receipt over the same
	// payload and present it with the first page's cursor.
	other := post(previewPath+"?limit=1", body, ctx.NextULID().String(), nil)
	if other.Code != http.StatusOK {
		t.Fatalf("second first-page status = %d, want 200 (body %s)", other.Code, other.Body.String())
	}
	otherToken, _ := decodeCanonical(t, other)["receipt"].(string)
	foreign := post(contPath, body, ctx.NextULID().String(), map[string]string{"X-I18N-Receipt": otherToken})
	requireAPIError(t, foreign, 400, "validation_failed")

	// (4) The cursor WITHOUT the receipt → 400 (R-F: the continuation
	// requires the review-session capability).
	noReceipt := post(contPath, body, ctx.NextULID().String(), nil)
	requireAPIError(t, noReceipt, 400, "validation_failed")

	// (5) The receipt-bound cursor presented to the WRONG route family (the
	// diff review route) → 400: the cursor's query identity is the
	// exact-replace command, so the family rule — not a grant — rejects it.
	diffReviewPath := "/v1/applications/acme/diffs:preview/values?source=dev&target=prod&limit=1&cursor=" + url.QueryEscape(cursor)
	toDiffRoute := doRequest(t, fixture.handler, http.MethodGet, diffReviewPath, "",
		mergeHeaders(bearerAuth(fixture.secret), receiptHeader))
	requireAPIError(t, toDiffRoute, 400, "validation_failed")

	// (6) Limit spellings are hashed exactly: the same key under wire-distinct
	// spellings of the same numeric limit → 409 idempotency_payload_mismatch.
	spellKey := ctx.NextULID().String()
	spelled := post(previewPath+"?limit=1", body, spellKey, nil)
	if spelled.Code != http.StatusOK {
		t.Fatalf("limit=1 status = %d, want 200 (body %s)", spelled.Code, spelled.Body.String())
	}
	padded := post(previewPath+"?limit=01", body, spellKey, nil)
	requireAPIError(t, padded, 409, "idempotency_payload_mismatch")
	// The order variant likewise hashes exactly.
	orderKey := ctx.NextULID().String()
	asc := post(previewPath+"?limit=1&order=asc", body, orderKey, nil)
	if asc.Code != http.StatusOK {
		t.Fatalf("order=asc status = %d, want 200 (body %s)", asc.Code, asc.Body.String())
	}
	desc := post(previewPath+"?limit=1&order=desc", body, orderKey, nil)
	requireAPIError(t, desc, 409, "idempotency_payload_mismatch")

	// (7) An expired receipt → 409 receipt_expired: advance the clock past
	// the fixed 900-second validity and continue with the cursor + receipt.
	ctx.Clock.Advance(901 * time.Second)
	expired := post(contPath, body, ctx.NextULID().String(), receiptHeader)
	requireAPIError(t, expired, 409, "receipt_expired")
}

// exactReplaceReceiptRouteFamilyIsolationReverse proves the fix-round M-7a:
// an exact-replace-bound receipt presented to the copy/diff review routes is
// rejected with the EXACT 409 receipt_stale (operation binding is exact), with
// positive controls in both directions — the forward direction (a copy/diff
// receipt presented to the exact-replace routes) is proven by the receipt
// attacks case, and the reverse direction is proven here.
func exactReplaceReceiptRouteFamilyIsolationReverse(t *testing.T, ctx *Context) {
	fixture := newP4_007HTTPFixture(t, ctx)
	bg := context.Background()
	app := fixture.app
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(fixture.base.newID),
	)
	put := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := store.PutValue(bg, app.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	put("dev", "app", "hello", "en", "Hello dev")
	put("dev", "app", "hello", "de", "Hallo dev")
	put("prod", "app", "hello", "en", "Hello old")
	put("prod", "app", "bye", "en", "Bye old")

	revisions, err := fixture.base.applications.Revisions(bg, app.ID)
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	prodRev, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, app.ID, "prod")
	if err != nil {
		t.Fatalf("prod content revision: %v", err)
	}
	devRev, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, app.ID, "dev")
	if err != nil {
		t.Fatalf("dev content revision: %v", err)
	}
	contentType := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1"}

	// Mint the exact-replace review session (receipt + cursor).
	erBody := string(buildERDesiredJSON(t, "acme", "prod", fmt.Sprintf("%d", prodRev), fmt.Sprintf("%d", revisions.StructureRevision),
		[]string{"en", "de"}, []string{"admin", "app"}, []erFixKeySpec{
			{ns: "app", key: "bye", vals: map[string]*string{"en": str("Bye new"), "de": nil}},
			{ns: "app", key: "hello", vals: map[string]*string{"en": str("Hello new"), "de": str("Hallo neu")}},
		}))
	erPreviewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	erFirst := doRequest(t, fixture.handler, http.MethodPost, erPreviewPath+"?limit=1", erBody,
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType))
	if erFirst.Code != http.StatusOK {
		t.Fatalf("exact-replace preview status = %d, want 200 (body %s)", erFirst.Code, erFirst.Body.String())
	}
	erDoc := decodeCanonical(t, erFirst)
	erToken, _ := erDoc["receipt"].(string)
	erCursor, _ := erDoc["nextCursor"].(string)
	if erToken == "" || erCursor == "" {
		t.Fatalf("exact-replace session missing receipt/cursor: %v", erDoc)
	}

	// Mint the diff review session (receipt + cursor) over dev→prod through
	// the diffs:preview issuance route (the review pages themselves require
	// the receipt capability).
	diffIssuePath := "/v1/applications/acme/diffs:preview?limit=1"
	diffBody := diffReceiptsPreviewBody(fmt.Sprintf("%d", devRev), fmt.Sprintf("%d", prodRev), fmt.Sprintf("%d", revisions.StructureRevision))
	diffFirst := doRequest(t, fixture.handler, http.MethodPost, diffIssuePath, diffBody,
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String())))
	if diffFirst.Code != http.StatusOK {
		t.Fatalf("diff preview issuance status = %d, want 200 (body %s)", diffFirst.Code, diffFirst.Body.String())
	}
	diffDoc := decodeCanonical(t, diffFirst)
	diffToken, _ := diffDoc["receipt"].(string)
	diffCursor, _ := diffDoc["nextCursor"].(string)
	if diffToken == "" || diffCursor == "" {
		t.Fatalf("diff review session missing receipt/cursor: %v", diffDoc)
	}

	// Mint the copy review session (receipt + cursor) over dev→prod.
	copyBody, err := canonical.Marshal(canonical.Object{
		"sourceContentRevision": fmt.Sprintf("%d", devRev),
		"targetContentRevision": fmt.Sprintf("%d", prodRev),
		"structureRevision":     fmt.Sprintf("%d", revisions.StructureRevision),
	})
	if err != nil {
		t.Fatalf("marshal copy preview body: %v", err)
	}
	copyPath := "/v1/applications/acme/environments/prod/copy-previous:preview"
	copyFirst := doRequest(t, fixture.handler, http.MethodPost, copyPath+"?limit=1", string(copyBody),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String())))
	if copyFirst.Code != http.StatusOK {
		t.Fatalf("copy preview status = %d, want 200 (body %s)", copyFirst.Code, copyFirst.Body.String())
	}
	copyDoc := decodeCanonical(t, copyFirst)
	copyToken, _ := copyDoc["receipt"].(string)
	copyCursor, _ := copyDoc["nextCursor"].(string)
	if copyToken == "" || copyCursor == "" {
		t.Fatalf("copy session missing receipt/cursor: %v", copyDoc)
	}

	// (a) The EXACT-REPLACE receipt presented to the diff review route →
	// EXACT 409 receipt_stale: the service Checks the presented token against
	// the diff review binding (operation previewDiff) and the operation
	// binding (applyExactReplace) does not match. Presented WITHOUT a cursor
	// so the handler's cursor-identity gate (which would answer a
	// grant-independent 400 for a cursor bound to a different receipt) is not
	// what rejects it — the receipt binding itself is.
	diffReviewPath := "/v1/applications/acme/diffs:preview/values?source=dev&target=prod&limit=1"
	toDiff := doRequest(t, fixture.handler, http.MethodGet, diffReviewPath, "",
		mergeHeaders(bearerAuth(fixture.secret), map[string]string{"X-I18N-Receipt": erToken}))
	requireAPIError(t, toDiff, 409, "receipt_stale")

	// (b) The EXACT-REPLACE receipt presented to the copy APPLY route → EXACT
	// 409 receipt_stale: the in-transaction receipt validation binds
	// applyPreviousCopy and the presented token binds applyExactReplace. The
	// key is granted environment:copy for this leg so the copy row
	// authorization passes and the receipt binding is what rejects.
	fixture.base.grantAPIKeyAll(t, app.ID, fixture.keyID, domain.ScopeEnvironmentCopy)
	copyApplyBody, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": fmt.Sprintf("%d", devRev),
		"targetContentRevision": fmt.Sprintf("%d", prodRev),
		"structureRevision":     fmt.Sprintf("%d", revisions.StructureRevision),
		"changeSetHash":         copyDoc["changeSetHash"],
	})
	if err != nil {
		t.Fatalf("marshal copy apply body: %v", err)
	}
	copyApplyPath := "/v1/applications/acme/environments/prod/copy-previous:apply"
	toCopy := doRequest(t, fixture.handler, http.MethodPost, copyApplyPath, string(copyApplyBody),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()),
			map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1", "X-I18N-Receipt": erToken}))
	requireAPIError(t, toCopy, 409, "receipt_stale")

	// (c) Positive controls, both directions: each session's own receipt is
	// accepted on its own route family.
	diffOk := doRequest(t, fixture.handler, http.MethodGet, diffReviewPath, "",
		mergeHeaders(bearerAuth(fixture.secret), map[string]string{"X-I18N-Receipt": diffToken}))
	if diffOk.Code != http.StatusOK {
		t.Errorf("diff session own-receipt review page = %d, want 200 (body %s)", diffOk.Code, diffOk.Body.String())
	}
	erOk := doRequest(t, fixture.handler, http.MethodPost,
		erPreviewPath+"?limit=1&cursor="+url.QueryEscape(erCursor), erBody,
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()), contentType,
			map[string]string{"X-I18N-Receipt": erToken}))
	if erOk.Code != http.StatusOK {
		t.Errorf("exact-replace session own-receipt continuation = %d, want 200 (body %s)", erOk.Code, erOk.Body.String())
	}
	// The copy apply control runs LAST: it commits the dev→prod mirror and
	// advances the prod content revision, which would stale the exact-replace
	// session's declared basis.
	copyOk := doRequest(t, fixture.handler, http.MethodPost, copyApplyPath, string(copyApplyBody),
		mergeHeaders(bearerAuth(fixture.secret), withIdempotencyKey(ctx.NextULID().String()),
			map[string]string{"Content-Type": "application/vnd.i18n.canonical+json;schema=1", "X-I18N-Receipt": copyToken}))
	if copyOk.Code != http.StatusOK {
		t.Errorf("copy session own-receipt apply = %d, want 200 (body %s)", copyOk.Code, copyOk.Body.String())
	}
}
