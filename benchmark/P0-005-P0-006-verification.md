# P0-005 / P0-006 verification

Date: 2026-12-22  
Scope: `benchmark/**` and `cmd/benchmark/**` only. No plan checkboxes were changed.

## Integrity statement

No SQLite, PostgreSQL, product-server, reference-hardware, or 60-minute acceptance benchmark was run. Smoke targets are explicitly synthetic. Final smoke reports have `acceptance_eligible=false` and `performance_status="not_measured"`; synthetic cgroup evaluations are `not_eligible`. No performance pass is claimed.

## Parser and lint: before / after

### Reported before

- Integrated `make lint` stopped at `benchmark/datasetadapter/factory_test.go:134:1: expected declaration, found '}'`, exit 2.
- After removing that brace, the next test/vet/lint run found an unused `ctx` at `factory_test.go:85`.
- After that typecheck fix, targeted golangci reported exactly 25 issues:
  - 12 `errcheck` findings (unchecked output writes and deferred closes).
  - 1 `govet` finding (`reflect.Ptr` inline warning).
  - 11 `staticcheck` findings (four deprecated `rand.Seed` calls, six nil-context calls, and one embedded-selector simplification).
  - 1 `unused` finding (`fakeDatasetIdentity`).

### Fixes

- Removed the extra declaration brace, unused context, and dead test type.
- Replaced deprecated global seeding with local `rand.Rand`; the independence test still advances package-level random state.
- Replaced lint-flagged nil-context calls with `context.TODO` positive checks or canceled-context negative checks. Production nil validation was not changed.
- Checked command output errors and joined deferred file/response-body close errors into returned errors.
- Used `reflect.Pointer` (the Go 1.27 name for the same kind as `reflect.Ptr`).
- Simplified the promoted fingerprint selector without changing its value.
- A direct smoke rerun then exposed concurrent synthetic WebSocket publishes arriving out of order. The smoke hub now serializes publishes, and the runner reports `out_of_order_events` separately from true `duplicate_events`. Reference delivery checks require both to be zero; no threshold was relaxed.

## Final commands and exact results

All Go commands used Go 1.27.5 from `/tmp/opencode/go-toolchain/go/bin`.

### Formatting

```bash
/tmp/opencode/go-toolchain/go/bin/gofmt -w benchmark cmd/benchmark
/tmp/opencode/go-toolchain/go/bin/gofmt -l benchmark cmd/benchmark
```

Result: exit 0; `gofmt -l` printed no files.

### Race tests

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  go test -race -timeout=180s ./benchmark/... ./cmd/benchmark/...
```

Result: exit 0. Passing packages included `benchmark/dataset`, `benchmark/datasetadapter`, `benchmark/httpadapter`, `benchmark/memory`, `benchmark/metrics`, and `benchmark/runner`. `benchmark/commands`, `benchmark/smoke`, and `cmd/benchmark` compiled successfully and reported no test files.

### Vet

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  go vet ./benchmark/... ./cmd/benchmark/...
```

Result: exit 0; no output.

### Targeted golangci

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  .tmp/tools/golangci-lint run --config .github/golangci.yml \
  ./benchmark/... ./cmd/benchmark/...
```

Result: exit 0; `0 issues.`

Root `make lint` was not rerun after the targeted clean result; the integration owner should rerun the root target.

### Direct dataset smoke

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  go run ./cmd/benchmark dataset_validation -smoke \
  -output=/tmp/opencode/p0-dataset-validation-smoke.json \
  > /tmp/opencode/p0-dataset-validation-smoke-stdout.json
```

Result: exit 0; report `status="valid"`. Observed 72/72 present and non-empty smoke values, 18 values per application-environment, 9 per namespace, and fingerprint `b89a9ab507298ed7e5d7602ac941c3985fc0ef28ef6fcdad72bfa7908c6a645e`.

### Direct benchmark smoke

Initial post-lint command:

```bash
PATH=/tmp/opencode/go-toolchain/go/bin:$PATH \
  go run ./cmd/benchmark benchmark_smoke -work-dir=/tmp/opencode \
  -output=/tmp/opencode/p0-benchmark-smoke.json \
  > /tmp/opencode/p0-benchmark-smoke-stdout.json
```

Result: exit 1; report `status="invalid"`. The SQLite leg was valid, but the PostgreSQL-labelled synthetic leg had 10 events mislabeled as duplicates caused by concurrent out-of-order synthetic publishes. This was not accepted as a passing result.

After the WebSocket ordering fix, the same command was rerun with final output `/tmp/opencode/p0-benchmark-smoke-after.json`.

