package translationapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/translations"
)

// This file adds the P4-006 fix round proving tests for coordinator ruling
// O-1 (ADR-0055 §24): the copy-apply write route keeps the R-O concurrency
// semaphore and the per-subject rate bucket but does NOT inherit the
// read-calibrated export timeout. The preview route (the read-heavy
// timeout-inheriting sibling) serves as the positive control in both tests:
// the same armed overload state that poisoned a preview must leave the apply
// untouched.
//
// The routes fixture grew the production outbox appender and the tx-bound
// cache-less EngineOn factory (handler_routes_test.go, additive) plus the
// environment:copy grant, so the apply route is exercisable end to end here
// for the first time.

// copyPreviewWire is the subset of the registered CopyPreview response
// envelope the apply request needs (the client sees only this document).
type copyPreviewWire struct {
	Receipt               string `json:"receipt"`
	SourceContentRevision string `json:"sourceContentRevision"`
	TargetContentRevision string `json:"targetContentRevision"`
	StructureRevision     string `json:"structureRevision"`
	ChangeSetHash         string `json:"changeSetHash"`
}

// copyPreviewPath / copyApplyPath render the registered route templates for
// the fixture's application with target environment prod (whose immediate
// predecessor in the linear order is dev).
func copyPreviewPath(fixture *routesFixture) string {
	return "/v1/applications/" + fixture.application.Slug + "/environments/prod/copy-previous:preview"
}

func copyApplyPath(fixture *routesFixture) string {
	return "/v1/applications/" + fixture.application.Slug + "/environments/prod/copy-previous:apply"
}

// validCopyPreviewBody renders a schema-valid CopyPreviewRequest body whose
// declared revisions match the current state, resolved through a fresh
// service-level PlanPreviousCopy read (the same pattern validPreviewBody
// uses with DiffEnvironments). The plan read is pure — it consumes no
// idempotency key and writes no record.
func validCopyPreviewBody(t *testing.T, fixture *routesFixture) string {
	t.Helper()
	plan, err := fixture.service.PlanPreviousCopy(context.Background(), fixture.actor, translations.CopyPlanCommand{
		ApplicationSlug:       fixture.application.Slug,
		TargetEnvironmentSlug: "prod",
		SourceEnvironmentSlug: "dev",
	})
	if err != nil {
		t.Fatalf("PlanPreviousCopy: %v", err)
	}
	return fmt.Sprintf(`{"sourceContentRevision":%q,"targetContentRevision":%q,"structureRevision":%q}`,
		plan.SourceVector.ContentRevision, plan.TargetVector.ContentRevision, plan.TargetVector.StructureRevision)
}

// parseCopyPreview asserts the 200 and decodes the CopyPreview envelope fields
// the apply request is built from.
func parseCopyPreview(t *testing.T, recorder *httptest.ResponseRecorder) copyPreviewWire {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("copy preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var wire copyPreviewWire
	if err := json.Unmarshal(recorder.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode copy preview envelope: %v", err)
	}
	if wire.Receipt == "" || wire.SourceContentRevision == "" || wire.TargetContentRevision == "" ||
		wire.StructureRevision == "" || wire.ChangeSetHash == "" {
		t.Fatalf("copy preview envelope missing required fields: %+v", wire)
	}
	return wire
}

// copyApplyWireBody marshals the registered copy-apply-v1 canonical body from
// the preview response fields alone — exactly what a client that only ever
// saw the wire documents can send (mirrors the conformance fixture's
// copyApplyBody, which builds from the service-level plan).
func copyApplyWireBody(t *testing.T, preview copyPreviewWire) string {
	t.Helper()
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": preview.SourceContentRevision,
		"targetContentRevision": preview.TargetContentRevision,
		"structureRevision":     preview.StructureRevision,
		"changeSetHash":         preview.ChangeSetHash,
	})
	if err != nil {
		t.Fatalf("marshal copy-apply body: %v", err)
	}
	return string(raw)
}

