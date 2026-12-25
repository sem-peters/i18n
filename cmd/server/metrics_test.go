package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/observability"
)

// fakeGrantReader is a static GrantReader for engine tests.
type fakeGrantReader struct {
	scopes []string
}

func (f fakeGrantReader) ListGrantScopes(_ context.Context, _ string, _ authz.Subject) ([]string, error) {
	return f.scopes, nil
}

// fakeMarkerReader is a static InstanceMarkerReader for engine tests.
type fakeMarkerReader struct {
	admins map[string]bool
}

func (f fakeMarkerReader) IsInstanceAdministrator(_ context.Context, userID string) (bool, error) {
	return f.admins[userID], nil
}

// newMetricsTestEngine builds an engine where admin-1 is an instance
// administrator and user-1 is a plain user with no grants.
func newMetricsTestEngine() *authz.Engine {
	return authz.NewEngine(
		fakeGrantReader{},
		fakeMarkerReader{admins: map[string]bool{"admin-1": true}},
	)
}

func TestNewMetricsHandlerValidation(t *testing.T) {
	registry := observability.NewRegistry()
	engine := newMetricsTestEngine()
	if _, err := newMetricsHandler(nil, engine); err == nil {
		t.Error("nil registry: expected error, got nil")
	}
	if _, err := newMetricsHandler(registry, nil); err == nil {
		t.Error("nil engine: expected error, got nil")
	}
	if _, err := newMetricsHandler(registry, engine); err != nil {
		t.Errorf("valid construction: %v", err)
	}
}

// TestMetricsHandlerFailsClosedWithoutIdentity proves the handler refuses
// requests that never passed through the Authenticator (defense in depth
// behind the middleware's own 401).
func TestMetricsHandlerFailsClosedWithoutIdentity(t *testing.T) {
	handler, err := newMetricsHandler(observability.NewRegistry(), newMetricsTestEngine())
	if err != nil {
		t.Fatalf("newMetricsHandler: %v", err)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "authentication_required") {
		t.Errorf("body = %q, want authentication_required", recorder.Body.String())
	}
}

// TestOpsMetricsReadAuthorization pins the engine semantics of the new
// instance-scoped action: instance administrators are allowed, plain users
// and API-key subjects are denied (AUTH-010), and the action is rejected for
// application-scoped requests.
func TestOpsMetricsReadAuthorization(t *testing.T) {
	engine := newMetricsTestEngine()
	ctx := context.Background()

	allowed, err := engine.Authorize(ctx, authz.Request{
		Subject:  authz.Subject{Kind: authz.SubjectUser, ID: "admin-1"},
		Action:   authz.ActionOpsMetricsRead,
		Instance: true,
	})
	if err != nil {
		t.Fatalf("admin authorize: %v", err)
	}
	if !allowed.Allowed {
		t.Error("instance administrator denied ops.metrics.read")
	}

	denied, err := engine.Authorize(ctx, authz.Request{
		Subject:  authz.Subject{Kind: authz.SubjectUser, ID: "user-1"},
		Action:   authz.ActionOpsMetricsRead,
		Instance: true,
	})
	if err != nil {
		t.Fatalf("user authorize: %v", err)
	}
	if denied.Allowed {
		t.Error("plain user allowed ops.metrics.read (instance scope must deny)")
	}

	apiKeyDenied, err := engine.Authorize(ctx, authz.Request{
		Subject:  authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-1"},
		Action:   authz.ActionOpsMetricsRead,
		Instance: true,
	})
	if err != nil {
		t.Fatalf("api-key authorize: %v", err)
	}
	if apiKeyDenied.Allowed {
		t.Error("API-key subject allowed ops.metrics.read (AUTH-010: no instance powers)")
	}

	if _, err := engine.Authorize(ctx, authz.Request{
		Subject:       authz.Subject{Kind: authz.SubjectUser, ID: "admin-1"},
		Action:        authz.ActionOpsMetricsRead,
		ApplicationID: "app-1",
	}); err == nil {
		t.Error("application-scoped ops.metrics.read: expected invalid-request error, got nil")
	}
}

// TestMetricsRegistryRender proves the registry output a protected scrape
// would serve: Prometheus text format with the route-template label and no
// user-controlled values.
func TestMetricsRegistryRender(t *testing.T) {
	registry := observability.NewRegistry()
	counter, err := registry.Counter("http_requests_total", "Total requests.", "method", "route", "status_class")
	if err != nil {
		t.Fatalf("Counter: %v", err)
	}
	if err := counter.Inc("GET", "/v1/applications/{applicationSlug}", "2xx"); err != nil {
		t.Fatalf("Inc: %v", err)
	}

	var out strings.Builder
	if err := registry.Render(&out); err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "# TYPE http_requests_total counter") {
		t.Errorf("rendered metrics lack the TYPE line:\n%s", text)
	}
	if !strings.Contains(text, `route="/v1/applications/{applicationSlug}"`) {
		t.Errorf("rendered metrics lack the route template label:\n%s", text)
	}
	if !strings.Contains(text, `status_class="2xx"] 1`) && !strings.Contains(text, `status_class="2xx"} 1`) {
		t.Errorf("rendered metrics lack the series sample:\n%s", text)
	}
}
