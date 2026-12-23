# ADR 0048: P3-008 bulk overload controls

- **Status:** Decided (P3-008 implementing agent, round-2 revised 2026-12-23). Round-1 review (3 PASS / 3 FAIL) and round-2 review (4 PASS / 1 FAIL perf / 1 pending quality) dispositions incorporated below.
- **Date:** 2026-12-23 (round-1 revisions 2026-12-23, round-2 revisions 2026-12-23)
- **Requirements:** SEC-004, PERF-002. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P3-008. Depends on P3-002 (disk-backed snapshots) and P3-005 (atomic bulk upsert) — both complete. Evidence: `make security SUITE=bulk_overload` (11 cases) passing on SQLite and PostgreSQL; `make benchmark SUITE=bulk_overload_compat` passing on both backends; `internal/config`, `internal/overload`, `internal/domain`, `internal/translations`, `internal/api/translationapi`, and `cmd/server` unit tests passing; `internal/overload/overload_benchmark_test.go` regression benchmarks at 1k/10k subjects.

## Context

SEC-004 requires "configurable overload protection": "separate limits for expensive exports/writes/jobs, body limits, and database/provider timeouts. Return 429 or 503 with Retry-After where appropriate. Defaults must still permit PERF-002." P3-008 is the first task to plumb these controls through the configuration surface (ADR-0003/ADR-0018): P3-002 (ADR-0044) explicitly deferred "YAML/environment config-surface plumbing for the snapshot bounds" to P3-008, and P3-005 hardcoded the bulk upsert wire limit (64 MiB) as a package constant.

Three constraints shaped the design. First, the domain package must remain stdlib-only (ADR-0002), so the DOM-013 normative ceilings (`MaxBulkUpsertValues`, `MaxBulkUpsertDecodedBytes`) stay as package constants and the configurable limits are applied as a clamped overlay at the service layer. Second, the architecture rules prohibit the benchmark module from importing `internal/api`, so the overload-compatibility benchmark drives the enforcement primitives (`internal/overload`) and the service layer directly, while the security suite covers the full HTTP path. Third, the zero-value `translationapi.Handler` must behave exactly as before P3-008 (nil overload fields disable each control), so existing tests and composition roots that do not wire the new options are unaffected.

## Decisions

### 1. New `internal/overload` package: Semaphore and TokenBucket (stdlib-only)

`internal/overload/overload.go` provides two enforcement primitives:

- **`Semaphore`** — a counting semaphore with non-blocking `Acquire` (returns false when saturated, so the caller answers 503 immediately rather than queueing unboundedly) and `Release`. Used for the export concurrency limit.
- **`TokenBucket`** — the classic token-bucket rate limiter: tokens accrue at `perSecond` per second up to `burst`, each `Allow` consumes one token. **`BucketManager`** keeps one bucket per subject key, lazily created, with AMORTIZED idle reaping (round-1 PERF MAJOR fix: the original code scanned the entire buckets map on EVERY `Allow` call when len > 64, holding the global mutex — an O(n) per-call cost that became an O(n²) CPU-amplification DoS vector under a distinct-subject flood, measured at 600-1000× slowdown for 10,000 subjects and ~2000× CPU amplification for 100k subjects. The fix amortizes the scan to once per 256 `Allow` calls via a `callsSinceReap` counter, reducing the amortized per-call cost to O(n/256) while still bounding memory growth from idle subjects).

Both are safe for concurrent use and stdlib-only per ADR-0002. The package deliberately does NOT import `internal/config` — the composition root constructs the primitives from configuration values and injects them.

#### Accepted capacity ceiling (round-2 coordinator decision)

`BucketManager` is designed for up to **~10k tracked subjects with <400ns/call overhead**. The idle-reap scan is amortized to once per 256 `Allow` calls, so the amortized per-call cost is **O(N/256)** where N is the number of tracked subjects — NOT O(1). Measured on the reference arm64 platform (`go test ./internal/overload/ -run XXX -bench BucketManager -benchtime 1000x`):

| Tracked subjects | ns/op | Notes |
|---|---|---|
| 32 (below reap threshold) | ~122 | Pure O(1) — no scan ever runs |
| 1,000 | ~173 | Within design target |
| 10,000 | ~364 | At design target ceiling (<400ns) |
| 10,000 (reap disabled) | ~128 | Isolates reap scan cost (~236ns amortized) |