// copyApplyRequest performs one authenticated apply request with the
// registered canonical media type and the X-I18N-Receipt capability header
// (routesRequest only sets application/json, which the apply route refuses).
func (f *routesFixture) copyApplyRequest(t testing.TB, path, body, receipt, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "https://example.test"+path, strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	request.Header.Set("Authorization", "Bearer "+f.secret)
	request.Header.Set("Content-Type", "application/vnd.i18n.canonical+json;schema=1")
	request.Header.Set("X-I18N-Receipt", receipt)
	if idemKey != "" {
		request.Header.Set("Idempotency-Key", idemKey)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	return recorder
}

// reseedDevDifference writes one new dev value so the next copy plan is
// non-empty after a previous apply already mirrored dev onto prod.
func reseedDevDifference(t *testing.T, fixture *routesFixture, key string) {
	t.Helper()
	if _, err := fixture.service.PutValue(context.Background(), fixture.actor, translations.PutValueCommand{
		ApplicationSlug: fixture.application.Slug,
		EnvironmentSlug: "dev",
		NamespaceSlug:   "app",
		Key:             key,
		Locale:          "en",
		Value:           "reseeded",
		IdempotencyKey:  fixture.nextKey(),
	}); err != nil {
		t.Fatalf("reseed dev/%s: %v", key, err)
	}
}

// assertOverloadedEnvelope asserts the registered 503 overloaded envelope:
// status, code, retryable, the Retry-After header, and retryAfterSeconds.
func assertOverloadedEnvelope(t *testing.T, recorder *httptest.ResponseRecorder, context string) {
	t.Helper()
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("%s status = %d, want 503 (body %s)", context, recorder.Code, recorder.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s: decode error envelope: %v", context, err)
	}
	if envelope.Error.Code != CodeOverloaded {
		t.Errorf("%s code = %q, want %q", context, envelope.Error.Code, CodeOverloaded)
	}
	if !envelope.Error.Retryable {
		t.Errorf("%s retryable = false, want true", context)
	}
	wantRetryAfter := strconv.Itoa(int(config.DefaultOverloadRetryAfterSeconds))
	if got := recorder.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("%s Retry-After header = %q, want %s", context, got, wantRetryAfter)
	}
	if envelope.Error.RetryAfterSeconds != int(config.DefaultOverloadRetryAfterSeconds) {
		t.Errorf("%s retryAfterSeconds = %d, want %d", context, envelope.Error.RetryAfterSeconds, int(config.DefaultOverloadRetryAfterSeconds))
	}
}

