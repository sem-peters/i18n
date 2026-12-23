package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	serverSpa "github.com/sempeters/i18n/cmd/server/spa"
	"github.com/sempeters/i18n/internal/health"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

func TestLiveness(t *testing.T) {
	response := serveRequest(newTestHandler(t), http.MethodGet, "/healthz")
	if response.Code != http.StatusOK {
		t.Fatalf("liveness status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("liveness Cache-Control = %q, want no-store", got)
	}
	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode liveness response: %v", err)
	}
	if body.Status != "ok" || body.Version != version {
		t.Fatalf("liveness body = %+v, want status ok and version %q", body, version)
	}
}

// TestHealthEndpointsSendNoStore proves health responses are never cached by
// proxies or browsers: probe results must always reflect live state.
func TestHealthEndpointsSendNoStore(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	handler := newTestHandlerWithChecker(t, health.NewDatabaseChecker(handle, handle.Backend))
	for _, path := range []string{"/healthz", "/readyz"} {
		response := serveRequest(handler, http.MethodGet, path)
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET %s Cache-Control = %q, want no-store", path, got)
		}
	}
	// The not-ready path carries the header too.
	pending := newTestHandlerWithChecker(t, health.NewDatabaseChecker(openTestHandle(t), contract.BackendSQLite))
	response := serveRequest(pending, http.MethodGet, "/readyz")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("pending readiness status = %d, want 503", response.Code)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("not-ready Cache-Control = %q, want no-store", got)
	}
}

// openTestHandle opens a private SQLite database through the real adapter for
// readiness tests.
func openTestHandle(t *testing.T) *contract.Handle {
	t.Helper()
	handle, err := sqlite.OpenIsolated(context.Background(), contract.Config{
		Backend:   contract.BackendSQLite,
		Directory: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("open isolated SQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close handle: %v", err)
		}
	})
	return handle
}

// TestReadinessReadyWhenDatabaseConnectedAndMigrated proves the P1-002
// readiness contract over HTTP: 200 with a ready report exactly when the
// database is reachable and the production migrations are applied.
func TestReadinessReadyWhenDatabaseConnectedAndMigrated(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	handler := newTestHandlerWithChecker(t, health.NewDatabaseChecker(handle, handle.Backend))
	response := serveRequest(handler, http.MethodGet, "/readyz")
	if response.Code != http.StatusOK {
		t.Fatalf("readiness status = %d, want %d; body = %s", response.Code, http.StatusOK, response.Body.String())
	}
	var report health.Report
	if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	if !report.Ready() || report.Status != health.StatusReady {
		t.Fatalf("readiness report = %+v, want ready", report)
	}
	if len(report.Checks) != 2 {
		t.Fatalf("readiness checks = %+v, want database and migrations", report.Checks)
	}
	for _, check := range report.Checks {
		if check.Status != health.CheckOK {
			t.Errorf("check %+v is not ok in a ready report", check)
		}
	}
}

// TestReadinessNotReadyWhenMigrationsPending proves readiness fails closed
// while production migrations are pending.
func TestReadinessNotReadyWhenMigrationsPending(t *testing.T) {
	handle := openTestHandle(t)
	handler := newTestHandlerWithChecker(t, health.NewDatabaseChecker(handle, handle.Backend))
	response := serveRequest(handler, http.MethodGet, "/readyz")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	var report health.Report
	if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	if report.Ready() {
		t.Fatalf("readiness report = %+v, want not_ready", report)
	}
	assertCheckReason(t, report, health.CheckDatabase, health.CheckOK, "")
	assertCheckReason(t, report, health.CheckMigrations, health.CheckFail, health.ReasonPendingMigrations)
}

// TestReadinessNotReadyWhenDatabaseUnavailable proves readiness returns 503
// when the database is gone, without leaking internal error text.
func TestReadinessNotReadyWhenDatabaseUnavailable(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close handle: %v", err)
	}
	handler := newTestHandlerWithChecker(t, health.NewDatabaseChecker(handle, handle.Backend))
	response := serveRequest(handler, http.MethodGet, "/readyz")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	var report health.Report
	if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	assertCheckReason(t, report, health.CheckDatabase, health.CheckFail, health.ReasonUnreachable)
	if strings.Contains(response.Body.String(), "sql:") || strings.Contains(response.Body.String(), "database is closed") {
		t.Fatalf("readiness response leaks internal error text: %s", response.Body.String())
	}
}

// TestReadinessNilChecker proves a handler without a checker fails closed
// instead of panicking or reporting ready.
func TestReadinessNilChecker(t *testing.T) {
	response := serveRequest(newTestHandler(t), http.MethodGet, "/readyz")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	var report health.Report
	if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	if report.Ready() {
		t.Fatalf("readiness report = %+v, want not_ready", report)
	}
	assertCheckReason(t, report, health.CheckDatabase, health.CheckFail, health.ReasonNotConfigured)
	assertCheckReason(t, report, health.CheckMigrations, health.CheckFail, health.ReasonNotConfigured)
}

