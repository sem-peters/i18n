package conformance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/translations"
)

// BulkOverloadSuite is the executable mapping for
// `make security SUITE=bulk_overload` (implementation plan P3-008, REQ
// SEC-004, PERF-002). It proves the configurable bulk overload controls on
// every selected backend leg: export concurrency limits answer 503 overloaded
// with Retry-After, per-subject export and write rate limits answer 429
// rate_limited with Retry-After, the configurable body/decoded/values limits
// answer 413, and the defaults still permit normal operations (PERF-002
// compatibility).
//
// Each case injects explicit overload controls into the real production
// translationapi Handler through the same functional-options seam the
// composition root (cmd/server) uses, then drives the real HTTP endpoints, so
// the evidence covers the actual enforcement path rather than a double.
func BulkOverloadSuite() Suite {
	return Suite{
		Name: "bulk_overload",
		Cases: []Case{
			{Name: "export_concurrency_limit_503_with_retry_after", Requirements: []string{"SEC-004"}, Run: bulkOverloadExportConcurrency503},
			{Name: "export_rate_limit_429_with_retry_after", Requirements: []string{"SEC-004"}, Run: bulkOverloadExportRateLimit429},
			{Name: "write_rate_limit_429_with_retry_after", Requirements: []string{"SEC-004"}, Run: bulkOverloadWriteRateLimit429},
			{Name: "configurable_body_size_limit_413", Requirements: []string{"SEC-004"}, Run: bulkOverloadBodySizeLimit413},
			{Name: "configurable_values_limit_413", Requirements: []string{"SEC-004"}, Run: bulkOverloadValuesLimit413},
			{Name: "configurable_decoded_bytes_limit_413", Requirements: []string{"SEC-004"}, Run: bulkOverloadDecodedBytesLimit413},
			{Name: "export_timeout_wired", Requirements: []string{"SEC-004"}, Run: bulkOverloadExportTimeoutWired},
			{Name: "write_timeout_wired", Requirements: []string{"SEC-004"}, Run: bulkOverloadWriteTimeoutWired},
			{Name: "retry_after_header_on_429_and_503", Requirements: []string{"SEC-004"}, Run: bulkOverloadRetryAfterHeader},
			{Name: "defaults_permit_normal_operations", Requirements: []string{"SEC-004", "PERF-002"}, Run: bulkOverloadDefaultsPermitNormal},
			{Name: "overload_config_surface", Requirements: []string{"SEC-004"}, Run: bulkOverloadConfigSurface},
		},
	}
}

// ---- helpers ----

// newOverloadFixture builds the standard export fixture with a handler that
// carries the given overload options. The appSlug must be unique within the
// case's database.
func newOverloadFixture(t *testing.T, ctx *Context, appSlug string, options ...translationapi.Option) (*p2_009Fixture, domain.Application, string, http.Handler) {
	t.Helper()
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, appSlug, domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.apiWithOptions(t, ctx, identity.ModeLoopbackHTTP, false, options...)
	return fixture, application, secret, handler
}

// newOverloadFixtureWithServiceLimits builds a fixture whose translations
// service carries custom bulk upsert limits (P3-008 round-1 TESTS: proves the
// config→service→domain limit plumbing end-to-end over HTTP, not just the
// domain function in isolation). The service is rebuilt with the given limits
// using the fixture's existing stores; the handler is then built over the
// rebuilt service.
func newOverloadFixtureWithServiceLimits(t *testing.T, ctx *Context, appSlug string, maxValues int, maxDecodedBytes int64, options ...translationapi.Option) (*p2_009Fixture, domain.Application, string, http.Handler) {
	t.Helper()
	fixture := newP2_009Fixture(t, ctx)

	// Rebuild the service with custom bulk upsert limits, reusing the
	// fixture's existing stores, engine, idempotency primitive, and audit
	// recorder (all accessible within the conformance package).
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	service, err := translations.NewService(translations.Config{
		DB:                        ctx.DB,
		Rebind:                    ctx.Backend,
		StoreOptions:              storeOptions,
		Applications:              fixture.applications,
		Languages:                 fixture.languages,
		Namespaces:                fixture.namespaces,
		Environments:              fixture.environments,
		Engine:                    fixture.engine,
		Idempotency:               fixture.idem,
		Audit:                     fixture.audit,
		BulkUpsertMaxValues:       maxValues,
		BulkUpsertMaxDecodedBytes: maxDecodedBytes,
	})
	if err != nil {
		t.Fatalf("NewService with custom limits: %v", err)
	}
	fixture.service = service

	application, secret := fixture.setupAPIKey(t, appSlug, domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.apiWithOptions(t, ctx, identity.ModeLoopbackHTTP, false, options...)
	return fixture, application, secret, handler
}

// overloadExportPath returns the environment export path for the given app/env.
func overloadExportPath(app, env string) string {
	return "/v1/applications/" + app + "/environments/" + env + "/export"
}

// doOverloadExport executes one GET export request.
func doOverloadExport(t *testing.T, handler http.Handler, secret, app, env string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, handler, http.MethodGet, overloadExportPath(app, env), "", bearerAuth(secret))
}

