# P0-004 / P0-007 verification

Date: 2026-12-22  
Scope: `internal/storage/**`, `internal/testutil/**`, `conformance/**`, and `tests/harness/**` only.

The PostgreSQL runs below used the disposable PostgreSQL 16.10 DSN supplied by the coordinator (loopback port 15432). The credential is intentionally redacted in this report; `$I18N_POSTGRES_DSN` below means that exact supplied value. No DSN or credential was written into source files.

## Implemented infrastructure

- `internal/storage`: `database/sql` SQLite/PostgreSQL handles, unique temporary SQLite files, unique PostgreSQL schemas with per-connection `search_path`, schema cleanup, pool configuration, backend placeholder/identifier helpers, versioned transactional migrations with hooks and backend-specific SQL, and transaction helpers with boundary failure hooks. Post-commit hook failures explicitly report that the commit completed.
- `conformance`: reusable `Suite`/`Case`/`Context`, environment-selected backend legs, isolated setup and cleanup, migration fixtures, `SuiteManifest`, and the executable `harness_smoke` suite. The same four smoke scenarios run against both backends: migration/CRUD (including backend-specific DDL), migration-hook rollback, transaction rollback/failure injection, and isolated targets.
- `internal/testutil`: manual/real clocks, deterministic monotonic ULIDs and parsing, retention boundaries, in-memory idempotency single-flight/replay with scope/payload/expiry checks and execution/provider counts, retry policy with backoff/jitter/Retry-After, named crash points, scripted fake Google provider, RFC 6455 test client, and deterministic reconnecting client support.
- `tests/harness`: deterministic retry, permanent-error/retry-ceiling, ULID/retention, concurrent single-flight/replay/provider-count, scope isolation, failed-execution retry, crash-point, clock, rollback, reconnect, SQL-helper, and real WebSocket handshake/fragmentation tests.

## Lint and correctness fixes

The first targeted golangci run found five owned-file issues: two unchecked `Close` calls in tests, one ineffectual `delay` assignment in `internal/testutil/retry.go`, one `fmt.Sprintf`/`WriteString` staticcheck finding in `internal/storage/backend.go`, and one tagged-switch suggestion in `tests/harness/websocket_test.go`. All were fixed without changing test expectations or retry semantics. The final targeted run reports **0 issues**.

Correctness review also covered backend isolation and failure honesty. In particular, PostgreSQL DSNs are no longer copied into SQLite configs (there is a regression test), cleanup errors are joined rather than silently discarded, empty/nil suites are rejected before backend skipping, and an after-commit failure cannot be mistaken for a rollback.

## Commands and results

### Formatting, lint, and vet

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH /tmp/opencode/go-toolchain/go/bin/gofmt -l internal/storage internal/testutil conformance tests/harness
```

Result: no output (all owned Go files formatted).

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH .tmp/tools/golangci-lint run --config .github/golangci.yml ./internal/storage/... ./internal/testutil/... ./conformance/... ./tests/harness/...
```

Result: `0 issues` (exit 0).

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH /tmp/opencode/go-toolchain/go/bin/go vet ./internal/storage/... ./internal/testutil/... ./conformance/... ./tests/harness/...
```

Result: no output (exit 0).

A full-repo lint attempt with the same configuration was also made:

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH .tmp/tools/golangci-lint run --config .github/golangci.yml ./...
```

Result: blocked by an other-owned typecheck error, `benchmark/datasetadapter/factory_test.go:85:2: declared and not used: ctx`. No other-owned file was edited.

### Race-enabled owned packages with both backends

```bash
I18N_POSTGRES_DSN="$I18N_POSTGRES_DSN" I18N_REQUIRE_POSTGRES=1 \
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
/tmp/opencode/go-toolchain/go/bin/go test -race -count=1 \
  ./internal/storage/... ./internal/testutil/... ./conformance/... ./tests/harness/...
```

Result: PASS. Latest uncached output included `ok github.com/sempeters/i18n/conformance 1.194s` and `ok github.com/sempeters/i18n/tests/harness 1.007s`; the two infrastructure packages reported no test files. This run executed both SQLite and PostgreSQL conformance legs because the DSN was set and PostgreSQL was required.

### Direct shared smoke suite, unchanged on both backends

```bash
I18N_POSTGRES_DSN="$I18N_POSTGRES_DSN" I18N_REQUIRE_POSTGRES=1 \
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
/tmp/opencode/go-toolchain/go/bin/go test -v -count=1 ./conformance \
  -run '^TestHarnessSmoke_ARC_002_ARC_003$'
```

Result: PASS (`ok .../conformance 0.086s`). All four scenarios passed under both `sqlite` and `postgres`: `migration_and_crud`, `migration_hook_rollback`, `transaction_rollback_and_failure_injection`, and `isolated_targets`.

