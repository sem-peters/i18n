# P0-002 / P0-003 Documentation and Contract Verification

- **Recorded:** 2026-12-22
- **Scope:** Only `docs/adr/**`, `api/**`, and `docs/contract/**` artifacts owned by the documentation/contract workstream.
- **Status:** Contract and executable-model evidence only. **No governing plan checkbox was changed, no production implementation is claimed, and no requirement is marked complete.** Exact-replace apply remains unimplemented until Phase 4.

> **2026-12-22 remediation addendum:** This is a historical baseline, not current acceptance evidence. Its ETag/reorder assertions are now marked incoherent and its sequential Perl evaluations are not concurrent/database/outbox proof. Use `P0-contract-remediation-verification.md` and `fixtures/BLOCKED.md` for the current increment and ADR holds.

## Artifacts published

- Sixteen ADRs plus an index in `docs/adr/`, covering topology, module boundaries, configuration, versions, database ports, grammars, language mappings, canonical formats, OpenAPI/errors, API-008, operational defaults, backups, audit tamper evidence, benchmarks, and exact replace/receipts.
- `api/openapi/v1/openapi.json`: OpenAPI 3.1 contract-only skeleton with **51 operations, 51 unique operationIds, and 51 tagged operations** across 11 described tags. It includes `info.contact`, revision/ETag headers, structured errors, mutation idempotency headers, and exact-receipt contracts.
- `api/openapi/v1/spectral.yaml`: owned OAS ruleset extending `spectral:oas` plus contract-only and lowerCamelCase operationId rules. No rule was disabled to obtain a passing result.
- Seventeen JSON Schema 2020-12 documents in `docs/contract/schemas/` and **37 fixture files** covering canonical JSON/NDJSON, errors, revisions/ETags, exact replace, and API-008.
- Machine-readable defaults, error registry, language catalog/mappings, and benchmark profile.
- A core-Perl executable validator and wrapper in `docs/contract/tests/`.

## Root reconciliation

The following root pins were read and match ADR 0004:

- Go `1.27.5`, module `github.com/sempeters/i18n`, `modernc.org/sqlite v1.64.0`, `pgx/v5 v5.13.0`, and Cobra `v1.10.2`.
- Node `24.24.0`, npm `11.21.3`, React/React DOM `19.3.1`, Vite `8.4.5`, `@vitejs/plugin-react 6.3.1`, TypeScript `7.1.2`, and Vitest `5.1.2`.
- SPA manifest and lockfile agree for the direct React/Vite/TypeScript/Vitest pins.

Still **proposed**, not root-confirmed: `go.yaml.in/yaml/v3 v3.0.6`, `golang.org/x/crypto v0.62.0`, `filippo.io/age v1.4.0`, and PostgreSQL/pg_dump/pg_restore `18.7`.

ADR 0002 now uses the actual `cmd/server`, `cmd/i18nctl`, `cmd/benchmark`, and `web` names. Root import inspection also found open coupling: `internal/storage` imports both database drivers, and `cmd/server` directly imports both drivers and `database/sql`. The ADR records the required adapter split; it does not claim the current scaffold satisfies the target graph.

## Executable evidence

### 1. Standalone contract and model suite

Command:

```bash
docs/contract/tests/run.sh
```

Result:

- Exit code **0**.
- **10/10 top-level subtests passed**.
- **2,279 leaf assertions passed**; TAP plan totals were summed from the final output.
- No `not ok`, failed-test, or fatal-error entries.

Coverage includes canonical bytes and negative inputs, local/external schema references, missing versus empty, all-null key presence, exact desired-state diffs and after-state, apply/rollback/retry counters, structured errors, strong/weak ETags and conditional requests, API-008 scope isolation, single-flight/replay, secret redaction, own-commit ordering, crash recovery, default/configured/equal/invalid retention, exact clock boundaries, and no-reexecution/no-provider-call counters.

The validator uses only Perl and core modules. Its JSON Schema support is an explicit subset, and its decision models are not production implementations.

### 2. Full OAS lint

Command:

```bash
cd api/openapi/v1
npx --cache /tmp/opencode/npm-cache --yes @stoplight/spectral-cli@6.17.1 lint --format json --ruleset spectral.yaml openapi.json
```

Result:

- Exit code **0**.
- JSON result: **`[]`**.
- **0 errors and 0 warnings**.

Earlier findings were corrected rather than suppressed: operation tags and info contact were added, `If-None-Match` spelling was fixed, exact preview/apply now use the direct desired-state schema, NDJSON header/record schemas are published, and copy/exact apply require `X-I18N-Receipt`.

### 3. Root web tests

Command:

```bash
make test-web
```

Result: exit code **0**. Prettier checking and TypeScript `--noEmit` completed successfully.

### 4. Root full test (latest concurrent state)

Command:

```bash
make test
```

Latest result: exit code **0**. `go test -race` passed for the listed packages, `go run ./scripts/build -check` reported a valid release matrix, and Prettier plus TypeScript `--noEmit` passed. An earlier attempt had failed on `undefined: time` at `benchmark/commands/benchmark_smoke.go:199–200`; the benchmark owner resolved that external issue before this latest run.

The root output did **not** invoke the owned contract validator or Spectral, so those checks were also run separately as documented above. This root test result is not a phase gate, dual-database acceptance result, or claim of requirement completion.

## Remaining integration needs

| Owner | Required integration work |
|---|---|
| Root build/CI | Invoke `docs/contract/tests/run.sh` and pinned Spectral in fast tests/CI; add generated-client and full service contract tests. |
| Root stack | Adopt or consciously replace the proposed YAML, `x/crypto`, age, and PostgreSQL tool pins, then update ADR 0004 and lockfiles. |
| Server/storage | Split `internal/storage` into driver-free contracts plus SQLite/PostgreSQL adapters and limit `cmd/server` to configuration/wiring, as recorded in ADR 0002. Add import-graph enforcement. |
| API/codec implementers | Use a reviewed RFC 8785 implementation plus CJSONv1 restrictions; implement durable scoped idempotency and transaction ordering rather than only in-memory middleware. |
| Schema/CI | Add a complete JSON Schema 2020-12 validator if desired; the standalone Perl validator intentionally implements only the used subset. |
| Phase 4 | Implement exact-replace apply and prove atomicity/outbox behavior on both databases; current apply cases are contract models only. |
| Acceptance owners | Supply dual-database conformance, security, backup/restore, audit tamper, retention, performance, and recovery evidence. None is claimed here. |

See `docs/adr/README.md`, `docs/contract/README.md`, and `api/README.md` for artifact navigation and reproduction commands.