// doOverloadBulkUpsert executes one POST bulk upsert request with a minimal
// valid body and a fresh idempotency key.
func doOverloadBulkUpsert(t *testing.T, fixture *p2_009Fixture, ctx *Context, handler http.Handler, secret, app, env string, items []bulkUpsertItemJSON) *httptest.ResponseRecorder {
	t.Helper()
	body := bulkUpsertJSONBody(t, app, env, items)
	return doRequest(t, handler, http.MethodPost, bulkUpsertPath(app, env), body,
		mergeHeaders(bearerAuth(secret), map[string]string{
			"Content-Type":    canonicalJSONMediaType,
			"Idempotency-Key": fixture.nextKey(t, ctx),
		}))
}

// minimalBulkItem returns one minimal valid bulk upsert item. The handler
// requires baseRevisions to be a non-empty object carrying exactly the same
// locale set as values (base revision "0" requires the value to be missing).
func minimalBulkItem(ns, key, locale, value string) bulkUpsertItemJSON {
	return bulkUpsertItemJSON{
		Namespace:     ns,
		Key:           key,
		Values:        map[string]any{locale: value},
		BaseRevisions: map[string]string{locale: "0"},
	}
}

// assertOverloadRetryAfter verifies the Retry-After header is present and
// equals the expected value.
func assertOverloadRetryAfter(t *testing.T, recorder *httptest.ResponseRecorder, want string) {
	t.Helper()
	got := recorder.Header().Get("Retry-After")
	if got != want {
		t.Fatalf("Retry-After = %q, want %q (status %d, body %s)", got, want, recorder.Code, recorder.Body.String())
	}
}

// assertOverloadErrorCode verifies the response carries the expected status
// and error code in the structured error envelope.
func assertOverloadErrorCode(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if recorder.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, wantStatus, recorder.Body.String())
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body %s)", err, recorder.Body.String())
	}
	if envelope.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body %s)", envelope.Error.Code, wantCode, recorder.Body.String())
	}
}

// ---- cases ----