The deterministic doubles suite was run separately:

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
/tmp/opencode/go-toolchain/go/bin/go test -v ./tests/harness -count=1
```

Result: all 10 tests passed (`ok .../tests/harness 0.002s`), including retry, single-flight/replay, provider call counts, crash points, reconnect, and WebSocket framing.

### Portable pure-Go build and cleanup

```bash
CGO_ENABLED=0 I18N_POSTGRES_DSN="$I18N_POSTGRES_DSN" I18N_REQUIRE_POSTGRES=1 \
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
/tmp/opencode/go-toolchain/go/bin/go test -count=1 \
  ./internal/storage/... ./internal/testutil/... ./conformance/... ./tests/harness/...
```

Result: PASS (`conformance 0.112s`, `tests/harness 0.011s`). A post-run query for schemas named `i18n_%` returned no rows, confirming the isolated PostgreSQL schemas were dropped.

### Availability honesty checks

With all PostgreSQL DSN variables unset, the direct smoke command passed every SQLite scenario and reported the PostgreSQL parent as **SKIP** with `PostgreSQL unavailable ... this backend was not run`; it did not claim a PostgreSQL pass. With `I18N_REQUIRE_POSTGRES=1` and no DSN, the same suite failed with `PostgreSQL is required but I18N_POSTGRES_DSN is not set`. A supplied DSN pointing at an unused loopback port failed the PostgreSQL leg with connection refused rather than skipping it.

## Dependencies

No `go.mod` or `go.sum` edits were made. The existing root module entries satisfy the imports:

- `github.com/jackc/pgx/v5 v5.13.0`
- `modernc.org/sqlite v1.64.0`

The WebSocket and ULID utilities use the Go standard library; no additional dependency is required.

## Remaining integration needs / external blockers

1. The root-owned executable `scripts/conformance/harness_smoke.sh` was absent at the latest check. Consequently `make conformance SUITE=harness_smoke` returned the root runner's `suite_not_implemented` result (make exit 2, runner exit 3). The separate integration agent owns that wrapper; it should invoke the direct test above, preserve the SQLite/PostgreSQL legs and SKIP/FAIL distinction, and emit the required machine-readable summary. No Makefile, script, or root file was changed here.
2. Full-repo verification is not currently green for reasons outside this ownership: the full lint attempt has the `benchmark/datasetadapter/factory_test.go` unused-`ctx` typecheck error above, and an earlier full `go test ./...` attempt passed the owned packages but timed out after 10 minutes in other-owned `benchmark/runner.TestSustainedSmokePublishesRawSamplesWithoutClaim`. Those files were not modified.

---

# Contract-alignment and stabilization addendum (2026-12-22)

## Scope and evidence limits

This addendum records the strict ULID/retry/backoff/idempotency migration and the later timer/reconnect stabilization. It does **not** mark Phase 6, production API-008, production retry, or every requested conformance feature complete. The timer specialist owns `internal/testutil/idempotency.go` and `internal/testutil/clock.go`; a separate test owner owns `tests/harness/idempotency_test.go`. Their files were not edited during the final retry/reconnect stabilization.

## Current public contract fixtures

- `ParseULID` and `ParseAPI008ULID` accept only canonical uppercase ULIDs and reject lowercase and I/L/O lookalikes without normalization. `ParseULIDLiberal` is explicitly isolated for non-API-008 generic fixtures.
- `RetryPolicy`/`DoWithRetry` model ADR-0012 provider behavior: four total attempts (three retries), 250 ms initial backoff, 4 s ceiling, multiplier 2, full jitter, later-of relative/HTTP-date Retry-After, 60 s Retry-After/overall limits, and 15 s attempt timeout. `BackoffPolicy`/`DoWithLowLevelRetry` are explicitly non-contract fixtures used by reconnect and algorithm tests.
- `ReconnectingWebSocketClient` uses `BackoffPolicy`, distinguishes initial `Connect` from transport `Reconnect`, and preserves `OnReconnect`/resume ordering after dial failure.
- Canonical fixture APIs hash validated JSON/NDJSON bodies and closed API-008 envelopes with decoded targets, sorted duplicate-preserving filters, body media/schema/hash, and optional receipts. `NewIdempotencyRequest` requires strict `KeyText` and a matching canonical `Envelope`; arbitrary literal payload hashes are rejected.
- The idempotency model uses 4096-byte summaries, one-time first-response/secret redaction markers, durable `jobCreatedAt` through `ReplayExpiryAt`/`ClassifyReplayAt`, 400/30-day defaults and minima, no maximum under the latest coordinator ruling (4000 days is accepted), exact `>=` boundaries, 300 s future skew, and a default 30 s single-flight wait with typed 503/`Retry-After: 1` timeout. Unknown/uncertain outcomes require `idempotency_recovery_required` and are not automatically reexecuted; known failure statuses replay as completed outcomes.
- `RetentionPolicy.ReplayExpiry` and `ClassifyReplay` remain explicitly deprecated non-contract compatibility fixtures. Acceptance code must use the `...At` forms with durable `jobCreatedAt`.

## Timer specialist constraints and root-cause evidence

- Preserve the 30 s default, typed 503 `idempotency_wait_timeout`, one-second `Retry-After`, and proof that timeout/cancellation never starts another execution or provider call.
- Every ready/cancel/timeout path must cancel its timer context, receive and handle `timerResult`, and decrement the recorder waiter exactly once. Expected `context.Canceled`/`context.DeadlineExceeded` cleanup is distinct from an unexpected clock failure.
- `ManualClock.Sleep` must register a waiter before `WaitForSleepers` returns, wake deadlines at `now >= deadline`, and remove cancelled waiters while notifying `WaitForSleepers` listeners.
- The shared unexported `unexpectedTimerStopError` currently lives in `internal/testutil/retry.go`: nil and expected cancellation/deadline return nil; other errors are returned. The specialist may move it deliberately, but the retry and idempotency migrations must remain atomic.
- The isolated `default_single_flight_timeout` test passed once and then passed **500 consecutive race-enabled runs** before the specialist handoff. No persistent failure was reproduced, so no speculative `ManualClock` change was made. A possible test-side race is advancing after recorder waiter registration but before timer registration; `WaitForSleepers` is the required synchronization when probing the clock. This is a hypothesis, not a demonstrated implementation root cause.

## Exact stabilization evidence

The DSN literal is redacted here; `$I18N_POSTGRES_DSN` denotes the exact coordinator-provided value used in these runs.

```bash
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -run '^$' \
  ./internal/testutil ./tests/harness ./conformance
