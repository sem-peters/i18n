# ADR-0074: P8-007 overload and timeout protection certification (partial)

- Status: Decided (P8 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: SEC-004, PERF-002
- Supersedes: none
- Superseded by: none

## Context

P8-007 requires authentication/user/key buckets, expensive-operation limits,
WebSocket/job concurrency, body limits, timeouts, and retry headers to pass
abuse tests without breaking benchmark defaults, verified by
`make security SUITE=overload_protection` and
`make benchmark SUITE=overload_benchmark_compat`. Most controls already
existed with evidence under different suite names (`bulk_overload` security
suite, `bulk_overload_compat` benchmark); the authentication buckets had
unit evidence only; WebSocket/job concurrency limits do not exist yet.

## Decision

Add the `overload_protection` security suite (six cases, both backends) at
the exact suite name the plan names:

1. `export_concurrency_limit_503_with_retry_after`,
   `write_rate_limit_429_with_retry_after`,
   `retry_after_header_on_429_and_503`, and
   `defaults_permit_normal_operations` reuse the proven `bulk_overload` case
   bodies directly (each case runs on its own fresh isolated target), so the
   expensive-operation limits, retry headers, and PERF-002 default
   compatibility are certified under the P8-007 suite name without
   duplicating case logic.
2. `auth_login_per_ip_bucket_429` (new) — with the documented default
   (30/min per IP, burst 10) and the leg's frozen clock, the eleventh rapid
   login from one address is 429 rate_limited with Retry-After; distinct
   account emails isolate the per-IP bucket; a different address is still
   admitted.
3. `auth_login_per_account_bucket_429` (new) — with the documented default
   (10/min per account, burst 5), the sixth login for one account from
   distinct addresses (fresh per-IP buckets) is 429 rate_limited with
   Retry-After; a different account is unaffected.

Honest gap: WebSocket connection-concurrency limits (internal/realtime) and
auto-translate job-concurrency limits (internal/autotranslate) are NOT
implemented; no case claims them. They remain open P8-007 implementation
work. The `overload_benchmark_compat` benchmark name from the plan is
similarly realized today by the existing `bulk_overload_compat` benchmark
(`make benchmark SUITE=bulk_overload_compat`), which proves the default
controls permit sustained load while lowered limits shed it.

## Consequences

- The plan-named security suite exists and passes on both backends; the
  authentication buckets now have end-to-end abuse evidence, not just unit
  tests.
- The remaining P8-007 scope (WebSocket/job concurrency controls) is
  explicitly tracked instead of being silently claimed.

## Evidence

- `make security SUITE=overload_protection` — all 6 cases PASS on SQLite and
  PostgreSQL with a dispatcher-validated kind "security" envelope.
- `make benchmark SUITE=bulk_overload_compat` — existing PERF-002/SEC-004
  benchmark evidence (ADR for P3-008).