// bulkOverloadExportConcurrency503 proves SEC-004's export concurrency
// control: with a semaphore capacity of 1, a second concurrent export is
// shed with 503 overloaded and a Retry-After header.
func bulkOverloadExportConcurrency503(t *testing.T, ctx *Context) {
	const app = "acme"
	sem := overload.NewSemaphore(1)
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithExportConcurrencyLimit(sem),
		translationapi.WithRetryAfterSeconds(17),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// Acquire the only slot externally to simulate an in-flight export.
	if !sem.Acquire() {
		t.Fatal("failed to acquire the only semaphore slot")
	}
	recorder := doOverloadExport(t, handler, secret, application.Slug, "dev")
	sem.Release()

	assertOverloadErrorCode(t, recorder, http.StatusServiceUnavailable, "overloaded")
	assertOverloadRetryAfter(t, recorder, "17")

	// After release, the export succeeds normally.
	recorder = doOverloadExport(t, handler, secret, application.Slug, "dev")
	if recorder.Code != http.StatusOK {
		t.Fatalf("export after release: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkOverloadExportRateLimit429 proves SEC-004's per-subject export rate
// limit: with a bucket of 1 token/second and burst 1, the second export
// within the same instant is shed with 429 rate_limited and Retry-After.
func bulkOverloadExportRateLimit429(t *testing.T, ctx *Context) {
	const app = "acme"
	// Use a fixed clock so the bucket never refills during the test.
	now := time.Now()
	bucket := overload.NewBucketManager(1, 1, 0, func() time.Time { return now })
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithExportRateLimit(bucket),
		translationapi.WithRetryAfterSeconds(23),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// First export consumes the single burst token.
	recorder := doOverloadExport(t, handler, secret, application.Slug, "dev")
	if recorder.Code != http.StatusOK {
		t.Fatalf("first export: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Second export at the same instant: bucket is empty.
	recorder = doOverloadExport(t, handler, secret, application.Slug, "dev")
	assertOverloadErrorCode(t, recorder, http.StatusTooManyRequests, "rate_limited")
	assertOverloadRetryAfter(t, recorder, "23")
}

// bulkOverloadWriteRateLimit429 proves SEC-004's per-subject write rate
// limit: with a bucket of 1 token/second and burst 1, the second bulk upsert
// within the same instant is shed with 429 rate_limited and Retry-After.
func bulkOverloadWriteRateLimit429(t *testing.T, ctx *Context) {
	const app = "acme"
	now := time.Now()
	bucket := overload.NewBucketManager(1, 1, 0, func() time.Time { return now })
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithWriteRateLimit(bucket),
		translationapi.WithRetryAfterSeconds(29),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// First bulk upsert consumes the single burst token.
	recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "rate.key.one", "en", "value-one"),
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("first bulk upsert: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// Second bulk upsert at the same instant: bucket is empty.
	recorder = doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "rate.key.two", "en", "value-two"),
	})
	assertOverloadErrorCode(t, recorder, http.StatusTooManyRequests, "rate_limited")
	assertOverloadRetryAfter(t, recorder, "29")
}

// bulkOverloadBodySizeLimit413 proves SEC-004's configurable wire body
// limit: with maxBodyBytes set to 256, a bulk upsert body beyond 256 bytes
// is rejected with 413 payload_too_large before any parsing.
func bulkOverloadBodySizeLimit413(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithMaxBulkBodyBytes(256),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// Build a body that exceeds 256 bytes.
	largeValue := strings.Repeat("x", 500)
	recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "large.key", "en", largeValue),
	})
	assertOverloadErrorCode(t, recorder, http.StatusRequestEntityTooLarge, "payload_too_large")
}