// TestApplyRouteOverloadControlsO1 proves coordinator ruling O-1 on the
// mounted routes (ADR-0055 §24):
//
//   - the apply keeps the concurrency semaphore: with the single slot
//     drained, the apply answers the registered 503 overloaded + Retry-After
//     and writes no idempotency record (the gate fires before the primitive);
//   - the apply does NOT inherit the export timeout: with the injected
//     deadline-context builder armed (pre-fired deadline), a preview — which
//     inherits the timeout — fails, while the very same armed state leaves
//     the apply untouched: the builder is never invoked for the apply request
//     and the apply completes 200 end to end.
//
// The disarmed legs are the controls proving every failure above came from
// the armed overload state, not a broken fixture.
func TestApplyRouteOverloadControlsO1(t *testing.T) {
	// The injected deadline-context builder: every timeout-inheriting route
	// receives a manualDeadlineContext (the diff_timeout_test.go seam); armed
	// pre-fires it so any route that inherits the export timeout is poisoned
	// from its first context-bound operation. Everything runs synchronously on
	// the test goroutine (ServeHTTP), so plain ints are race-free here.
	armed := false
	builderCalls := 0
	builder := func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
		builderCalls++
		deadline := newManualDeadlineContext(parent)
		if armed {
			deadline.fire()
		}
		return deadline, func() {}
	}
	sem := overload.NewSemaphore(1)
	fixture := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithExportConcurrencyLimit(sem),
		WithExportTimeout(time.Hour), // real production option; the builder controls the deadline
		WithExportTimeoutContext(builder),
	)
	seedPreviewDiffEnvironments(t, fixture)
	previewPath := copyPreviewPath(fixture)
	applyPath := copyApplyPath(fixture)

	// Leg 1 (control): disarmed preview answers 200 and yields the receipt,
	// revisions, and change-set hash the first apply is built from.
	preview1 := parseCopyPreview(t, fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey()))
	applyBody1 := copyApplyWireBody(t, preview1)

	// Leg 2: with the semaphore's single slot drained, the apply answers 503
	// overloaded + Retry-After and writes no idempotency record — the
	// semaphore gate fires before the idempotency primitive is entered.
	idemBefore := countRows(t, fixture, "idempotency_records")
	key1 := fixture.nextKey()
	if !sem.Acquire() {
		t.Fatalf("drain the semaphore: Acquire returned false on a fresh semaphore")
	}
	shed := fixture.copyApplyRequest(t, applyPath, applyBody1, preview1.Receipt, key1)
	sem.Release()
	assertOverloadedEnvelope(t, shed, "semaphore-shed apply")
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore {
		t.Errorf("idempotency records after shed apply = %d, want unchanged %d (the gate fired before the primitive)", n, idemBefore)
	}

	// Leg 3 (control): with the slot released, the SAME key + receipt + body
	// retry re-executes and answers 200 — the shed 503 recorded nothing, so
	// the retry is a fresh first execution, not a replay of a recorded
	// failure.
	retried := fixture.copyApplyRequest(t, applyPath, applyBody1, preview1.Receipt, key1)
	if retried.Code != http.StatusOK {
		t.Fatalf("released-semaphore apply retry status = %d, want 200 (body %s)", retried.Code, retried.Body.String())
	}
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore+1 {
		t.Errorf("idempotency records after retry = %d, want %d (exactly one fresh first execution)", n, idemBefore+1)
	}

	// The leg-3 apply mirrored dev onto prod; reseed one dev difference so
	// the next plan (and apply) is non-empty.
	reseedDevDifference(t, fixture, "k5")

	// Leg 4 (positive control): armed, a preview — which inherits the export
	// timeout — invokes the builder and fails on the pre-fired deadline. This
	// proves the builder is wired and genuinely poisoning, so leg 6's
	// untouched apply is meaningful.
	armed = true
	callsBefore := builderCalls
	armedPreview := fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey())
	if builderCalls == callsBefore {
		t.Fatalf("armed preview never invoked the timeout builder — the positive control is void")
	}
	// The pre-fired deadline poisons the preview's first context-bound read
	// (the application resolution), which the infrastructure-error mapping
	// answers with the registered 503 database_unavailable — pinned exactly so
	// the positive control cannot silently degrade into a different failure.
	if armedPreview.Code != http.StatusServiceUnavailable {
		t.Fatalf("armed preview status = %d, want 503 (body %s)", armedPreview.Code, armedPreview.Body.String())
	}
	var armedEnvelope errorEnvelope
	if err := json.Unmarshal(armedPreview.Body.Bytes(), &armedEnvelope); err != nil {
		t.Fatalf("armed preview: decode error envelope: %v", err)
	}
	if armedEnvelope.Error.Code != CodeDatabaseUnavailable {
		t.Errorf("armed preview code = %q, want %q (the pre-fired deadline poisoning the first context-bound read)", armedEnvelope.Error.Code, CodeDatabaseUnavailable)
	}
	armed = false

	// Leg 5 (control): disarmed, the preview answers 200 again and yields the
	// fresh receipt + revisions + hash for the second apply.
	preview2 := parseCopyPreview(t, fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey()))
	applyBody2 := copyApplyWireBody(t, preview2)

	// Leg 6 (CORE O-1 PROOF): armed, the apply request never invokes the
	// deadline-context builder and completes 200 end to end. Had the apply
	// inherited the export timeout, the builder would have run and the
	// pre-fired deadline would have poisoned the apply exactly like the leg-4
	// preview.
	armed = true
	callsBefore = builderCalls
	applied := fixture.copyApplyRequest(t, applyPath, applyBody2, preview2.Receipt, fixture.nextKey())
	if builderCalls != callsBefore {
		t.Errorf("the apply route invoked the export-timeout builder (%d new calls) — the apply inherits the read-calibrated export timeout, ruling O-1 violated", builderCalls-callsBefore)
	}
	if applied.Code != http.StatusOK {
		t.Fatalf("armed apply status = %d, want 200 (body %s) — the apply must not inherit the export timeout", applied.Code, applied.Body.String())
	}
	armed = false
}

