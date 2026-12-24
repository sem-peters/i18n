package translationapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
)

// This file pins the P4-007 FIX-ROUND HTTP-wire rulings on the mounted
// exact-replace routes:
//   - TestExactReplaceRouteOrderingM1 — ruling M-1: authn + path-scoped
//     authorization BEFORE any body read, the overload controls before the
//     body read, the DEDICATED small body-buffering bound (not the export
//     semaphore), the during-read ceiling, and the error Details plumbing.
//   - TestExactReplaceApplyRouteInTxDeniedCarriesNoReplayHeaders — ruling
//     M-7b: the in-tx authorization denial answers a fresh 403 with NO replay
//     headers, zero records, and a re-grant same-key retry re-executes.

// erWireRequest performs one request against the mounted routes with the
// exact-replace canonical content type and optional extra headers.
func erWireRequest(t *testing.T, fixture *routesFixture, method, path, body, idemKey string, headers map[string]string, authenticated bool) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	if authenticated {
		request.Header.Set("Authorization", "Bearer "+fixture.secret)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/vnd.i18n.canonical+json;schema=1")
	}
	if idemKey != "" {
		request.Header.Set("Idempotency-Key", idemKey)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	fixture.handler.ServeHTTP(recorder, request)
	return recorder
}

// erDecodeError decodes the structured error envelope from a response.
func erDecodeError(t *testing.T, recorder *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body %s)", err, recorder.Body.String())
	}
	return envelope
}

// erValidPayload builds a canonical desired-state payload for the routes
// fixture's standard structure (locales en+de in application order, the single
// app namespace) declaring the current prod basis, with the given per-key
// value maps rendered exactly as supplied.
func erValidPayload(t *testing.T, fixture *routesFixture, keys map[string]map[string]*string) string {
	t.Helper()
	bg := context.Background()
	diff, err := fixture.service.DiffEnvironments(bg, fixture.actor, translations.DiffCommand{
		ApplicationSlug:       fixture.application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments: %v", err)
	}
	keyNames := make([]string, 0, len(keys))
	for name := range keys {
		keyNames = append(keyNames, name)
	}
	// ASCII sort (canonical key order).
	for i := 1; i < len(keyNames); i++ {
		for j := i; j > 0 && keyNames[j] < keyNames[j-1]; j-- {
			keyNames[j], keyNames[j-1] = keyNames[j-1], keyNames[j]
		}
	}
	keyObjects := make([]any, 0, len(keyNames))
	for _, name := range keyNames {
		values := canonical.Object{}
		for locale, cell := range keys[name] {
			if cell == nil {
				values[locale] = nil
			} else {
				values[locale] = *cell
			}
		}
		keyObjects = append(keyObjects, canonical.Object{"key": name, "values": values})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": fixture.application.Slug, "environment": "prod"},
		"expectedContentRevision":   diff.TargetVector.ContentRevision,
		"expectedStructureRevision": diff.TargetVector.StructureRevision,
		"locales":                   []string{"en", "de"},
		"namespaces":                []any{canonical.Object{"slug": "app", "keys": keyObjects}},
	})
	if err != nil {
		t.Fatalf("marshal desired payload: %v", err)
	}
	return string(raw)
}

// erStr returns a *string helper for value maps.
func erStr(s string) *string { return &s }

// erDecodeDoc decodes a canonical JSON response document into a map.
func erDecodeDoc(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode response document: %v (body %s)", err, recorder.Body.String())
	}
	return doc
}