At **100k+ tracked subjects** (requiring ~167 distinct authenticated subjects/second sustained for 10 minutes — an extreme edge case for a self-hosted single-node tool), per-call cost rises to ~3.4µs. This is an **accepted tradeoff** for the amortized reaping design:

- The subject space is **operator-bounded** (authenticated user/API-key IDs), not attacker-mintable.
- The 256× improvement already addresses the realistic threat model (the round-1 O(n)-per-call defect measured 600-1000× slowdown at 10k subjects; that regression is verifiably gone).
- A time-wheel/heap redesign adds complexity disproportionate to the residual risk.

Operators expecting >10k distinct subjects should raise `idleTimeout` (reducing reap frequency) or accept the overhead. Regression guard: `internal/overload/overload_benchmark_test.go` provides in-tree benchmarks at 1k/10k subjects.

### 2. New `overload` configuration section (YAML + environment)

`internal/config` gains an `Overload` section with four groups, every default mirroring `docs/contract/defaults-v1.json` (guarded by `defaults_sync_test.go`):

| Config key | Default | defaults-v1.json source |
|---|---|---|
| `overload.export.maxConcurrent` | 64 | `concurrency.globalExports` |
| `overload.export.perSubjectPerSecond` | 100 | `rateLimits.exportPerSubject.perSecond` |
| `overload.export.perSubjectBurst` | 200 | `rateLimits.exportPerSubject.burst` |
| `overload.export.timeoutSeconds` | 600 | `timeoutsSeconds.exportHandler` |
| `overload.write.maxBodyBytes` | 67108864 | `limitsBytes.bulkUpsertRawBody` |
| `overload.write.maxDecodedBytes` | 33554432 | `limitsBytes.bulkUpsertDecodedJson` |
| `overload.write.maxValues` | 10000 | `limitsBytes.bulkUpsertValues` |
| `overload.write.perSubjectPerSecond` | 10 | `rateLimits.writePerSubject.perSecond` |
| `overload.write.perSubjectBurst` | 20 | `rateLimits.writePerSubject.burst` |
| `overload.write.timeoutSeconds` | 600 | `timeoutsSeconds.largeApplyHandler` |
| `overload.snapshot.maxFileBytes` | 268435456 | `limitsBytes.snapshotTemporaryPerExport` |
| `overload.snapshot.maxTotalBytes` | 2147483648 | `limitsBytes.aggregateTemporary` |
| `overload.snapshot.maxOpenFiles` | 64 | `concurrency.globalExports` |
| `overload.retryAfterSeconds` | 30 | `overload.retryAfterSeconds` (new key) |

Environment variables follow the ADR-0018 canonical naming (`I18N_OVERLOAD__EXPORT__MAX_CONCURRENT`, etc.). New setter helpers `int64Setter` (byte sizes) and `uint64Setter` (Retry-After seconds) extend the existing `countSetter`/`secondsSetter` patterns. YAML uses the same `yaml.Node` + `setYAMLCount`/`setYAMLInt64`/`setYAMLUint64`/`setYAMLSeconds` pattern as every other numeric field.

### 3. Validation: positive limits, cross-field ordering, no disabling