// TestApplyRouteRateBucketRetainedO1 proves the second retained overload
// control of ruling O-1: the per-subject rate bucket still gates the apply
// route (the handler's checkPreviewRateLimit call is unchanged by the
// acquireApplyControls restructure). The bucket runs over a CONSTANT clock —
// no refill, no idle reap — so exactly `burst` requests per subject are
// allowed, deterministically: preview, apply, preview consume the three
// tokens, and the fourth request (an apply) answers the registered 429
// rate_limited + Retry-After before the idempotency primitive is entered.
func TestApplyRouteRateBucketRetainedO1(t *testing.T) {
	frozen := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	bucket := overload.NewBucketManager(1, 3, time.Hour, func() time.Time { return frozen })
	fixture := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil,
		WithExportRateLimit(bucket),
	)
	seedPreviewDiffEnvironments(t, fixture)
	previewPath := copyPreviewPath(fixture)
	applyPath := copyApplyPath(fixture)

	// Token 1: preview.
	preview1 := parseCopyPreview(t, fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey()))
	// Token 2: apply (consumes the receipt, writes the record + outbox event).
	applied := fixture.copyApplyRequest(t, applyPath, copyApplyWireBody(t, preview1), preview1.Receipt, fixture.nextKey())
	if applied.Code != http.StatusOK {
		t.Fatalf("first apply status = %d, want 200 (body %s)", applied.Code, applied.Body.String())
	}
	reseedDevDifference(t, fixture, "k5")
	// Token 3: preview.
	preview2 := parseCopyPreview(t, fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey()))

	// Token 4 (denied): the apply answers 429 rate_limited + Retry-After and
	// writes no idempotency record — the rate gate fires after authorization
	// and before the service.
	idemBefore := countRows(t, fixture, "idempotency_records")
	limited := fixture.copyApplyRequest(t, applyPath, copyApplyWireBody(t, preview2), preview2.Receipt, fixture.nextKey())
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited apply status = %d, want 429 (body %s)", limited.Code, limited.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(limited.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Error.Code != CodeRateLimited {
		t.Errorf("code = %q, want %q", envelope.Error.Code, CodeRateLimited)
	}
	if !envelope.Error.Retryable {
		t.Errorf("retryable = false, want true")
	}
	wantRetryAfter := strconv.Itoa(int(config.DefaultOverloadRetryAfterSeconds))
	if got := limited.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("Retry-After header = %q, want %s", got, wantRetryAfter)
	}
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore {
		t.Errorf("idempotency records after rate-limited apply = %d, want unchanged %d (the gate fired before the primitive)", n, idemBefore)
	}
}