// TestExactReplaceRouteOrderingM1 pins the fix-round ruling M-1 request
// ordering on both exact-replace routes (recorded in ADR-0056):
//
//  1. authn + path-scoped authorization FIRST — an unauthenticated caller
//     with a malformed body answers 401 authentication_required and an
//     unauthorized caller answers 403 permission_denied, NEVER the parse
//     400 (the body is never read for them);
//  2. the strict parse runs AFTER the gate — the same malformed body with
//     valid credentials answers its registered 400;
//  3. the DEDICATED small body-buffering bound (default 4 slots, configured
//     here to 1) sheds load with 503 overloaded + Retry-After before the
//     body read and writes no idempotency record; releasing the slot lets
//     the same-key retry execute fresh — on BOTH routes;
//  4. the wire ceiling is enforced DURING the read at the configured cap
//     (over-cap → 413 payload_too_large; a valid under-cap payload is
//     accepted);
//  5. the DFF-007 completeness rejection carries the registered error-v1
//     Details {field, reason, message} on the wire — the reason a machine
//     token matching the schema pattern, naming only the client's own
//     payload.
func TestExactReplaceRouteOrderingM1(t *testing.T) {
	sem := overload.NewSemaphore(1)
	fixture := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithExactReplaceBodyConcurrencyLimit(sem),
	)
	seedPreviewDiffEnvironments(t, fixture)
	bg := context.Background()
	// The AUTH-003 exact-replace row grant for the service-level
	// authorization (the edge gate needs only content.read, which the
	// fixture key already holds).
	if _, err := fixture.apiKeys.Grant(bg, fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentExactReplace); err != nil {
		t.Fatalf("grant environment.exact-replace: %v", err)
	}
	// ADR-0035 §6 invalidation wiring: the engine runs with its decision
	// cache enabled, so the post-setup grant must invalidate before it is
	// exercised.
	fixture.engine.InvalidateAll()
	previewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	applyPath := "/v1/applications/acme/environments/prod/exact-replace:apply"

	validBody := erValidPayload(t, fixture, map[string]map[string]*string{
		"hello": {"en": erStr("Hello new"), "de": erStr("Hallo neu")},
	})
	// A schema-invalid body: an unknown top-level field appended to an
	// otherwise valid payload.
	badBody := strings.TrimSuffix(validBody, "}") + `,"unexpected":true}`

	// (1a) Unauthenticated + malformed body → 401 authentication_required,
	// NOT the parse 400: authn runs before any body read.
	recorder := erWireRequest(t, fixture, http.MethodPost, previewPath, badBody, fixture.nextKey(), nil, false)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated malformed preview status = %d, want 401 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != "authentication_required" {
		t.Errorf("unauthenticated code = %q, want authentication_required", envelope.Error.Code)
	}

	// (1b) Authenticated but unauthorized (a key with no content.read on the
	// target) + malformed body → 403 permission_denied, NOT the parse 400.
	_, noReadSecret, err := fixture.apiKeys.Create(bg, fixture.application.ID, "no-read", "suite", nil)
	if err != nil {
		t.Fatalf("create no-read key: %v", err)
	}
	noReadFixture := *fixture
	noReadFixture.secret = noReadSecret
	recorder = erWireRequest(t, &noReadFixture, http.MethodPost, previewPath, badBody, fixture.nextKey(), nil, true)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unauthorized malformed preview status = %d, want 403 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != CodePermissionDenied {
		t.Errorf("unauthorized code = %q, want %q", envelope.Error.Code, CodePermissionDenied)
	}

	// (1c) APPLY-route mirror of (1a): unauthenticated + malformed body → 401
	// on the apply route too (round-2 D-44: the ordering pin previously ran
	// its 401/403 legs on the preview route only; the apply handler's gate
	// order is symmetric — authn+authz precede the body read and the receipt
	// validation, so no receipt header is needed for these legs).
	recorder = erWireRequest(t, fixture, http.MethodPost, applyPath, badBody, fixture.nextKey(), nil, false)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated malformed apply status = %d, want 401 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != "authentication_required" {
		t.Errorf("unauthenticated apply code = %q, want authentication_required", envelope.Error.Code)
	}

	// (1d) APPLY-route mirror of (1b): no-read key + malformed body → 403.
	recorder = erWireRequest(t, &noReadFixture, http.MethodPost, applyPath, badBody, fixture.nextKey(), nil, true)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unauthorized malformed apply status = %d, want 403 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != CodePermissionDenied {
		t.Errorf("unauthorized apply code = %q, want %q", envelope.Error.Code, CodePermissionDenied)
	}

	// (2) Control: the same malformed body with valid credentials → the
	// registered parse 400 unknown_field (the parse runs after the gate).
	recordsBefore := countRows(t, fixture, "idempotency_records")
	recorder = erWireRequest(t, fixture, http.MethodPost, previewPath, badBody, fixture.nextKey(), nil, true)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("authorized malformed preview status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != CodeUnknownField {
		t.Errorf("authorized malformed code = %q, want %q", envelope.Error.Code, CodeUnknownField)
	}
	if got := countRows(t, fixture, "idempotency_records"); got != recordsBefore {
		t.Errorf("idempotency records = %d, want %d (the parse rejection writes nothing)", got, recordsBefore)
	}

	// (5) The completeness rejection carries the registered error-v1 Details
	// on the wire: a key whose values map omits a payload locale.
	omittedBody := erValidPayload(t, fixture, map[string]map[string]*string{
		"hello": {"en": erStr("Hello new")}, // de omitted from the values map
	})
	recorder = erWireRequest(t, fixture, http.MethodPost, previewPath, omittedBody, fixture.nextKey(), nil, true)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("omitted-locale preview status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
	envelope := erDecodeError(t, recorder)
	if envelope.Error.Code != CodeDesiredStateIncomplete {
		t.Errorf("omitted-locale code = %q, want %q", envelope.Error.Code, CodeDesiredStateIncomplete)
	}
	if len(envelope.Error.Details) != 1 {
		t.Fatalf("omitted-locale details = %+v, want exactly one detail", envelope.Error.Details)
	}
	detail := envelope.Error.Details[0]
	if !strings.Contains(detail.Field, "hello") {
		t.Errorf("detail field = %q, want it to name the client's own key position", detail.Field)
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`).MatchString(detail.Reason) {
		t.Errorf("detail reason = %q, want the error-v1 machine token pattern", detail.Reason)
	}
	if detail.Reason != "omits_locale" {
		t.Errorf("detail reason = %q, want omits_locale", detail.Reason)
	}
	if !strings.Contains(detail.Message, "de") {
		t.Errorf("detail message = %q, want it to name the omitted locale de", detail.Message)
	}

	// (3) The DEDICATED body-buffering bound: with its single slot drained,
	// a valid request answers 503 overloaded + Retry-After and writes no
	// idempotency record; releasing the slot lets the same-key retry execute
	// fresh.
	idemBefore := countRows(t, fixture, "idempotency_records")
	key1 := fixture.nextKey()
	if !sem.Acquire() {
		t.Fatalf("drain the body semaphore: Acquire returned false on a fresh semaphore")
	}
	shed := erWireRequest(t, fixture, http.MethodPost, previewPath, validBody, key1, nil, true)
	sem.Release()
	assertOverloadedEnvelope(t, shed, "body-bound-shed preview")
	if got := countRows(t, fixture, "idempotency_records"); got != idemBefore {
		t.Errorf("idempotency records after shed preview = %d, want unchanged %d (the bound fired before the primitive)", got, idemBefore)
	}
	retried := erWireRequest(t, fixture, http.MethodPost, previewPath, validBody, key1, nil, true)
	if retried.Code != http.StatusOK {
		t.Fatalf("released-bound same-key retry status = %d, want 200 (body %s)", retried.Code, retried.Body.String())
	}
	if got := countRows(t, fixture, "idempotency_records"); got != idemBefore+1 {
		t.Errorf("idempotency records after retry = %d, want %d (exactly one fresh first execution)", got, idemBefore+1)
	}
	// The preview minted a receipt — the apply route legs use it.
	previewDoc := erDecodeDoc(t, retried)
	token, _ := previewDoc["receipt"].(string)
	if token == "" {
		t.Fatalf("preview receipt = %v, want the opaque token", previewDoc["receipt"])
	}

	// (3b) The same dedicated bound on the APPLY route: drain, shed, release,
	// retry.
	applyKey := fixture.nextKey()
	if !sem.Acquire() {
		t.Fatalf("drain the body semaphore (apply): Acquire returned false")
	}
	shedApply := erWireRequest(t, fixture, http.MethodPost, applyPath, validBody, applyKey,
		map[string]string{"X-I18N-Receipt": token}, true)
	sem.Release()
	assertOverloadedEnvelope(t, shedApply, "body-bound-shed apply")
	retriedApply := erWireRequest(t, fixture, http.MethodPost, applyPath, validBody, applyKey,
		map[string]string{"X-I18N-Receipt": token}, true)
	if retriedApply.Code != http.StatusOK {
		t.Fatalf("released-bound apply retry status = %d, want 200 (body %s)", retriedApply.Code, retriedApply.Body.String())
	}

	// (4) The wire ceiling is enforced DURING the read at the configured cap.
	capped := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithMaxExactReplaceBodyBytes(1024),
	)
	seedPreviewDiffEnvironments(t, capped)
	if _, err := capped.apiKeys.Grant(bg, capped.application.ID, capped.keyID, domain.ScopeEnvironmentExactReplace); err != nil {
		t.Fatalf("grant environment.exact-replace (capped): %v", err)
	}
	capped.engine.InvalidateAll()
	overCap := strings.Repeat("x", 1025)
	recorder = erWireRequest(t, capped, http.MethodPost, previewPath, overCap, capped.nextKey(), nil, true)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-cap preview status = %d, want 413 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != CodePayloadTooLarge {
		t.Errorf("over-cap code = %q, want %q", envelope.Error.Code, CodePayloadTooLarge)
	}
	// APPLY-route mirror (round-2 D-44): the same configured cap fires during
	// the apply route's read too — every ordering leg now runs on BOTH routes.
	recorder = erWireRequest(t, capped, http.MethodPost, applyPath, overCap, capped.nextKey(), nil, true)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-cap apply status = %d, want 413 (body %s)", recorder.Code, recorder.Body.String())
	}
	if envelope := erDecodeError(t, recorder); envelope.Error.Code != CodePayloadTooLarge {
		t.Errorf("over-cap apply code = %q, want %q", envelope.Error.Code, CodePayloadTooLarge)
	}
	// A valid payload under the cap is accepted (the ceiling does not
	// reject legitimate near-cap bodies).
	cappedBody := erValidPayload(t, capped, map[string]map[string]*string{
		"hello": {"en": erStr("Hello new"), "de": erStr("Hallo neu")},
	})
	if len(cappedBody) > 1024 {
		t.Fatalf("valid payload %d bytes exceeds the 1024 cap — shrink the fixture payload", len(cappedBody))
	}
	recorder = erWireRequest(t, capped, http.MethodPost, previewPath, cappedBody, capped.nextKey(), nil, true)
	if recorder.Code != http.StatusOK {
		t.Fatalf("under-cap valid preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// TestExactReplaceApplyRouteInTxDeniedCarriesNoReplayHeaders pins the
// fix-round ruling M-7b on the mounted apply route (mirroring P4-006's
// TestApplyRouteInTxDeniedCarriesNoReplayHeaders): the edge gate and the
// pre-execution authorization pass, the before-tx hook revokes the caller's
// environment:exact-replace grant, and the in-tx cache-less revalidation
// denies — a FRESH 403 permission_denied with NO replay headers, zero
// idempotency records, zero outbox events, and the receipt NOT consumed; a
// re-grant same-key retry re-executes fresh (200, exactly one outbox event).
func TestExactReplaceApplyRouteInTxDeniedCarriesNoReplayHeaders(t *testing.T) {
	var fixture *routesFixture
	revoked := false
	beforeTx := func(context.Context) {
		if revoked {
			return
		}
		revoked = true
		// Revoke the caller's environment:exact-replace grant inside the
		// window between the pre-execution authorization and the apply
		// transaction (the hook fires after both, immediately before DoTx).
		if err := fixture.apiKeys.RevokeGrant(context.Background(), fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentExactReplace); err != nil {
			t.Errorf("hook revoke: %v", err)
		}
	}
	fixture = newRoutesFixtureWithAllHooks(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil, nil, beforeTx)
	seedPreviewDiffEnvironments(t, fixture)
	bg := context.Background()
	if _, err := fixture.apiKeys.Grant(bg, fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentExactReplace); err != nil {
		t.Fatalf("grant environment.exact-replace: %v", err)
	}
	fixture.engine.InvalidateAll()
	previewPath := "/v1/applications/acme/environments/prod/exact-replace:preview"
	applyPath := "/v1/applications/acme/environments/prod/exact-replace:apply"
	validBody := erValidPayload(t, fixture, map[string]map[string]*string{
		"hello": {"en": erStr("Hello new"), "de": erStr("Hallo neu")},
	})

	// Preview with the grant valid — yields the receipt for the apply.
	previewRecorder := erWireRequest(t, fixture, http.MethodPost, previewPath, validBody, fixture.nextKey(), nil, true)
	if previewRecorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", previewRecorder.Code, previewRecorder.Body.String())
	}
	token, _ := erDecodeDoc(t, previewRecorder)["receipt"].(string)
	if token == "" {
		t.Fatalf("preview receipt = %v, want the opaque token", erDecodeDoc(t, previewRecorder)["receipt"])
	}
	key1 := fixture.nextKey()

	// The in-tx denied apply: fresh 403, no replay headers, zero records.
	idemBefore := countRows(t, fixture, "idempotency_records")
	eventsBefore := countRows(t, fixture, "outbox_events")
	denied := erWireRequest(t, fixture, http.MethodPost, applyPath, validBody, key1,
		map[string]string{"X-I18N-Receipt": token}, true)
	if !revoked {
		t.Fatal("the before-tx hook never fired — the in-tx revalidation window was not exercised")
	}
	if denied.Code != http.StatusForbidden {
		t.Fatalf("in-tx denied apply status = %d, want 403 (body %s)", denied.Code, denied.Body.String())
	}
	envelope := erDecodeError(t, denied)
	if envelope.Error.Code != CodePermissionDenied {
		t.Errorf("code = %q, want %q", envelope.Error.Code, CodePermissionDenied)
	}
	// The registered contract (x-api008-replay-contract):
	// permission_denied is a freshStructuredErrorOnlyCodes case → no replay
	// headers on a fresh unrecorded rejection.
	for _, header := range []string{"Idempotency-Replayed", "Idempotency-Payload-Hash", "Idempotency-Expires-At"} {
		if got := denied.Header().Get(header); got != "" {
			t.Errorf("header %s = %q, want ABSENT (a fresh unrecorded rejection carries no replay headers)", header, got)
		}
	}
	if got := countRows(t, fixture, "idempotency_records"); got != idemBefore {
		t.Errorf("idempotency records = %d, want unchanged %d (the in-tx denial aborted without recording)", got, idemBefore)
	}
	if got := countRows(t, fixture, "outbox_events"); got != eventsBefore {
		t.Errorf("outbox events = %d, want unchanged %d (zero writes)", got, eventsBefore)
	}
	// The receipt was NOT consumed by the aborted apply.
	var consumed *string
	if err := fixture.db.QueryRowContext(bg,
		"SELECT consumed_at FROM receipt_records WHERE operation = ?", "applyExactReplace").Scan(&consumed); err != nil {
		t.Fatalf("read receipt consumption: %v", err)
	}
	if consumed != nil {
		t.Errorf("aborted apply consumed the receipt (consumed_at = %q)", *consumed)
	}

	// Re-grant + same-key retry: a FRESH 200 execution — the aborted attempt
	// left no durable record, so the retry re-elects and executes instead of
	// replaying a recorded 403.
	if _, err := fixture.apiKeys.Grant(bg, fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentExactReplace); err != nil {
		t.Fatalf("re-grant: %v", err)
	}
	fixture.engine.InvalidateAll()
	retried := erWireRequest(t, fixture, http.MethodPost, applyPath, validBody, key1,
		map[string]string{"X-I18N-Receipt": token}, true)
	if retried.Code != http.StatusOK {
		t.Fatalf("re-granted same-key retry status = %d, want 200 (body %s) — the fresh 403 must not have been recorded", retried.Code, retried.Body.String())
	}
	if got := countRows(t, fixture, "outbox_events"); got != eventsBefore+1 {
		t.Errorf("outbox events after retry = %d, want %d (exactly one fresh execution)", got, eventsBefore+1)
	}
}

// TestExactReplaceBodySemaphoreDefault pins NewHandler's DEFAULT dedicated
// exact-replace body-buffering semaphore (P4-007 round-2 D-44, handler.go:281):
// the fix-round M-1 ruling made the 4-slot bound the production default so
// every composition root gets bounded body buffering without extra wiring.
// TestExactReplaceRouteOrderingM1 always injects its own semaphore via
// WithExactReplaceBodyConcurrencyLimit, so deleting the NewHandler default
// line (production → nil → UNBOUNDED body buffering) passed every test before
// this pin. The fixture here passes NO concurrency option, so the default
// must be live; the drain leg executes the bound (4 acquisitions succeed, the
// 5th fails, release re-opens a slot).
func TestExactReplaceBodySemaphoreDefault(t *testing.T) {
	fixture := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil, // no hook, and NO WithExactReplaceBodyConcurrencyLimit option
	)
	sem := fixture.api.exactReplaceBodySemaphore
	if sem == nil {
		t.Fatal("NewHandler default exact-replace body semaphore is nil — production body buffering would be unbounded (the M-1 dedicated bound must default to 4 slots)")
	}
	if got := sem.Capacity(); got != defaultExactReplaceBodyConcurrency {
		t.Errorf("default body semaphore capacity = %d, want %d", got, defaultExactReplaceBodyConcurrency)
	}
	for i := 0; i < defaultExactReplaceBodyConcurrency; i++ {
		if !sem.Acquire() {
			t.Fatalf("acquire %d failed, want success (default capacity %d)", i+1, defaultExactReplaceBodyConcurrency)
		}
	}
	if sem.Acquire() {
		t.Error("acquire beyond the default capacity succeeded, want failure (the dedicated bound is 4 slots)")
	}
	for i := 0; i < defaultExactReplaceBodyConcurrency; i++ {
		sem.Release()
	}
	if !sem.Acquire() {
		t.Error("acquire after release failed, want success (released slots re-open)")
	}
	sem.Release()

	// The option still overrides the default (nil disables; a custom
	// semaphore replaces it) — the M-1 configurability half of the ruling.
	custom := overload.NewSemaphore(7)
	fixture2 := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithExactReplaceBodyConcurrencyLimit(custom),
	)
	if fixture2.api.exactReplaceBodySemaphore != custom {
		t.Error("WithExactReplaceBodyConcurrencyLimit did not replace the default semaphore")
	}
	fixture3 := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithExactReplaceBodyConcurrencyLimit(nil),
	)
	if fixture3.api.exactReplaceBodySemaphore != nil {
		t.Error("WithExactReplaceBodyConcurrencyLimit(nil) did not disable the semaphore")
	}
}
