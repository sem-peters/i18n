package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/sempeters/i18n/cmd/server/spa"
	"github.com/sempeters/i18n/internal/health"
)

// newHandler composes the production SPA with the server's specific routes.
// More-specific future /v1 registrations take precedence over the SPA
// catch-all; API, asset, and health misses never receive the HTML fallback.
// The readiness checker is injected by the composition root so the HTTP layer
// never constructs storage itself. The identity handler carries the P1-003
// local login and CSRF routes; it is mounted under /v1/auth/ so those API
// misses also never fall back to the SPA. A nil identity handler leaves the
// auth subtree unmounted (tests that do not exercise identity routes).
//
// newHandler keeps its original two-argument shape for the pinned tests; the
// production composition root uses newHandlerWithAPI to additionally mount the
// combined /v1 API surface (P2-014).
func newHandler(checker health.Checker, identityHandler http.Handler) (http.Handler, error) {
	return newHandlerWithAPI(checker, identityHandler, nil)
}

// newHandlerWithAPI is newHandler plus the combined /v1 API handler (the
// application, structure, and translation packages registered on one mux
// behind the reqscope Authenticator). A nil apiHandler leaves the /v1 API
// surface unmounted, preserving the pre-P2-014 behavior the pinned tests
// assert (API misses fall through to the SPA handler, which answers 404).
func newHandlerWithAPI(checker health.Checker, identityHandler, apiHandler http.Handler) (http.Handler, error) {
	return newHandlerWithAPIAndMetrics(checker, identityHandler, apiHandler, nil)
}

// newHandlerWithAPIAndMetrics is newHandlerWithAPI plus the protected
// metrics endpoint (P8-006).
func newHandlerWithAPIAndMetrics(checker health.Checker, identityHandler, apiHandler, metricsHandler http.Handler) (http.Handler, error) {
	spaHandler, err := spa.NewHandler()
	if err != nil {
		return nil, fmt.Errorf("construct production SPA handler: %w", err)
	}
	return newRouteMuxWithAPIAndMetrics(spaHandler, checker, identityHandler, apiHandler, metricsHandler), nil
}

func newRouteMux(spaHandler http.Handler, checker health.Checker, identityHandler http.Handler) *http.ServeMux {
	return newRouteMuxWithAPI(spaHandler, checker, identityHandler, nil)
}

func newRouteMuxWithAPI(spaHandler http.Handler, checker health.Checker, identityHandler, apiHandler http.Handler) *http.ServeMux {
	return newRouteMuxWithAPIAndMetrics(spaHandler, checker, identityHandler, apiHandler, nil)
}

// newRouteMuxWithAPIAndMetrics is newRouteMuxWithAPI plus the protected
// Prometheus metrics endpoint (P8-006, OPS-003). A nil metricsHandler
// leaves /metrics unmounted (a 404 through the SPA catch-all's API-miss
// rule), preserving the pre-P8-006 behavior the pinned tests assert. The
// metrics handler arrives already wrapped in the reqscope Authenticator by
// the composition root.
func newRouteMuxWithAPIAndMetrics(spaHandler http.Handler, checker health.Checker, identityHandler, apiHandler, metricsHandler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleLiveness)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		handleReadiness(checker, w, r)
	})
	mux.HandleFunc("GET /healthz/", http.NotFound)
	mux.HandleFunc("GET /readyz/", http.NotFound)
	if metricsHandler != nil {
		// Protected operational telemetry: the handler itself enforces
		// instance-administrator authorization; the composition root wraps
		// it in the reqscope Authenticator so unauthenticated requests fail
		// closed with 401 before any route logic.
		mux.Handle("GET /metrics", metricsHandler)
		mux.HandleFunc("GET /metrics/", http.NotFound)
	}
	if identityHandler != nil {
		// The identity handler routes POST /v1/auth/login and GET
		// /v1/auth/csrf itself. Method-specific subtree mounts keep every
		// other /v1/auth/* miss a 404 inside the identity handler instead
		// of an SPA fallback, and avoid conflicting with the "GET /"
		// catch-all (a method-less subtree pattern would be incomparable
		// with it and panic at registration).
		mux.Handle("GET /v1/auth/", identityHandler)
		mux.Handle("POST /v1/auth/", identityHandler)
	}
	if apiHandler != nil {
		// The combined /v1 API handler (P2-014): the application, structure,
		// and translation packages registered on one mux behind the reqscope
		// Authenticator. Method-specific subtree mounts keep every /v1 miss
		// inside the authenticated API surface (never the SPA fallback). The
		// /v1/auth/ identity mounts above are more specific, so the identity
		// routes keep winning; every other /v1 path reaches the API handler,
		// which fails closed with 401 for unauthenticated requests before any
		// route logic runs.
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			mux.Handle(method+" /v1/", apiHandler)
		}
	}
	// ServeMux GET patterns also match HEAD, so this one catch-all serves
	// both methods without conflicting with the specific health patterns.
	mux.Handle("GET /", spaHandler)
	return mux
}

// handleLiveness is the dependency-free liveness probe (OPS-003): it reports
// process health only and never touches storage, so a broken database cannot
// take down liveness and trigger restart loops.
func handleLiveness(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}{Status: "ok", Version: version})
}

// handleReadiness reports real dependency health (P1-002, OPS-003): 200 when
// the database is reachable and the production migrations are fully applied,
// 503 with stable machine-readable check results otherwise. Raw error text is
// never echoed to this unauthenticated endpoint. The evaluation itself is
// bounded by health.ReadinessTimeout inside the checker, so a hung database
// cannot hold a probe open.
func handleReadiness(checker health.Checker, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if checker == nil {
		writeJSON(w, http.StatusServiceUnavailable, health.Report{
			Status: health.StatusNotReady,
			Checks: []health.CheckResult{
				{Name: health.CheckDatabase, Status: health.CheckFail, Reason: health.ReasonNotConfigured},
				{Name: health.CheckMigrations, Status: health.CheckFail, Reason: health.ReasonNotConfigured},
			},
		})
		return
	}
	report := checker.Check(r.Context())
	if report.Ready() {
		writeJSON(w, http.StatusOK, report)
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, report)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("write JSON response", "error", err)
	}
}
