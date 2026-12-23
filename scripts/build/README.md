# Phase 0 build and release scaffolding

This directory owns the P0-001 build metadata and release helpers. It does not mark any implementation-plan task or requirement complete.

## Pinned defaults and ADR reconciliation

- Go 1.27.5 (`go.mod`), `net/http`, and `database/sql`.
- `modernc.org/sqlite` v1.64.0 (pure Go, including `CGO_ENABLED=0` release builds).
- `github.com/jackc/pgx/v5` v5.13.0 through its `database/sql` driver.
- `github.com/spf13/cobra` v1.10.2 for `cmd/i18nctl`.
- **Selected for named Phase 1 consumers; adoption pending:** `go.yaml.in/yaml/v3` v3.0.6 for P1-001 server/configuration and CLI profile YAML, `golang.org/x/crypto` v0.62.0 for P1-003 Argon2id local-account password hashing, and `filippo.io/age` v1.4.0 for the named credential/backup-encryption consumer in ADR 0013. These exact versions are guidance only, not current `go.mod` requirements: no real imports exist yet, and the Phase 0 module graph is tidy-clean. When a consumer lands, add its real import and run `go mod tidy` to adopt the selected version deliberately; no fake or tools imports are permitted.
- The PostgreSQL reference server and tools are `postgres:16.10-bookworm@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74` (PostgreSQL, `pg_dump`, and `pg_restore` 16.10). The disposable `i18n-phase0-postgres` service was verified on port `15432`. This is the root reference choice, not a claim that backup/restore or clean-node certification is implemented. No root Compose example existed at this reconciliation; future examples must use this exact image/digest and document their host/container port mapping.
- Node 24.24.0 and npm 11.21.3 (`web/package.json`, the lockfile, and CI for Node).
- React/React DOM 19.3.1, Vite 8.4.5, Vite React plugin 6.3.1, TypeScript 7.1.2, Vitest 5.1.2, `@types/node` 24.19.5, `@types/react` 19.3.4, and `@types/react-dom` 19.3.0.
- Build and verification tools are golangci-lint v2.16.0, go-licenses v2.0.1, and actionlint v1.7.12 (`Makefile`); Prettier 3.10.3 (`web/package.json`); and Spectral CLI 6.17.1 with `@stoplight/spectral-rulesets` 1.23.1 for the currently isolated contract check. Spectral is not yet a root CI step.
- The custom source-controlled `scripts/build/web-licenses.mjs` checker runs through `npm --prefix web run licenses` and `make license`. It reads exact versions and license IDs from `web/package-lock.json` and fails closed on missing or unapproved IDs; it is not an externally pinned npm package.
- GitHub Actions versions are exact tags in `.github/workflows/`: checkout v7.0.1, setup-go v7.1.0, setup-node v7.2.0, and upload-artifact v7.0.2.

These are the current root selections, not proposed placeholders for the already-confirmed Go, SQLite, pgx, Cobra, Node, and web pins. ADR 0004 still needs its owner to record YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 as **selected for named Phase 1 consumers; adoption pending**, not as current `go.mod` requirements, and to record the PostgreSQL 16.10 reference and update its status. Dependency selection does not establish implementation or acceptance. ADR 0002 already names the actual entry points `cmd/server` and `cmd/i18nctl` (there is no `cmd/i18n`); SPA configuration remains under `web/`, with future React source under `web/spa`. Prettier, actionlint, Spectral, and the custom lockfile license checker are verification tools, not runtime dependencies.

TypeScript-aware ESLint is intentionally not pinned: the currently available `typescript-eslint` peer range does not accept TypeScript 7.1.2. The web `lint` script is therefore an honest `tsc --noEmit` static check, not a claim of ESLint coverage. The SPA owner must select and record a compatible linter before implementing React source.

## Release matrix and artifacts

`release-matrix.json` is the authoritative machine-readable matrix. Every artifact group has `support: "supported"`; `unlistedTargets` has `support: "unsupported"` and `release: false`.

| Artifact         | Supported targets                                                             |
| ---------------- | ----------------------------------------------------------------------------- |
| Server binary    | `linux/amd64`, `linux/arm64`                                                  |
| Server container | `linux/amd64`, `linux/arm64`                                                  |
| `i18nctl` binary | `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64` |

No best-effort target is currently declared. Every unlisted target is unsupported and is never emitted by the release script.

- `make release-binaries VERSION=0.1.0` builds and checksums all seven supported native binaries. It prints a warning because container artifacts are intentionally absent.
- `make release VERSION=0.1.0` additionally builds both single-platform container archives with Docker Buildx.
- `.github/workflows/release.yml` is manual, uploads artifacts, and contains no tag, registry, package-release, or Git-push step. Publication remains prohibited until the Phase 9 exit gate passes.