// TestApplyRouteInTxDeniedCarriesNoReplayHeaders proves the registered
// x-api008-replay-contract rule at the wire level (P4-006 final cleanup): a
// FRESH in-transaction authorization denial (ruling G-2 — the caller's
// environment:copy grant is revoked inside the window between the
// pre-primitive authorization and the apply transaction via the before-tx
// hook, and the in-tx cache-less revalidation reads the fresh revoked state
// through the tx) answers 403 permission_denied as an error-media structured
// error WITHOUT any replay headers. permission_denied is a
// freshStructuredErrorOnlyCodes case in the registered contract, whose rule
// requires such cases to remain "error-media structured errors without
// replay headers" (pre-record responses may omit all idempotency headers).
// The denial records nothing, and the re-granted same-key retry is a fresh
// 200 execution — not a replayed 403.
func TestApplyRouteInTxDeniedCarriesNoReplayHeaders(t *testing.T) {
	var fixture *routesFixture
	revoked := false
	beforeTx := func(context.Context) {
		if revoked {
			return
		}
		revoked = true
		// Revoke the caller's environment:copy grant inside the window
		// between the pre-primitive authorization and the apply transaction
		// (the hook fires after both, immediately before DoTx).
		if err := fixture.apiKeys.RevokeGrant(context.Background(), fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentCopy); err != nil {
			t.Errorf("hook revoke: %v", err)
		}
	}
	fixture = newRoutesFixtureWithHooks(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		nil, beforeTx)
	seedPreviewDiffEnvironments(t, fixture)
	previewPath := copyPreviewPath(fixture)
	applyPath := copyApplyPath(fixture)

	// Preview with the grant valid — yields the receipt + body for the apply.
	preview1 := parseCopyPreview(t, fixture.routesRequest(t, http.MethodPost, previewPath,
		validCopyPreviewBody(t, fixture), fixture.nextKey()))
	applyBody := copyApplyWireBody(t, preview1)
	key1 := fixture.nextKey()

	// The in-tx denied apply: the edge gate and the pre-primitive
	// authorization pass (the grant is still valid when they run), the
	// before-tx hook revokes environment:copy, and the in-tx cache-less
	// revalidation denies — a FRESH 403, aborted without recording (G-2).
	idemBefore := countRows(t, fixture, "idempotency_records")
	eventsBefore := countRows(t, fixture, "outbox_events")
	denied := fixture.copyApplyRequest(t, applyPath, applyBody, preview1.Receipt, key1)
	if !revoked {
		t.Fatal("the before-tx hook never fired — the in-tx revalidation window was not exercised")
	}
	if denied.Code != http.StatusForbidden {
		t.Fatalf("in-tx denied apply status = %d, want 403 (body %s)", denied.Code, denied.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(denied.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Error.Code != CodePermissionDenied {
		t.Errorf("code = %q, want %q", envelope.Error.Code, CodePermissionDenied)
	}
	// The registered contract (api/openapi/v1/openapi.json
	// x-api008-replay-contract): permission_denied is a
	// freshStructuredErrorOnlyCodes case → no replay headers on a fresh
	// unrecorded rejection.
	for _, header := range []string{"Idempotency-Replayed", "Idempotency-Payload-Hash", "Idempotency-Expires-At"} {
		if got := denied.Header().Get(header); got != "" {
			t.Errorf("header %s = %q, want ABSENT (a fresh unrecorded rejection carries no replay headers)", header, got)
		}
	}
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore {
		t.Errorf("idempotency records = %d, want unchanged %d (the in-tx denial aborted without recording)", n, idemBefore)
	}
	if n := countRows(t, fixture, "outbox_events"); n != eventsBefore {
		t.Errorf("outbox events = %d, want unchanged %d (zero writes)", n, eventsBefore)
	}

	// Re-grant + same-key retry: a FRESH 200 execution — the aborted attempt
	// left no durable record, so the retry re-elects and executes instead of
	// replaying a recorded 403 (the outbox event count is the execution
	// counter). The denied attempt did not consume the receipt.
	if _, err := fixture.apiKeys.Grant(context.Background(), fixture.application.ID, fixture.keyID, domain.ScopeEnvironmentCopy); err != nil {
		t.Fatalf("re-grant: %v", err)
	}
	retried := fixture.copyApplyRequest(t, applyPath, applyBody, preview1.Receipt, key1)
	if retried.Code != http.StatusOK {
		t.Fatalf("re-granted same-key retry status = %d, want 200 (body %s) — the fresh 403 must not have been recorded", retried.Code, retried.Body.String())
	}
	if n := countRows(t, fixture, "outbox_events"); n != eventsBefore+1 {
		t.Errorf("outbox events after retry = %d, want %d (exactly one fresh execution)", n, eventsBefore+1)
	}
}