```

Result: all three packages compiled.

```bash
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -race -v -count=1 -timeout=60s \
  ./tests/harness -run '^(TestProvider|TestReconnect|TestDeterministicWebSocket)'
```

Result: PASS. Covered four-attempt ceiling, full-jitter ceilings/bounds, later-of relative and HTTP-date Retry-After, Retry-After/overall limits, attempt deadline, permanent errors, timer-stop error cleanup, and dial-failure-then-success resume ordering.

```bash
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -race -v -count=1 -timeout=60s \
  ./tests/harness -run '^TestCanonical'
```

Result: PASS. Both authoritative JSON/NDJSON vectors matched. Independent Perl canonicalization supplied the pinned target/filter/receipt/receipt-removal/sorted-duplicate-filter hashes; all matched. Noncanonical JSON/NDJSON rejection also passed.

```bash
I18N_POSTGRES_DSN="$I18N_POSTGRES_DSN" I18N_REQUIRE_POSTGRES=1 \
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -race -count=1 -timeout=90s \
  ./internal/testutil ./tests/harness ./conformance
```

Result: PASS (`tests/harness 1.022s`, `conformance 1.184s`; `internal/testutil` has no direct test files).

```bash
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go vet ./internal/testutil ./tests/harness ./conformance
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  .tmp/tools/golangci-lint run --config .github/golangci.yml \
  ./internal/testutil/... ./tests/harness/... ./conformance/...
```

Result: vet exited 0 with no output; targeted golangci reported `0 issues`.

```bash
I18N_POSTGRES_DSN="$I18N_POSTGRES_DSN" I18N_REQUIRE_POSTGRES=1 \
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -v -count=1 ./conformance \
  -run '^TestHarnessSmoke_ARC_002_ARC_003$'
```

Result: PASS (`0.080s`). All four existing smoke scenarios passed on both SQLite and PostgreSQL.

A current full compile-only command was also run:

```bash
GOFLAGS=-mod=readonly PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  /tmp/opencode/go-toolchain/go/bin/go test -run '^$' ./...
```

Result: owned packages and `cmd/conformance` compiled, but the full command failed in other-owned `benchmark/datasetadapter/factory.go:71:18` because `ProfileVerifier` is undefined; dependent benchmark packages also failed. No dataset/adapter/root file was edited.

## Remaining blockers / work not claimed complete

1. The latest feature freeze stopped further feature work. Required-mode backend selection (`I18N_CONFORMANCE_BACKENDS=sqlite` with required PostgreSQL), the ADR-0018 canonical environment/alias-conflict matrix, TR-005/TR-009 atomic-apply/cancellation model scenarios, and SQLite WAL/pragma conformance assertions are **not claimed implemented by this addendum**. They remain assigned integration work, not passing evidence.
2. SQLite WAL/normal-operation pragma changes and migration `AfterMigration`/cleanup changes belong to the architecture/storage owner. The current adapter must not be described as WAL-compliant without that owner’s change and conformance evidence.
3. The root/wrapper owner must adopt canonical ADR-0018 environment names and alias-conflict handling, preserve required PostgreSQL legs, and emit honest machine-readable summaries. No cmd/scripts/root files were edited here.
4. Full-repository compile/lint/test status remains subject to the other-owned benchmark failures above and any separately reported runner failures. Targeted green evidence must not be represented as a full-repository gate.
