package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCounterGaugeHistogramRender(t *testing.T) {
	registry := NewRegistry()
	requests, err := registry.Counter("http_requests_total", "Total requests.", "method", "route", "status_class")
	if err != nil {
		t.Fatalf("Counter: %v", err)
	}
	if err := requests.Inc("GET", "/v1/applications/{applicationSlug}", "2xx"); err != nil {
		t.Fatalf("Inc: %v", err)
	}
	if err := requests.Inc("GET", "/v1/applications/{applicationSlug}", "2xx"); err != nil {
		t.Fatalf("Inc: %v", err)
	}
	if err := requests.Add(3, "POST", "/v1/applications", "4xx"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := requests.Add(-1, "POST", "/v1/applications", "4xx"); err == nil {
		t.Error("negative counter add: expected error, got nil")
	}

	connections, err := registry.Gauge("realtime_connections", "Current WebSocket connections.", "application")
	if err != nil {
		t.Fatalf("Gauge: %v", err)
	}
	if err := connections.Set(5, "shop"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := connections.Dec("shop"); err != nil {
		t.Fatalf("Dec: %v", err)
	}

	latency, err := registry.Histogram("http_request_duration_seconds", "Request latency.", []float64{0.1, 1}, "method", "route")
	if err != nil {
		t.Fatalf("Histogram: %v", err)
	}
	if err := latency.Observe(0.05, "GET", "/healthz"); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if err := latency.Observe(2.5, "GET", "/healthz"); err != nil {
		t.Fatalf("Observe: %v", err)
	}

	var out strings.Builder
	if err := registry.Render(&out); err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := out.String()
	for _, expected := range []string{
		"# TYPE http_requests_total counter",
		`http_requests_total{method="GET",route="/v1/applications/{applicationSlug}",status_class="2xx"} 2`,
		`http_requests_total{method="POST",route="/v1/applications",status_class="4xx"} 3`,
		"# TYPE realtime_connections gauge",
		`realtime_connections{application="shop"} 4`,
		"# TYPE http_request_duration_seconds histogram",
		`http_request_duration_seconds_bucket{method="GET",route="/healthz",le="0.1"} 1`,
		`http_request_duration_seconds_bucket{method="GET",route="/healthz",le="1"} 1`,
		`http_request_duration_seconds_bucket{method="GET",route="/healthz",le="+Inf"} 2`,
		`http_request_duration_seconds_count{method="GET",route="/healthz"} 2`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("rendered output missing %q:\n%s", expected, text)
		}
	}
}

func TestRegistryValidation(t *testing.T) {
	registry := NewRegistry()
	if _, err := registry.Counter("9invalid", "help"); err == nil {
		t.Error("invalid metric name: expected error, got nil")
	}
	if _, err := registry.Counter("valid_name", "help", "9invalid"); err == nil {
		t.Error("invalid label name: expected error, got nil")
	}
	if _, err := registry.Histogram("h", "help", nil); err == nil {
		t.Error("empty buckets: expected error, got nil")
	}
	if _, err := registry.Histogram("h", "help", []float64{1, 0.5}); err == nil {
		t.Error("decreasing buckets: expected error, got nil")
	}
	counter, err := registry.Counter("c", "help", "a", "b")
	if err != nil {
		t.Fatalf("Counter: %v", err)
	}
	if err := counter.Inc("only-one"); err == nil {
		t.Error("wrong label count: expected error, got nil")
	}
	// Conflicting re-registration is rejected.
	if _, err := registry.Gauge("c", "help", "a", "b"); err == nil {
		t.Error("conflicting type re-registration: expected error, got nil")
	}
}

// TestLabelValueRedaction proves the redaction rule rejects injection
// vectors (spaces, quotes, non-ASCII, newlines, empty values) so secrets and
// translation content can never enter metric output. Raw request paths are
// excluded by CONSTRUCTION — the middleware only labels with ServeMux
// patterns — which TestInstrumentRedactsUserPaths pins; a raw path made of
// only safe characters is syntactically indistinguishable from a template
// and is therefore not a label-validation case.
func TestLabelValueRedaction(t *testing.T) {
	registry := NewRegistry()
	counter, err := registry.Counter("c", "help", "route")
	if err != nil {
		t.Fatalf("Counter: %v", err)
	}
	for _, unsafe := range []string{
		"value with spaces",
		`quote"inject`,
		"unicode-héllo",
		"line\nbreak",
		"",
		"tab\tcharacter",
	} {
		if err := counter.Inc(unsafe); err == nil {
			t.Errorf("unsafe label value %q: expected redaction error, got nil", unsafe)
		}
	}
	// Route templates, methods, and status classes are safe.
	for _, safe := range []string{"/v1/applications/{applicationSlug}", "GET", "2xx", "unmatched"} {
		if err := counter.Inc(safe); err != nil {
			t.Errorf("safe label value %q: unexpected error %v", safe, err)
		}
	}
}

// TestInstrumentRedactsUserPaths proves the middleware labels metrics with
// the ServeMux route TEMPLATE, never the raw request path: a request whose
// path carries secret-looking segments produces output containing only the
// template.
func TestInstrumentRedactsUserPaths(t *testing.T) {
	registry := NewRegistry()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/applications/{applicationSlug}/environments/{environmentSlug}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := Instrument(registry, mux)

	// The raw path carries user-controlled segments that must never appear
	// in metric output.
	req := httptest.NewRequest(http.MethodGet, "/v1/applications/secret-app-123/environments/prod-eu", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	var out strings.Builder
	if err := registry.Render(&out); err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := out.String()
	if strings.Contains(text, "secret-app-123") || strings.Contains(text, "prod-eu") {
		t.Errorf("metric output leaks user path segments:\n%s", text)
	}
	if !strings.Contains(text, `route="/v1/applications/{applicationSlug}/environments/{environmentSlug}"`) {
		t.Errorf("metric output lacks the route template:\n%s", text)
	}
	if !strings.Contains(text, `status_class="2xx"`) {
		t.Errorf("metric output lacks the status class:\n%s", text)
	}
}

// TestInstrumentUnmatchedRoute proves requests matching no pattern are
// labelled "unmatched" rather than carrying the raw path.
func TestInstrumentUnmatchedRoute(t *testing.T) {
	registry := NewRegistry()
	handler := Instrument(registry, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	req := httptest.NewRequest(http.MethodGet, "/raw/user/path", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	var out strings.Builder
	if err := registry.Render(&out); err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := out.String()
	if strings.Contains(text, "/raw/user/path") {
		t.Errorf("metric output leaks the raw path:\n%s", text)
	}
	if !strings.Contains(text, `route="unmatched"`) || !strings.Contains(text, `status_class="4xx"`) {
		t.Errorf("metric output lacks unmatched/4xx labels:\n%s", text)
	}
}

// TestRenderDeterministic proves repeated renders are byte-identical.
func TestRenderDeterministic(t *testing.T) {
	registry := NewRegistry()
	counter, _ := registry.Counter("c", "help", "b", "a")
	_ = counter.Inc("2", "1")
	_ = counter.Inc("1", "2")
	var first, second strings.Builder
	if err := registry.Render(&first); err != nil {
		t.Fatalf("Render: %v", err)
	}
	if err := registry.Render(&second); err != nil {
		t.Fatalf("Render: %v", err)
	}
	if first.String() != second.String() {
		t.Errorf("renders differ:\n%s\n---\n%s", first.String(), second.String())
	}
}
