package observability

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Package observability implements the P8-006 (OPS-003) protected Prometheus
// metrics: a small registry rendering the Prometheus text exposition format,
// an HTTP instrumentation middleware measuring request throughput and
// latency, and redaction-by-construction label rules so secrets and
// translation content never reach metric output.
//
// Redaction model (OPS-003 "redact secrets and translation content by
// default"): metric NAMES are developer-defined constants validated against
// the Prometheus name grammar; label NAMES are developer-defined; label
// VALUES are restricted to (a) HTTP methods, (b) status classes ("2xx"),
// (c) route TEMPLATES taken from ServeMux patterns (r.Pattern), which are
// server-defined route shapes like "/v1/applications/{applicationSlug}" —
// never raw request paths, so user-controlled path segments, query strings,
// keys, locales, and values can never appear in metric output. A test pins
// this: a request to a path carrying secret-looking segments produces
// metrics labelled only with the route template.

// metricNamePattern is the Prometheus metric name grammar.
var metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// labelNamePattern is the Prometheus label name grammar.
var labelNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// safeLabelValuePattern restricts label values to a conservative character
// set: route templates, methods, and status classes all fit; arbitrary user
// text (spaces, quotes, non-ASCII, newlines — the injection vectors) does
// not. Empty values are rejected. Raw request paths are excluded NOT by
// character set (a raw path can look like a template) but by construction:
// the middleware only ever labels with ServeMux patterns (r.Pattern), and
// TestInstrumentRedactsUserPaths pins that user path segments never appear.
var safeLabelValuePattern = regexp.MustCompile(`^[a-zA-Z0-9_:/.{}-]+$`)

// Registry collects metric families and renders the Prometheus text
// exposition format. The zero value is not usable; use NewRegistry.
type Registry struct {
	mu       sync.Mutex
	families []*family
	byName   map[string]*family
}

// family is one metric family (name, help, type, label names, children).
type family struct {
	name       string
	help       string
	kind       string // "counter", "gauge", "histogram"
	labelNames []string
	buckets    []float64 // histogram only
	children   map[string]*child
}

// child is one labelled series within a family.
type child struct {
	labelValues  []string
	value        float64  // counter/gauge
	count        uint64   // histogram
	sum          float64  // histogram
	bucketCounts []uint64 // histogram
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{byName: make(map[string]*family)}
}

// Counter registers (or returns) a counter family and returns its handle.
func (r *Registry) Counter(name, help string, labelNames ...string) (*Counter, error) {
	f, err := r.family(name, help, "counter", nil, labelNames)
	if err != nil {
		return nil, err
	}
	return &Counter{registry: r, family: f}, nil
}

// Gauge registers (or returns) a gauge family and returns its handle.
func (r *Registry) Gauge(name, help string, labelNames ...string) (*Gauge, error) {
	f, err := r.family(name, help, "gauge", nil, labelNames)
	if err != nil {
		return nil, err
	}
	return &Gauge{registry: r, family: f}, nil
}

// Histogram registers (or returns) a histogram family and returns its handle.
func (r *Registry) Histogram(name, help string, buckets []float64, labelNames ...string) (*Histogram, error) {
	if len(buckets) == 0 {
		return nil, fmt.Errorf("observability: histogram %q requires at least one bucket", name)
	}
	for i := 1; i < len(buckets); i++ {
		if buckets[i] <= buckets[i-1] {
			return nil, fmt.Errorf("observability: histogram %q buckets must be strictly increasing", name)
		}
	}
	f, err := r.family(name, help, "histogram", buckets, labelNames)
	if err != nil {
		return nil, err
	}
	return &Histogram{registry: r, family: f}, nil
}