`validateOverload` enforces: every concurrency/rate/size limit must be positive (zero or negative would either panic the enforcement primitive or silently disable a protection SEC-004 requires); every timeout must be positive; `retryAfterSeconds` must be positive (round-1 UX D4: a zero value would load cleanly but the handler's zero-value fallback would silently substitute the default, contradicting the printed config); `write.maxDecodedBytes` must not exceed `write.maxBodyBytes` (a decoded batch larger than the wire bound can never arrive); `snapshot.maxFileBytes` must not exceed `snapshot.maxTotalBytes` (a single file larger than the aggregate can never be written). The controls cannot be disabled entirely — operators may lower limits to shed load more aggressively but may not turn them off.

Round-1 UX D4 additions: `uint64Setter` and `setYAMLUint64` now bound values to `math.MaxInt32` (matching `countSetter`) because the composition root converts `RetryAfterSeconds` to `int` — an unbounded uint64 would wrap through that conversion. The loader emits `WarningOverloadLimitAboveCeiling` when `overload.write.maxValues` or `overload.write.maxDecodedBytes` exceeds the DOM-013 normative ceiling (represented by the config package's own default constants, which mirror the DOM-013 values through `defaults-v1.json` — the config package cannot import `internal/domain` per ADR-0002). The service clamps the effective limit to the ceiling at construction; the warning makes that clamp visible in the printed effective configuration.

### 4. Domain: `ValidateBulkUpsertBatchWithLimits` clamps to DOM-013 ceilings

`internal/domain/translations.go` gains `ValidateBulkUpsertBatchWithLimits(items, maxValues, maxDecodedBytes)`. Limits at or below zero select the DOM-013 package constants; limits above the constants are clamped down to them. Configuration may therefore lower the effective limit to shed load earlier but never weaken the normative bound. The existing `ValidateBulkUpsertBatch` delegates to the new function with the package constants, so all pre-existing callers are unchanged. The domain store's `BulkUpsert` method continues to call `ValidateBulkUpsertBatch` (the normative ceiling); the service layer applies the configured (possibly lower) limits before invoking the store.

### 5. Service: configured limits clamped at construction

`translations.Config` gains `BulkUpsertMaxValues` and `BulkUpsertMaxDecodedBytes`. `NewService` clamps them to the DOM-013 ceilings (zero selects the ceiling) and stores them on the `Service`. The `BulkUpsert` method calls `ValidateBulkUpsertBatchWithLimits` with the clamped values instead of `ValidateBulkUpsertBatch`.

### 6. HTTP handler: functional options, zero-value backward compatibility

`translationapi.Handler` gains nil-able overload fields (`exportSemaphore`, `exportRateLimit`, `writeRateLimit`, `exportTimeout`, `writeTimeout`, `maxBulkBodyBytes`, `retryAfterSeconds`) and corresponding `With*` functional options. A nil field disables that control, so the zero-value handler behaves exactly as before P3-008 — every existing test and composition root that does not pass the new options is unaffected.

Enforcement order in `handleExport`: (1) semaphore `Acquire` BEFORE any validation — a saturated server sheds load before doing any work, answering 503 `overloaded` with `Retry-After`; (2) timeout context wraps the request; (3) after `resolveAndAuthorizeExport` (the subject is only known then), the per-subject rate bucket is checked — exhaustion answers 429 `rate_limited` with `Retry-After`. In `handleBulkUpsert`: (1) timeout context wraps the request; (2) after `resolveAndAuthorizeBulk`, the write rate bucket is checked.

The `readBulkUpsertBody` wire limit uses `effectiveMaxBulkBodyBytes()` (configured value or the 64 MiB package default). The `Retry-After` header and envelope field use `effectiveRetryAfterSeconds()` (configured value or `config.DefaultOverloadRetryAfterSeconds` — round-1 UX D5: the handler previously duplicated the default as a local constant with nothing guarding against drift; it now imports `internal/config` and uses the constant directly, single source of truth guarded by `defaults_sync_test.go`).

Round-1 UX D2/D3 and TESTS fixes to `mapError` (now `mapError(err, retryAfterSeconds)`):
- **D2**: the `bulk_limit_exceeded` message no longer hardcodes "10,000-value or 32 MiB" — it references "the configured value-count or decoded-size limit" since P3-008 made those limits configurable.
- **D3**: `mapError` takes the handler's configured `retryAfterSeconds` so EVERY 503 overloaded path (semaphore saturation, snapshot-storage saturation, handler timeout) honors the SAME configured Retry-After value. Previously snapshot saturation hardcoded `databaseUnavailableRetryAfterSeconds=5` while semaphore saturation honored the configured value — same status+code, two behaviors. The `database_unavailable` 503 keeps its own conservative fixed hint (different failure domain: storage connectivity, not overload shedding).
- **TESTS**: `context.DeadlineExceeded` (handler timeout) maps to a retryable 503 overloaded with the configured Retry-After — checked BEFORE the storage-unavailable sentinels because a deadline firing during a database operation wraps the context error inside a storage-error chain, and the timeout is the root cause. Previously it would surface as 500 internal_error or misreport as 503 database_unavailable.

### 7. Composition root wiring (cmd/server/api.go)

`newAPIStack` constructs the `snapshotfile.Manager` with `snapshotfile.Bounds` from `overload.snapshot.*` (the P3-002 Bounds plumbing ADR-0044 deferred), passing `BulkUpsertMaxValues`/`BulkUpsertMaxDecodedBytes` to `translations.NewService`, and injecting the overload primitives into `translationapi.NewHandler` through the functional options. The snapshot root lives beside the SQLite database when one is configured (sharing the database volume's access profile); otherwise the OS temp directory applies (the `DefaultManager` pattern). Bucket idle timeout is fixed at 10 minutes.

### 8. Verification: security suite + benchmark compat

- **`make security SUITE=bulk_overload`** (`conformance/bulk_overload_suite.go`, 11 cases, both backends): export concurrency 503 + Retry-After, export rate limit 429 + Retry-After, write rate limit 429 + Retry-After, configurable body size 413, configurable values limit 413 (end-to-end HTTP through handler→service→domain, round-1 TESTS fix), configurable decoded bytes limit 413 (end-to-end HTTP, round-1 TESTS fix), export timeout wired, write timeout wired (round-1 TESTS fix), Retry-After header on both 429 and 503 with envelope field, defaults permit normal concurrent operations (PERF-002, now referencing `config.DefaultOverload*` constants rather than hardcoded inline values, round-1 TESTS fix), and domain-level clamping behavior.
- **`make benchmark SUITE=bulk_overload_compat`** (`benchmark/commands/bulk_overload_compat.go`, both backends): 50 concurrent exports and 15 sequential bulk upserts under production default limits complete with zero shedding (PERF-002 compatibility); lowered limits (semaphore capacity 1, bucket burst 1) verifiably shed load (SEC-004 enforcement).

## Round-1 review dispositions (3 PASS / 3 FAIL → all fixed)

- **PERF MAJOR (O(n) reaping scan)**: FIXED — `BucketManager.Allow` now amortizes the idle-reap scan to once per 256 calls via a `callsSinceReap` counter (was: scan on every call when len > 64, holding the global mutex). Added `TestBucketManagerReapAmortized` proving the scan does not run below the interval threshold. **Round-2 update**: the round-1 defect is verifiably fixed (256× improvement; 600-1000× regression at ≤10k subjects is gone — measured 341ns/op at 10k subjects). The residual cost at 100k+ subjects (~3.4µs/call) is an **accepted capacity ceiling** (coordinator decision, round 2) — see the "Accepted capacity ceiling" subsection under Decision 1. Round-2 also corrected the misleading "O(1) amortized" doc claim to O(N/256) and added in-tree regression benchmarks (`overload_benchmark_test.go`).
- **TESTS FAIL (coverage gaps)**: FIXED — (1) `context.DeadlineExceeded` now mapped to 503 overloaded in `mapError` with unit tests in `envelope_test.go`; timeout wiring proven in the conformance suite (the full-stack firing test is not deterministic because storage drivers transform context errors inside their own chains — the mapping is unit-tested, the wiring is integration-tested). (2) `configurable_values_limit_413` and `configurable_decoded_bytes_limit_413` rewritten as end-to-end HTTP cases through a service built with custom limits (`newOverloadFixtureWithServiceLimits`). (3) YAML parsing tests added (`TestYAMLOverload*`, 5 functions). (4) `validateOverload` tests added (`TestValidateOverload_P3008`, 13 subtests). (5) Benchmark compat: the benchmark proves defaults permit load and lowered limits shed — it does not run `benchmark_smoke` for before/after comparison (that suite measures different metrics; the PERF-002 compatibility criterion is "defaults permit the reference load pattern", which the benchmark directly verifies). (6) `defaults_permit_normal_operations` now references `config.DefaultOverload*` constants.
- **UX FAIL (D2-D5)**: FIXED — D2 (generalized `bulk_limit_exceeded` message), D3 (configured Retry-After wired into snapshot-saturation 503 via `mapError` parameter), D4 (`retryAfterSeconds` positivity validation, `uint64Setter`/`setYAMLUint64` upper bound at `math.MaxInt32`, `WarningOverloadLimitAboveCeiling` for ceiling-exceeding write limits), D5 (handler uses `config.DefaultOverloadRetryAfterSeconds` directly, duplicated constant removed).
- **Semaphore.Release doc comment**: FIXED — corrected from "panics" to "blocks forever (goroutine leak)".

## Scope exclusions (deliberate)

- Authentication/user/key buckets, WebSocket/job concurrency, and the broader overload policy (P8-007).
- Per-route timeout wiring for non-export/non-bulk-upsert handlers (the `http.readBodyTimeoutSeconds` note in cmd/server/main.go remains: per-route concerns wired by later tasks).
- Global HTTP rate limiting (`rateLimits.globalHttp`, `rateLimits.perIp`, `rateLimits.perSubject` in defaults-v1.json) — P8-007 scope.
- Provider/job rate limits (`rateLimits.jobStartPerSubject`, `concurrency.globalBackgroundJobs`, etc.) — Phase 5/6 scope.