The container currently contains the explicit SPA placeholder from `cmd/server/spa/index.html`. The SPA owner must integrate the production `web/dist` assets into the Go embed boundary and update the explicit `COPY` instructions in `scripts/build/Dockerfile`. Readiness intentionally returns 503 until storage, migrations, and the production SPA exist.

## Verification-suite integration contract

The Makefile targets required by plan section 2 dispatch to these executable files:

| Command                                       | Expected executable                  |
| --------------------------------------------- | ------------------------------------ |
| `make conformance SUITE=<name>`               | `scripts/conformance/<name>.sh`      |
| `make e2e SUITE=<name>`                       | `scripts/e2e/<name>.sh`              |
| `make benchmark SUITE=<name>`                 | `scripts/benchmark/<name>.sh`        |
| `make security SUITE=<name>`                  | `scripts/security/<name>.sh`         |
| `make restore-drill BACKEND=sqlite\|postgres` | `scripts/restore-drill/<backend>.sh` |
| `make phase-gate PHASE=<n>`                   | `scripts/phase-gate/<n>.sh`          |
| `make traceability-check`                     | `scripts/traceability-check.sh`      |

The dispatcher supplies:

- `I18N_SUITE_KIND` and `I18N_SUITE_SELECTOR` for suite identity.
- `I18N_SUMMARY_FILE`, an absolute temporary path where the suite **must** write one complete `i18n.verification-result.v1` envelope.

Suite console output is forwarded to stderr. The dispatcher validates the envelope and writes exactly one compact JSON envelope to stdout. A zero process exit is accepted only with `status: "passed"`; a nonzero exit with `status: "passed"` is rejected. Missing selectors are usage errors (exit 2), missing/non-executable suites are not-implemented errors (exit 3), and missing/invalid summaries are errors (exit 4 when the suite itself exited zero). Otherwise the suite exit code is preserved.

The common contract is available in three forms:

- JSON Schema: `scripts/build/summary/schema.json`.
- Importable Go types and validation: `github.com/sempeters/i18n/scripts/build/summary`.
- Shell-friendly emitter/validator: `go run ./scripts/build/summarycmd`.

`requirements` and `backends` are required arrays, not `null`. Non-passed outcomes require an `error` object with `code` and `message`. Suite-specific data belongs in `result` or a backend's `result`. A passed conformance envelope must contain exactly one passed `sqlite` result and one passed `postgres` result; a skipped or missing required backend cannot pass.

For a non-conformance shell suite, the emitter can write the required file directly:

```bash
go run ./scripts/build/summarycmd emit \
  --kind "$I18N_SUITE_KIND" \
  --suite "$I18N_SUITE_SELECTOR" \
  --status passed \
  --requirements CLT-002 \
  > "$I18N_SUMMARY_FILE"
```

Conformance and other multi-backend runners should use the Go `summary.Envelope` and `summary.BackendResult` types so both backend outcomes and raw suite-specific results are represented explicitly. P0-008 may replace the dispatcher implementation, but must preserve this machine-readable contract and the fail-closed behavior.

## License reporting

`make license` checks the Apache-2.0 root license, reports and rejects disallowed Go dependency license classes, and runs `scripts/build/web-licenses.mjs`. The web checker reads exact versions and license IDs from `web/package-lock.json`, writes `web/.license-report.json`, and fails on missing or unapproved IDs instead of guessing how to parse a new expression. MPL-2.0 is currently allowlisted for unmodified transitive Vite/lightningcss packages; P8-010 must review its source and notice obligations before release.

## Current intentional limits

- The server exposes liveness, a fail-closed readiness response, and the embedded placeholder only. It exposes no `/v1` resource routes.
- Both database drivers are linked and checked, but no database connection or migration is claimed.
- The CLI provides Cobra help and version handling only.
- `web/` contains package, lockfile, TypeScript, Vite, Vitest, and Prettier configuration. React source under `web/spa` and the Vite entry point belong to the SPA implementation task, so `npm run build` is not valid until that source exists. `npm test` intentionally fails while no test files exist; `make test-web` does not claim Vitest coverage.
- Conformance, E2E, benchmark, security, restore, phase-gate, and traceability implementations remain with their owning tasks.

Exact local verification commands and results, including unrelated integration blockers, are recorded in `P0-001-verification.md` (the earlier Phase 0 scaffold record). The current dependency and PostgreSQL reconciliation, including exact evidence and the requested ADR-owner edits, is recorded in `P0-stack-reconciliation.md`.