func (r *Registry) family(name, help, kind string, buckets []float64, labelNames []string) (*family, error) {
	if !metricNamePattern.MatchString(name) {
		return nil, fmt.Errorf("observability: invalid metric name %q", name)
	}
	for _, label := range labelNames {
		if !labelNamePattern.MatchString(label) {
			return nil, fmt.Errorf("observability: invalid label name %q", label)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.byName[name]; ok {
		if existing.kind != kind || strings.Join(existing.labelNames, ",") != strings.Join(labelNames, ",") {
			return nil, fmt.Errorf("observability: metric %q registered with conflicting type or labels", name)
		}
		return existing, nil
	}
	f := &family{
		name:       name,
		help:       help,
		kind:       kind,
		labelNames: append([]string(nil), labelNames...),
		buckets:    append([]float64(nil), buckets...),
		children:   make(map[string]*child),
	}
	r.families = append(r.families, f)
	r.byName[name] = f
	return f, nil
}

// childKey joins label values unambiguously.
func childKey(values []string) string {
	return strings.Join(values, "\xff")
}

// observe returns the child series for one label-value set, creating it on
// first use. Label values are validated against the safe pattern so
// user-controlled text can never enter metric output.
func (r *Registry) observe(f *family, labelValues []string) (*child, error) {
	if len(labelValues) != len(f.labelNames) {
		return nil, fmt.Errorf("observability: metric %q expects %d label values, got %d", f.name, len(f.labelNames), len(labelValues))
	}
	for _, value := range labelValues {
		if !safeLabelValuePattern.MatchString(value) {
			return nil, fmt.Errorf("observability: unsafe label value %q for metric %q (redaction rule)", value, f.name)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := childKey(labelValues)
	c, ok := f.children[key]
	if !ok {
		c = &child{labelValues: append([]string(nil), labelValues...)}
		if f.kind == "histogram" {
			c.bucketCounts = make([]uint64, len(f.buckets))
		}
		f.children[key] = c
	}
	return c, nil
}

// Counter is a monotonically increasing metric handle.
type Counter struct {
	registry *Registry
	family   *family
}

// Inc adds 1 to the series with the given label values.
func (c *Counter) Inc(labelValues ...string) error {
	return c.Add(1, labelValues...)
}

// Add adds delta to the series with the given label values.
func (c *Counter) Add(delta float64, labelValues ...string) error {
	if delta < 0 {
		return fmt.Errorf("observability: counter %q cannot decrease", c.family.name)
	}
	child, err := c.registry.observe(c.family, labelValues)
	if err != nil {
		return err
	}
	c.registry.mu.Lock()
	child.value += delta
	c.registry.mu.Unlock()
	return nil
}

// Gauge is a point-in-time metric handle.
type Gauge struct {
	registry *Registry
	family   *family
}

// Set sets the series value.
func (g *Gauge) Set(value float64, labelValues ...string) error {
	child, err := g.registry.observe(g.family, labelValues)
	if err != nil {
		return err
	}
	g.registry.mu.Lock()
	child.value = value
	g.registry.mu.Unlock()
	return nil
}

// Inc adds 1 to the series value.
func (g *Gauge) Inc(labelValues ...string) error {
	child, err := g.registry.observe(g.family, labelValues)
	if err != nil {
		return err
	}
	g.registry.mu.Lock()
	child.value++
	g.registry.mu.Unlock()
	return nil
}

// Dec subtracts 1 from the series value.
func (g *Gauge) Dec(labelValues ...string) error {
	child, err := g.registry.observe(g.family, labelValues)
	if err != nil {
		return err
	}
	g.registry.mu.Lock()
	child.value--
	g.registry.mu.Unlock()
	return nil
}

// Histogram is a latency/distribution metric handle.
type Histogram struct {
	registry *Registry
	family   *family
}

// Observe records one observation.
func (h *Histogram) Observe(value float64, labelValues ...string) error {
	child, err := h.registry.observe(h.family, labelValues)
	if err != nil {
		return err
	}
	h.registry.mu.Lock()
	defer h.registry.mu.Unlock()
	child.count++
	child.sum += value
	for i, bucket := range h.family.buckets {
		if value <= bucket {
			child.bucketCounts[i]++
		}
	}
	return nil
}

// Render writes the Prometheus text exposition format for every family,
// sorted by family name then label values for deterministic output.
func (r *Registry) Render(w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	families := append([]*family(nil), r.families...)
	sort.Slice(families, func(i, j int) bool { return families[i].name < families[j].name })
	for _, f := range families {
		if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.kind); err != nil {
			return err
		}
		keys := make([]string, 0, len(f.children))
		for key := range f.children {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			c := f.children[key]
			switch f.kind {
			case "histogram":
				for i, bucket := range f.buckets {
					labels := renderLabels(f.labelNames, c.labelValues, [2]string{"le", strconv.FormatFloat(bucket, 'g', -1, 64)})
					if _, err := fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labels, c.bucketCounts[i]); err != nil {
						return err
					}
				}
				labels := renderLabels(f.labelNames, c.labelValues, [2]string{"le", "+Inf"})
				if _, err := fmt.Fprintf(w, "%s_bucket%s %d\n", f.name, labels, c.count); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s_sum%s %s\n", f.name, renderLabels(f.labelNames, c.labelValues), strconv.FormatFloat(c.sum, 'g', -1, 64)); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s_count%s %d\n", f.name, renderLabels(f.labelNames, c.labelValues), c.count); err != nil {
					return err
				}
			default:
				if _, err := fmt.Fprintf(w, "%s%s %s\n", f.name, renderLabels(f.labelNames, c.labelValues), strconv.FormatFloat(c.value, 'g', -1, 64)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// renderLabels renders {name="value",...} with values escaped per the
// Prometheus text format. Extra labels (the histogram "le") are appended
// inside the braces.
func renderLabels(names, values []string, extra ...[2]string) string {
	if len(names) == 0 && len(extra) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteByte('{')
	first := true
	for i, name := range names {
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.WriteString(name)
		out.WriteString(`="`)
		value := strings.ReplaceAll(values[i], `\`, `\\`)
		value = strings.ReplaceAll(value, `"`, `\"`)
		value = strings.ReplaceAll(value, "\n", `\n`)
		out.WriteString(value)
		out.WriteByte('"')
	}
	for _, pair := range extra {
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.WriteString(pair[0])
		out.WriteString(`="`)
		out.WriteString(pair[1])
		out.WriteByte('"')
	}
	out.WriteByte('}')
	return out.String()
}

// statusRecorder captures the response status code for instrumentation.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// statusClass maps a status code to its class label ("2xx" ... "5xx").
func statusClass(status int) string {
	if status < 100 || status > 599 {
		return "unknown"
	}
	return strconv.Itoa(status/100) + "xx"
}

// Instrument wraps next with request throughput and latency measurement
// (OPS-003): a requests counter by (method, route, status_class) and a
// duration histogram by (method, route). The route label is the ServeMux
// pattern (r.Pattern) — a server-defined template — so user-controlled path
// segments never reach metric output (redaction by construction). Requests
// that match no pattern (404s outside the mux) are labelled "unmatched".
func Instrument(registry *Registry, next http.Handler) http.Handler {
	requests, err := registry.Counter("http_requests_total", "Total HTTP requests by method, route template, and status class.", "method", "route", "status_class")
	if err != nil {
		panic(err)
	}
	duration, err := registry.Histogram("http_request_duration_seconds", "HTTP request latency in seconds by method and route template.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}, "method", "route")
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		route := routeTemplate(r.Pattern)
		_ = requests.Inc(r.Method, route, statusClass(recorder.status))
		_ = duration.Observe(time.Since(start).Seconds(), r.Method, route)
	})
}

// routeTemplate extracts the path template from a ServeMux pattern. Go's
// r.Pattern carries the full "METHOD /path" shape (for example
// "GET /v1/applications/{applicationSlug}"); the method is already a
// separate label, so only the path template is kept. Patterns without a
// method prefix pass through unchanged.
func routeTemplate(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if index := strings.IndexByte(pattern, ' '); index >= 0 {
		return pattern[index+1:]
	}
	return pattern
}
