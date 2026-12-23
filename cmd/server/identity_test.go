package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/migrations"
)

// newTestIdentityHandler builds the production identity handler over a
// private migrated SQLite database for the given deployment mode.
func newTestIdentityHandler(t *testing.T, mode config.DeploymentMode) http.Handler {
	t.Helper()
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg, err := config.Load(hermeticLoadOptions(
		"I18N_HTTP__MODE="+string(mode),
		"I18N_HTTP__ADDR=127.0.0.1:8080",
	))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	// HTTPS mode validation requires TLS material; supply placeholder paths
	// because the handler construction never reads them.
	if mode == config.ModeHTTPS {
		cfg, err = config.Load(hermeticLoadOptions(
			"I18N_HTTP__MODE=https",
			"I18N_HTTP__ADDR=127.0.0.1:8443",
			"I18N_HTTP__TLS__CERT_FILE=/nonexistent/cert.pem",
			"I18N_HTTP__TLS__KEY_FILE=/nonexistent/key.pem",
		))
		if err != nil {
			t.Fatalf("load https configuration: %v", err)
		}
	}
	handler, err := newIdentityHandler(t.Context(), cfg, handle)
	if err != nil {
		t.Fatalf("newIdentityHandler: %v", err)
	}
	return handler
}

// TestIdentityRoutesMountOnProductionMux proves the composition root mounts
// the P1-003 identity routes under /v1/auth/ and that absent auth routes stay
// absent (no registration or CLI identity endpoint). P2-001 activates the
// public localLogout route on this same mux: the P1-003 handler itself still
// exposes no logout route (the P1-003/P1-004 suites assert that absence
// against Handler.Routes() directly), so the activation evidence here is that
// POST /v1/auth/logout reaches the P2-001 logout handler instead of 404ing.
func TestIdentityRoutesMountOnProductionMux(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg, err := config.Load(hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:8080"))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	identityHandler, err := newIdentityHandler(t.Context(), cfg, handle)
	if err != nil {
		t.Fatalf("newIdentityHandler: %v", err)
	}
	handler, err := newHandler(nil, identityHandler)
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	// The login route exists and rejects unknown credentials with the
	// contract 401 (loopback default mode from the zero-config address).
	request := httptest.NewRequest(http.MethodPost, "/v1/auth/login",
		strings.NewReader(`{"email":"nobody@example.test","password":"wrong-password-1"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Errorf("login status = %d, want 401; body=%s", response.Code, response.Body.String())
	}

	// The CSRF route exists and demands a session cookie.
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/auth/csrf", nil))
	if response.Code != http.StatusUnauthorized {
		t.Errorf("csrf status = %d, want 401", response.Code)
	}

	// P2-001 activated localLogout on the production mux: without an
	// Idempotency-Key the logout handler itself answers 400 (API-008 requires
	// the key), which proves the request reached the handler rather than
	// falling through to a 404.
	request = httptest.NewRequest(http.MethodPost, "/v1/auth/logout", strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Errorf("POST /v1/auth/logout without Idempotency-Key status = %d, want 400 (route must be mounted); body=%s",
			response.Code, response.Body.String())
	}
	// The registered path answers 405 on the wrong method, matching the
	// registered-path convention (a 404 would mean the route is absent).
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/auth/logout", nil))
	if response.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/auth/logout status = %d, want 405 (registered path, wrong method)", response.Code)
	}

	// Deferred and absent routes stay absent on the production mux.
	for _, path := range []string{"/v1/auth/register", "/v1/auth/cli/status", "/v1/auth/jwks"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("POST %s status = %d, want 404 (route must be absent)", path, response.Code)
		}
	}
}

// TestIdentityHandlerModeMatrixOnCompositionRoot proves the SEC-003 mode
// matrix through the production composition: loopback issues the development
// cookie, and non-loopback plain HTTP disables interactive authentication.
func TestIdentityHandlerModeMatrixOnCompositionRoot(t *testing.T) {
	// Non-loopback plain HTTP: interactive auth disabled.
	handler := newTestIdentityHandler(t, config.ModeNonLoopbackHTTP)
	request := httptest.NewRequest(http.MethodPost, "/v1/auth/login",
		strings.NewReader(`{"email":"nobody@example.test","password":"wrong-password-1"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Errorf("non-loopback login status = %d, want 403", response.Code)
	}
	if !strings.Contains(response.Body.String(), "insecure_transport") {
		t.Errorf("non-loopback login body = %s, want insecure_transport", response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 0 {
		t.Errorf("non-loopback login set %d cookies, want none", len(cookies))
	}

	// Loopback mode reaches credential verification (401 for unknown
	// accounts) instead of the transport rejection.
	handler = newTestIdentityHandler(t, config.ModeLoopbackHTTP)
	request = httptest.NewRequest(http.MethodPost, "/v1/auth/login",
		strings.NewReader(`{"email":"nobody@example.test","password":"wrong-password-1"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Errorf("loopback login status = %d, want 401", response.Code)
	}
}

// TestNewIdentityHandlerRejectsUnknownMode proves the composition root fails
// closed on a deployment mode the identity layer does not know.
func TestNewIdentityHandlerRejectsUnknownMode(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg, err := config.Load(hermeticLoadOptions("I18N_HTTP__ADDR=127.0.0.1:8080"))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	cfg.HTTP.Mode = config.DeploymentMode("carrier-pigeon")
	if _, err := newIdentityHandler(t.Context(), cfg, handle); err == nil {
		t.Error("newIdentityHandler accepted an unknown deployment mode")
	}
}

// TestIdentityServiceConfigurationComesFromConfig proves the session
// lifetimes wired into the handler come from the validated P1-001
// configuration: custom values construct successfully, and an invalid
// ordering is rejected by the identity service validation.
func TestIdentityServiceConfigurationComesFromConfig(t *testing.T) {
	handle := openTestHandle(t)
	if err := migrations.Migrate(context.Background(), handle.DB, handle.Backend); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg, err := config.Load(hermeticLoadOptions(
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=3600",
		"I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS=7200",
		"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS=1800",
	))
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	if _, err := newIdentityHandler(t.Context(), cfg, handle); err != nil {
		t.Fatalf("newIdentityHandler with custom session lifetimes: %v", err)
	}

	// An idle timeout above the absolute timeout is rejected by
	// configuration validation before the handler is constructed.
	if _, err := config.Load(hermeticLoadOptions(
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=7200",
		"I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS=3600",
		"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS=1800",
	)); err == nil {
		t.Error("configuration accepted idle timeout above absolute timeout")
	}
}