func assertCheckReason(t *testing.T, report health.Report, name, wantStatus, wantReason string) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			if check.Status != wantStatus || check.Reason != wantReason {
				t.Errorf("check %q = %+v, want status %q reason %q", name, check, wantStatus, wantReason)
			}
			return
		}
	}
	t.Errorf("report has no %q check: %+v", name, report.Checks)
}

func TestProductionSPAClientRoutesAndHead(t *testing.T) {
	handler := newTestHandler(t)
	index := productionIndex(t)
	for _, requestPath := range []string{"/", "/health", "/applications", "/not-a-route"} {
		t.Run("GET "+requestPath, func(t *testing.T) {
			response := serveRequest(handler, http.MethodGet, requestPath)
			if response.Code != http.StatusOK || response.Body.String() != index {
				t.Fatalf("GET %q status = %d, body matches index = %t", requestPath, response.Code, response.Body.String() == index)
			}
			if strings.Contains(response.Body.String(), "SPA placeholder") {
				t.Fatal("production route returned the legacy placeholder")
			}
		})
		t.Run("HEAD "+requestPath, func(t *testing.T) {
			response := serveRequest(handler, http.MethodHead, requestPath)
			if response.Code != http.StatusOK || response.Body.Len() != 0 {
				t.Fatalf("HEAD %q status = %d, body length = %d", requestPath, response.Code, response.Body.Len())
			}
			if got := response.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Fatalf("HEAD %q Content-Type = %q", requestPath, got)
			}
		})
	}
}

func TestProductionAssetsAndMisses(t *testing.T) {
	handler := newTestHandler(t)
	files, err := serverSpa.Files()
	if err != nil {
		t.Fatalf("SPA files: %v", err)
	}
	entries, err := fs.ReadDir(files, "assets")
	if err != nil {
		t.Fatalf("read embedded assets: %v", err)
	}
	var javascript, stylesheet string
	for _, entry := range entries {
		switch {
		case javascript == "" && strings.HasSuffix(entry.Name(), ".js"):
			javascript = entry.Name()
		case stylesheet == "" && strings.HasSuffix(entry.Name(), ".css"):
			stylesheet = entry.Name()
		}
	}
	if javascript == "" || stylesheet == "" {
		t.Fatalf("embedded assets missing JavaScript or CSS: %+v", entries)
	}
	for _, name := range []string{javascript, stylesheet} {
		t.Run(name, func(t *testing.T) {
			expected, err := fs.ReadFile(files, "assets/"+name)
			if err != nil {
				t.Fatalf("read expected asset: %v", err)
			}
			response := serveRequest(handler, http.MethodGet, "/assets/"+name)
			if response.Code != http.StatusOK || response.Body.String() != string(expected) {
				t.Fatalf("asset status = %d, body matches embedded file = %t", response.Code, response.Body.String() == string(expected))
			}
			if got := response.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
				t.Fatalf("asset Cache-Control = %q", got)
			}
			head := serveRequest(handler, http.MethodHead, "/assets/"+name)
			if head.Code != http.StatusOK || head.Body.Len() != 0 {
				t.Fatalf("HEAD asset status = %d, body length = %d", head.Code, head.Body.Len())
			}
		})
	}
}

func TestAPIAssetAndHealthMissesDoNotFallBackToSPA(t *testing.T) {
	handler := newTestHandler(t)
	index := productionIndex(t)
	for _, requestPath := range []string{
		"/v1/applications",
		"/v1/applications/my-app/languages",
		"/v1/applications/my-app/languages/en",
		"/v1/not-a-route",
		"/assets/missing.js",
		"/missing.js",
		"/healthz/not-a-route",
		"/readyz/not-a-route",
	} {
		t.Run(requestPath, func(t *testing.T) {
			response := serveRequest(handler, http.MethodGet, requestPath)
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body = %q", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), index) {
				t.Fatal("API, asset, or health miss received the SPA index")
			}
		})
	}
}

func TestFutureAPIRoutesTakePrecedenceOverSPA(t *testing.T) {
	fallback := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SPA fallback", http.StatusTeapot)
	})
	mux := newRouteMux(fallback, nil, nil)
	mux.HandleFunc("GET /v1/applications", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	response := serveRequest(mux, http.MethodGet, "/v1/applications")
	if response.Code != http.StatusNoContent {
		t.Fatalf("future API route status = %d, want %d", response.Code, http.StatusNoContent)
	}
}

func TestDatabaseDriversAreLinked(t *testing.T) {
	if err := checkDatabaseDrivers(); err != nil {
		t.Fatalf("required database drivers are unavailable: %v", err)
	}
}

// newTestHandler builds the production handler without a readiness checker;
// tests that exercise /readyz use newTestHandlerWithChecker.
func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	return newTestHandlerWithChecker(t, nil)
}

func newTestHandlerWithChecker(t *testing.T, checker health.Checker) http.Handler {
	t.Helper()
	handler, err := newHandler(checker, nil)
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	return handler
}

func productionIndex(t *testing.T) string {
	t.Helper()
	files, err := serverSpa.Files()
	if err != nil {
		t.Fatalf("SPA files: %v", err)
	}
	contents, err := fs.ReadFile(files, "index.html")
	if err != nil {
		t.Fatalf("read production index: %v", err)
	}
	return string(contents)
}

func serveRequest(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
