# ADR 0067: P8-006 protected Prometheus metrics with redaction by construction (OPS-003, SEC-003, AUTH-010)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P8-006 (metrics + redaction half; structured-correlation-log and OTLP halves remain)
- **Requirements:** OPS-003, SEC-003, AUTH-010
- **Depends on:** P2-001 (authorization engine), P2-005 (reqscope Authenticator), P1-002 (health endpoints)

## Context

OPS-003 requires protected Prometheus metrics measuring API latency/throughput (and later WebSocket, job, and provider behavior), with secrets and translation content redacted by default. Liveness/readiness endpoints already exist; the metrics surface was missing.

## Decisions

### D-01 — `internal/observability` registry and middleware

A small dependency-free registry (Counter/Gauge/Histogram families) rendering the Prometheus text exposition format deterministically (families sorted by name, series by label values). `Instrument(registry, next)` measures `http_requests_total{method,route,status_class}` and `http_request_duration_seconds{method,route}` around the ServeMux so route labels come from `r.Pattern` — server-defined templates — read after routing. Go's pattern carries the method prefix ("GET /path"); `routeTemplate` strips it since method is a separate label.

### D-02 — Redaction by construction

Label values are validated against a conservative character set rejecting the injection vectors (spaces, quotes, non-ASCII, newlines, empty). Raw request paths are excluded NOT by character set (a raw path can look like a template) but by construction: the middleware only ever labels with ServeMux patterns, pinned end-to-end by `telemetry_redact_user_paths` — requests whose raw paths carry secret-looking segments produce output containing only the template. Histogram `le` labels render inside the braces per the exposition format.

### D-03 — Protected endpoint with a dedicated action

`GET /metrics` mounts behind the reqscope Authenticator (unauthenticated → 401) and requires the new instance-scoped action `ops.metrics.read` (`internal/authz`): instance administrators allowed, plain users and API-key subjects denied (AUTH-010). The handler lives in `internal/observability` (not the composition root) so conformance suites exercise the full authenticated flow, matching the repo handler convention.

### D-04 — Composition-root wiring

`newAPIStack` creates the registry, instruments the /v1 mux (inside the Authenticator so only routed requests are measured with correct patterns), and exposes `metricsHandler` (Authenticator-wrapped) on the apiStack; `main.go` mounts it via `newHTTPServerWithAPIAndMetrics`. Existing constructor signatures are preserved (new variants delegate with nil), so pinned tests are untouched.

## Consequences

- Operators get a protected, scrapeable metrics endpoint whose output cannot leak user data by construction.
- WebSocket connection gauges, job-state metrics, and provider-usage counters plug into the same registry (P8-006 remainder); structured correlation logs and optional OTLP remain.
- The new authz action is instance-scoped only; application-scoped use is an invalid request.

## Verification

- `go test ./internal/observability/` — 6 tests: render format, registry validation, label redaction, middleware template labelling, unmatched routes, deterministic output.
- `go test ./cmd/server/` — construction validation, fail-closed 401, engine semantics of `ops.metrics.read` (admin allow / user deny / API-key deny / application-scope invalid), registry render.
- `make security SUITE=telemetry_redaction` — 4 cases on both backends through the real Authenticator: unauthenticated 401, non-admin 403, admin 200 with Prometheus output, end-to-end path redaction.