Result: exit 0; top-level and both synthetic legs `status="valid"`, with `performance_status="not_measured"`. Raw artifacts are preserved under `/tmp/opencode/i18n-benchmark-smoke-3785809471`.

Per synthetic backend leg:

- 200/200 sustained operations completed; 190 namespace reads, 8 metadata reads, 2 writes; zero operation/contract errors.
- 20/20 expected WebSocket events received; zero connection/receive errors, gaps, duplicates, or out-of-order events.
- 10 cold exports; nearest-rank p95 rank 10 (the tenth sorted duration).
- 10 runs each for copy, exact replace, and auto-translation smoke doubles; apply-wall and write-lock p95 rank 10; 10 lock, temporary-storage, and database-size samples per operation.
- Raw NDJSON file digests matched the runners' stream digests.
- Two synthetic one-second load samples and 15 synthetic one-minute idle samples after a simulated 30-minute cooldown. Memory evaluations remained `not_eligible`.

## Dataset and metric checks

Reference arithmetic is implemented and tested as:

- `25 * 4 * 50 * 200 * 20 = 20,000,000` values.
- `50 * 200 * 20 = 200,000` values per application-environment; 100 such scopes.
- `200 * 20 = 4,000` values per namespace fetch; 5,000 namespace fetches.
- `25 * 50 * 200 = 250,000` logical application/namespace/key identities.

Earlier full opt-in evidence, before the final lint-only edits and not rerun in this timebox:

```bash
I18N_DATASET_FULL_VALIDATION=1 \
  /tmp/opencode/go-toolchain/go/bin/go test -count=1 \
  -run '^TestPERF001_ReferenceValidationOptIn$' \
  github.com/sempeters/i18n/benchmark/dataset
```

That run passed with 20,000,000 values, 100 application-environment scopes of 200,000 values, 5,000 namespace scopes of 4,000 values, 250,000 unique logical keys, zero missing/empty/invalid/duplicate/unstable records, and fingerprint `7473463faed86a261f28b30ac9e0595334733096d166f2afc2c0155c63ba7203`.

All runner and memory percentiles delegate to `benchmark/metrics`: rank `ceil(p*N)`, one-based. Every 10-run p95 therefore selects sorted index 9 (the tenth/maximum). Sustained errors and timeouts remain in raw latency sample sets. Reference sustained configuration offers 1,000 requests in each one-second interval for 60 minutes with a 950/40/10 mix and 100 WebSockets. Load memory uses one-second combined application+database `memory.current` samples, strict p95 `<3 GiB` and maximum `<3.5 GiB`; idle uses a 30-minute traffic-free cooldown followed by 15 one-minute samples and mean `<1 GiB`.

Reference server timing requires explicit header-parse evidence and a successful final response-byte connection write. Client-observed and synthetic durations are labeled and cannot satisfy reference kernel-timing checks.

## Remaining integration needs and limitations

1. **Canonical product schema:** namespace and environment JSON are versioned benchmark-owned views, not confirmed product API schemas. A product adapter must confirm or translate property names/canonicalization and supply `Hasher.ProductAPISchemaEvidence`. Reference factory construction rejects benchmark-only schema evidence and synthetic ULID generators.
2. **Real target adapters:** integrate product HTTP/storage implementations for `runner.Target`, request building/decoding, real timestamped ULIDs, authorized WebSockets, cold service+database restart/cache emptying, and `LargeOperationAdapter`.
3. **Kernel timing:** server instrumentation must correlate the exact header-parse instant with the successful `net.Conn.Write` containing the final response byte. The HTTP adapter's client duration is not a substitute.
4. **Real resource evidence:** supply disjoint application/database cgroup v2 paths with actual provenance, idle traffic monitoring, reference-node identity (2 vCPU/4 GiB), real write-lock and temporary-storage instrumentation, and backend-specific compaction/fresh-desired-state database procedures.
5. **Durability and atomicity:** smoke file hashes do not prove product transaction atomicity; smoke events are deliberately non-durable; smoke compaction is only a file rewrite. Product transactional-outbox and rollback/failure-injection suites remain required.
6. **Command wrappers:** the integration agent owns Makefile/scripts. Wire `dataset_validation`, `benchmark_smoke`, and later reference suites to `go run ./cmd/benchmark ...`, then rerun root `make lint` and `make test`.
7. **Test location:** under the latest path restriction, no separate `tests/benchmark/**` files were added. Coverage is in `benchmark/**` package tests plus the direct commands above.
8. **Full reference rerun:** the default 20-million-value `dataset_validation` command was not rerun after the final lint timebox. Use the earlier opt-in evidence above as historical evidence only and rerun the default command during integration certification.