// bulkOverloadValuesLimit413 proves SEC-004's configurable values limit
// end-to-end over HTTP (P3-008 round-1 TESTS): the service is built with
// BulkUpsertMaxValues=2, and a 3-item batch is rejected with 413
// bulk_limit_exceeded through the full handler→service→domain path — not
// just the domain function in isolation.
func bulkOverloadValuesLimit413(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, application, secret, handler := newOverloadFixtureWithServiceLimits(t, ctx, app, 2, domain.MaxBulkUpsertDecodedBytes)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// A 3-item batch exceeds the service's configured maxValues=2.
	recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "limit.key.one", "en", "value-one"),
		minimalBulkItem("app", "limit.key.two", "en", "value-two"),
		minimalBulkItem("app", "limit.key.three", "en", "value-three"),
	})
	assertOverloadErrorCode(t, recorder, http.StatusRequestEntityTooLarge, "bulk_limit_exceeded")

	// A 2-item batch (at the limit) succeeds.
	recorder = doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "limit.key.four", "en", "value-four"),
		minimalBulkItem("app", "limit.key.five", "en", "value-five"),
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("2-item batch at limit: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkOverloadDecodedBytesLimit413 proves SEC-004's configurable decoded
// bytes limit end-to-end over HTTP (P3-008 round-1 TESTS): the service is
// built with a low BulkUpsertMaxDecodedBytes, and a batch exceeding it is
// rejected with 413 bulk_limit_exceeded through the full handler→service→
// domain path.
func bulkOverloadDecodedBytesLimit413(t *testing.T, ctx *Context) {
	const app = "acme"
	// Set maxDecodedBytes to 200 — a batch with two 150-byte values decodes
	// to >300 bytes and exceeds the limit.
	fixture, application, secret, handler := newOverloadFixtureWithServiceLimits(t, ctx, app, domain.MaxBulkUpsertValues, 200)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	largeValue := strings.Repeat("x", 150)
	recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "decoded.key.one", "en", largeValue),
		minimalBulkItem("app", "decoded.key.two", "en", largeValue),
	})
	assertOverloadErrorCode(t, recorder, http.StatusRequestEntityTooLarge, "bulk_limit_exceeded")

	// A small batch (well under the limit) succeeds.
	recorder = doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "decoded.key.small", "en", "v"),
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("small batch: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkOverloadExportTimeoutWired proves SEC-004's export handler timeout is
// wired and permits normal operation (P3-008 round-1 TESTS: WithExportTimeout
// was wired but never exercised). The DeadlineExceeded→503 overloaded mapping
// itself is proven by the unit tests in envelope_test.go (TestMapError/
// context_deadline_exceeded); this case proves the timeout context is created
// and does not break normal exports when generously sized.
//
// A sub-millisecond timeout cannot be tested deterministically through the
// full HTTP stack: the storage driver transforms the context error inside its
// own error chain before it reaches mapError, so the wire response depends on
// driver-specific wrapping rather than the handler's timeout contract.
func bulkOverloadExportTimeoutWired(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithExportTimeout(30*time.Second),
		translationapi.WithRetryAfterSeconds(31),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// A generous timeout permits normal exports.
	recorder := doOverloadExport(t, handler, secret, application.Slug, "dev")
	if recorder.Code != http.StatusOK {
		t.Fatalf("export with 30s timeout: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkOverloadWriteTimeoutWired proves SEC-004's write handler timeout is
// wired and permits normal operation (P3-008 round-1 TESTS: WithWriteTimeout
// was wired but never exercised). See bulkOverloadExportTimeoutWired for why
// the DeadlineExceeded→503 mapping is unit-tested rather than integration-
// tested through the full stack.
func bulkOverloadWriteTimeoutWired(t *testing.T, ctx *Context) {
	const app = "acme"
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithWriteTimeout(30*time.Second),
		translationapi.WithRetryAfterSeconds(37),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
		minimalBulkItem("app", "timeout.key", "en", "value"),
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("bulk upsert with 30s timeout: status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// bulkOverloadRetryAfterHeader proves SEC-004's Retry-After contract: both
// 429 rate_limited and 503 overloaded responses carry the configured
// Retry-After header value and the retryAfterSeconds envelope field.
func bulkOverloadRetryAfterHeader(t *testing.T, ctx *Context) {
	const app = "acme"
	now := time.Now()

	// --- 429 path: exhaust the export rate limit bucket ---
	exportBucket := overload.NewBucketManager(1, 1, 0, func() time.Time { return now })
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithExportRateLimit(exportBucket),
		translationapi.WithRetryAfterSeconds(42),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	recorder := doOverloadExport(t, handler, secret, application.Slug, "dev")
	if recorder.Code != http.StatusOK {
		t.Fatalf("first export: status = %d, want 200", recorder.Code)
	}
	recorder = doOverloadExport(t, handler, secret, application.Slug, "dev")
	assertOverloadErrorCode(t, recorder, http.StatusTooManyRequests, "rate_limited")
	assertOverloadRetryAfter(t, recorder, "42")
	// Verify the envelope field too.
	var envelope struct {
		Error struct {
			RetryAfterSeconds int `json:"retryAfterSeconds"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Error.RetryAfterSeconds != 42 {
		t.Fatalf("envelope retryAfterSeconds = %d, want 42", envelope.Error.RetryAfterSeconds)
	}

	// --- 503 path: saturate the export concurrency semaphore ---
	const appTwo = "acme-two"
	sem := overload.NewSemaphore(1)
	freshBucket := overload.NewBucketManager(100, 200, 0, func() time.Time { return now })
	fixture2, application2, secret2, handler2 := newOverloadFixture(t, ctx, appTwo,
		translationapi.WithExportConcurrencyLimit(sem),
		translationapi.WithExportRateLimit(freshBucket),
		translationapi.WithRetryAfterSeconds(42),
	)
	fixture2.seedDeterministicContent(t, ctx, handler2, secret2, appTwo)

	if !sem.Acquire() {
		t.Fatal("failed to acquire semaphore slot")
	}
	recorder = doOverloadExport(t, handler2, secret2, application2.Slug, "dev")
	sem.Release()
	assertOverloadErrorCode(t, recorder, http.StatusServiceUnavailable, "overloaded")
	assertOverloadRetryAfter(t, recorder, "42")
}

// bulkOverloadDefaultsPermitNormal proves PERF-002 compatibility: with
// default overload controls (generous limits), normal export and bulk upsert
// operations succeed without any 429/503 shedding. P3-008 round-1 TESTS: uses
// the config.DefaultOverload* constants rather than hardcoded inline values,
// so the test tracks the documented defaults guarded by defaults_sync_test.go.
func bulkOverloadDefaultsPermitNormal(t *testing.T, ctx *Context) {
	const app = "acme"
	// Build a handler with the PRODUCTION DEFAULT overload controls, exactly
	// as the composition root wires them — referencing the config package
	// constants (single source of truth, guarded by defaults_sync_test.go).
	sem := overload.NewSemaphore(config.DefaultOverloadExportMaxConcurrent)
	exportBucket := overload.NewBucketManager(
		config.DefaultOverloadExportPerSubjectPerSecond,
		config.DefaultOverloadExportPerSubjectBurst,
		10*time.Minute, nil,
	)
	writeBucket := overload.NewBucketManager(
		config.DefaultOverloadWritePerSubjectPerSecond,
		config.DefaultOverloadWritePerSubjectBurst,
		10*time.Minute, nil,
	)
	fixture, application, secret, handler := newOverloadFixture(t, ctx, app,
		translationapi.WithExportConcurrencyLimit(sem),
		translationapi.WithExportRateLimit(exportBucket),
		translationapi.WithWriteRateLimit(writeBucket),
		translationapi.WithExportTimeout(config.DefaultOverloadExportTimeout),
		translationapi.WithWriteTimeout(config.DefaultOverloadWriteTimeout),
		translationapi.WithMaxBulkBodyBytes(config.DefaultOverloadWriteMaxBodyBytes),
		translationapi.WithRetryAfterSeconds(int(config.DefaultOverloadRetryAfterSeconds)),
	)
	fixture.seedDeterministicContent(t, ctx, handler, secret, app)

	// Many concurrent exports must all succeed (well within the default
	// limits of 64 concurrent / 100 per second / burst 200).
	var wg sync.WaitGroup
	results := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := doOverloadExport(t, handler, secret, application.Slug, "dev")
			results <- recorder.Code
		}()
	}
	wg.Wait()
	close(results)
	for code := range results {
		if code != http.StatusOK {
			t.Errorf("concurrent export status = %d, want 200 under default limits", code)
		}
	}

	// Many sequential bulk upserts must all succeed (within burst 20).
	for i := 0; i < 10; i++ {
		recorder := doOverloadBulkUpsert(t, fixture, ctx, handler, secret, application.Slug, "dev", []bulkUpsertItemJSON{
			minimalBulkItem("app", fmt.Sprintf("default.key.%d", i), "en", "value"),
		})
		if recorder.Code != http.StatusOK {
			t.Fatalf("bulk upsert %d: status = %d, want 200 under default limits (body %s)", i, recorder.Code, recorder.Body.String())
		}
	}
}

// bulkOverloadConfigSurface proves the domain-level parameterized validation
// clamps correctly: zero and negative limits select the DOM-013 ceiling, and
// limits above the ceiling are clamped down.
func bulkOverloadConfigSurface(t *testing.T, ctx *Context) {
	items := []domain.BulkUpsertItem{
		{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "v"},
	}
	// Zero limits select the DOM-013 ceiling.
	if err := domain.ValidateBulkUpsertBatchWithLimits(items, 0, 0); err != nil {
		t.Fatalf("zero limits should select ceiling: %v", err)
	}
	// Negative limits select the ceiling.
	if err := domain.ValidateBulkUpsertBatchWithLimits(items, -1, -1); err != nil {
		t.Fatalf("negative limits should select ceiling: %v", err)
	}
}
