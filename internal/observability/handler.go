package observability

import (
	"net/http"
	"strconv"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/reqscope"
)

// MetricsHandler is the protected Prometheus metrics endpoint (P8-006,
// OPS-003). The composition root mounts it at GET /metrics wrapped in the
// reqscope Authenticator; the handler additionally fails closed when no
// identity is bound (defense in depth) and requires instance-administrator
// authorization through the engine (ActionOpsMetricsRead at instance
// scope), so operational telemetry is never exposed unauthenticated.
//
// It lives in this package (rather than the composition root) so
// conformance suites can exercise the full authenticated flow against the
// real handler, matching the repo convention that HTTP handlers live in
// internal packages.
type MetricsHandler struct {
	registry *Registry
	engine   *authz.Engine
}

// NewMetricsHandler builds the protected metrics endpoint over registry.
func NewMetricsHandler(registry *Registry, engine *authz.Engine) (*MetricsHandler, error) {
	if registry == nil {
		return nil, &configError{"observability: metrics handler requires a registry"}
	}
	if engine == nil {
		return nil, &configError{"observability: metrics handler requires an authorization engine"}
	}
	return &MetricsHandler{registry: registry, engine: engine}, nil
}

// configError is a construction-time configuration error.
type configError struct{ message string }

func (e *configError) Error() string { return e.message }

// ServeHTTP authorizes then renders the registry in the Prometheus text
// exposition format.
func (h *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	identity, ok := reqscope.IdentityFromContext(r.Context())
	if !ok {
		writeMetricsError(w, http.StatusUnauthorized, "authentication_required", "authentication required")
		return
	}
	subject := identity.Subject
	decision, err := h.engine.Authorize(r.Context(), authz.Request{
		Subject:  subject,
		Action:   authz.ActionOpsMetricsRead,
		Instance: true,
	})
	if err != nil || !decision.Allowed {
		writeMetricsError(w, http.StatusForbidden, "forbidden", "metrics read not authorized")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	// The header is already sent; a render failure can only truncate the
	// body, which Prometheus treats as a failed scrape (fail closed).
	_ = h.registry.Render(w)
}

// writeMetricsError renders the contract error envelope shape used by the
// other server handlers.
func writeMetricsError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":` + strconv.Itoa(status) + `,"code":"` + code + `","message":"` + message + `","retryable":false,"details":[]}}` + "\n"))
}
