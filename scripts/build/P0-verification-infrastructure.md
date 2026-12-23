# P0 verification infrastructure increment

**Date:** 2026-12-22  
**Status:** Stable partial increment with external contract blockers. No implementation-plan checkbox or requirement is marked complete.

## Ownership and stabilization boundaries

This increment changed only:

- `Makefile`
- `.github/workflows/ci.yml` and `.github/workflows/release.yml`
- `scripts/build/go-packages.sh`
- `scripts/build/ci_infrastructure_test.go` and `scripts/build/main_test.go`
- `scripts/build/summary/catalog.go`, `catalog_test.go`, and `requirements-catalog.json`
- This report

The following files were read for interface coordination but **not edited**:

- `scripts/build/run-suite.sh`
- `scripts/build/summarycmd/main.go`
- `scripts/build/summary/summary.go`
- `scripts/build/release.sh`
- `scripts/build/Dockerfile`

No other owner's source was edited. Generated SPA output was produced only through the SPA owner's `npm --prefix web run build:embedded` command.

## Interface constraints for stabilization agents

### Summary and dispatcher

- Existing consumers use `summary.New`, `summary.Marshal`, `summary.ValidateJSON`, `summary.WriteFile`, `summary.Envelope`, and `summary.BackendResult`. Their signatures and JSON field names must remain compatible with `cmd/conformance` and `cmd/benchmarkreport`.
- The new catalog API is:
  - `summary.SpecificationRequirements() []string`: a sorted defensive copy of the 78 IDs in `docs/specification.md`.
  - `summary.ValidateRequirementIDs([]string) error`: rejects malformed, duplicate, unknown, and task-shaped IDs.
- `Envelope.Validate` now calls `ValidateRequirementIDs`; the catalog has its own regex and does not depend on the unexported pattern in `summary.go`.
- `summarycmd validate` now **requires** `--expected-kind` and `--expected-suite` in addition to `--file` and optional `--exit-code`. `run-suite.sh` supplies both from the requested invocation. Callers must not use anonymous validation.
- The dispatcher now defaults to `.tmp/verification-evidence`, honors `I18N_EVIDENCE_DIR`, supplies `I18N_ARTIFACT_DIR`, and writes `manifest.json` (`i18n.verification-evidence.v1`) linking `raw-summary.json`, validated/dispatcher summaries, console logs, and artifacts. CI uploads the same root. Native stdout/stderr remain separate from common envelopes.
- `scripts/build/main_test.go` reuses `newDispatcherSuiteRepository(t)` from `dispatcher_evidence_test.go` for isolated missing-suite fixtures. That helper's signature must remain stable or any rename must be coordinated; real suite paths are not required to remain absent.

### Release and Docker

- Make still supplies `VERSION`, `OUTPUT_DIR`, and optional `SKIP_CONTAINERS=1` to `scripts/build/release.sh`. `RELEASE_DIR` remains the default output input.
- The release matrix check reports exactly 2 server binary targets, 5 CLI binary targets, and 2 container targets. `artifacts.txt`, `platforms.txt`, and per-artifact SHA-256 files are the current release-set interface. The stabilization implementation stages and verifies a fresh set; replacing an existing output requires GNU `mv --exchange` support.
- `make release` and `make release-binaries` now run the SPA embedded build before entering the release script. `make build-cli` remains independent of Node and web tooling.
- The SPA owner's reproducible interface is `npm --prefix web run build:embedded`. It typechecks, builds with Vite, validates the entry, and copies `web/dist` to `cmd/server/spa/dist`.
- `cmd/server/spa/assets.go` embeds `all:dist` and imports `github.com/sempeters/i18n/internal/spaassets`. The current Docker stabilization implementation has a Node 24.24.0 build stage, copies `internal`, rebuilds the embedded SPA, and copies the verified dist into the Go build. Node is not in the runtime stage. The exact Docker build remains unexecuted in this increment.

### Environment aliases

- CI uses canonical `I18N_CONFORMANCE_POSTGRES_DSN` and `I18N_CONFORMANCE_REQUIRE_POSTGRES` on isolated host port `15433` (container port `5432`).
- The current harness still receives `I18N_POSTGRES_DSN` and `I18N_REQUIRE_POSTGRES` with **identical** values as temporary ADR 0018 compatibility aliases.
- This workflow configuration does not prove alias-conflict handling. The harness owner must implement differing-value `environment_alias_conflict` rejection and identical/alias-only `deprecated_environment_alias` warnings. No harness file was edited here.
- `I18N_DATASET_*` remains benchmark-only.

## Passing local evidence

All commands ran from the repository root unless otherwise stated. The local PostgreSQL DSN used the supplied credential on loopback port `15432`; the credential is intentionally omitted here.

| Exact command                                                                                                                                                    | Result                                                                                                                                                                                        |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GOFLAGS=-mod=readonly go test -run '^$' ./scripts/build/summary ./scripts/build/summarycmd ./cmd/benchmarkreport ./cmd/conformance`                             | Exit 0; all requested packages compiled.                                                                                                                                                      |
| `GOFLAGS=-mod=readonly go test -race -count=1 ./scripts/build/summary`                                                                                           | Exit 0; catalog and passed-evidence policy tests passed (`1.029s`).                                                                                                                           |
| `GOFLAGS=-mod=readonly go test -race -count=1 ./scripts/build/summarycmd`                                                                                        | Exit 0; dispatcher-owned identity fixtures and missing-identity tests passed (`1.010s`). No edit was made to that test file in this increment.                                                |
| `GOFLAGS=-mod=readonly go test -race -count=1 ./scripts/build`                                                                                                   | Exit 0; infrastructure, dispatcher evidence, and isolated missing-suite tests passed (`2.463s`).                                                                                              |
| `GOFLAGS=-mod=readonly go test ./scripts/build/summary ./scripts/build/summarycmd ./cmd/benchmarkreport ./cmd/conformance ./cmd/server/spa ./internal/spaassets` | Exit 0; all focused packages passed.                                                                                                                                                          |
| `make test-architecture`                                                                                                                                         | Exit 0; `ok github.com/sempeters/i18n/tests/architecture 1.208s`. Log: `.tmp/build/evidence/architecture/test.log`.                                                                           |
| `make test-web`                                                                                                                                                  | Exit 0; Prettier and TypeScript passed, 2 Vitest files/19 tests passed, and the production embedded build transformed 18 modules. Logs: `.tmp/build/evidence/web/vitest.log` and `build.log`. |
| `make build-cli BUILD_DIR=/tmp/opencode/i18n-infrastructure-build VERSION=0.0.0-infrastructure`                                                                  | Exit 0 without npm/web commands; only the pure-Go CLI build ran.                                                                                                                              |
| `make build-server BUILD_DIR=/tmp/opencode/i18n-infrastructure-build VERSION=0.0.0-infrastructure`                                                               | Exit 0; ran `build:embedded`, then compiled the server. This is a compile result, not runtime SPA integration evidence.                                                                       |
| `/tmp/opencode/i18n-infrastructure-build/bin/i18nctl --version`                                                                                                  | Exit 0; printed `i18nctl 0.0.0-infrastructure`.                                                                                                                                               |
| `diff -qr web/dist cmd/server/spa/dist`                                                                                                                          | Exit 0; generated trees are identical.                                                                                                                                                        |
| `make lint`                                                                                                                                                      | Exit 0; actionlint passed, `go vet` passed, golangci-lint reported `0 issues`, and web format/TypeScript checks passed.                                                                       |
| `bash scripts/build/go-packages.sh --go-files \| xargs gofmt -l`                                                                                                 | Exit 0 with no output at the final check; all enumerated first-party Go files were clean.                                                                                                     |
| `shellcheck scripts/build/go-packages.sh && bash -n scripts/build/go-packages.sh`                                                                                | Exit 0 with no findings.                                                                                                                                                                      |

The final `make test-go` used canonical and identical compatibility PostgreSQL variables with `require=1` on port `15432`. It exited 0: all enumerated packages passed with `-race`, and `go run ./scripts/build -check` reported `release matrix: valid (2 server binaries, 2 containers, 5 CLI binaries); unlisted targets: unsupported`. Its log is `.tmp/build/evidence/go/test.log`. This command had the required DSN configured; it is not a phase-gate or requirement-completion claim.

### SPA artifact identity

`sha256sum web/dist/index.html cmd/server/spa/dist/index.html web/dist/assets/* cmd/server/spa/dist/assets/*` produced pairwise-identical hashes:

```text
8e03038bd5fb91abb7993c88f36c7da9ec49bd81b64e95f0f5566bba322d9f1b  index.html
efbf2a6db213bcb6859c10b4f95cded1383068bfecd69c01287962fb06767c36  assets/index-BFv4N7oS.css
e889032aa079b7b7a11f5c3bdd1b39f82338bbc35c280581f52674dc5057a424  assets/index-C9zVzlGb.js
```

These hashes establish generated-copy identity only. They do not prove that `cmd/server` mounts the new handler, that container content is correct, or that full SPA workflows/WCAG acceptance pass.

## Current blockers and non-success evidence

1. **OpenAPI/contract owner:** the first `make test-contract` run completed the Perl contract tests but pinned Spectral exited nonzero with 54 severity-0 findings, including unresolved refs and OAS schema errors. A later run stopped earlier because `docs/contract/tests/run.sh` reported `not ok 11 - OpenAPI structural contract lint`: `garbage after JSON object, at character offset 210348`. The latest target therefore did not reach Spectral. Current TAP evidence is `.tmp/build/evidence/contract/tests.tap`; the earlier Spectral JSON and stderr remain `.tmp/build/evidence/contract/spectral.json` and `spectral.stderr.log` with an earlier timestamp. No API/contract file was edited, and `make test` must not be claimed passing.
2. **Release/Docker verification:** stabilization implementations are now present, including checked target loading, staged release verification, and the Node/internal Docker context. No release or exact Docker build was run for this report, so artifact publication, stale-output replacement, and container content are not claimed as verified here.
3. **Traceability:** a real traceability path now exists and is no longer asserted missing; isolated fixtures prove the dispatcher's honest missing-suite behavior independently. No central final P9-009 requirement/evidence set or passing traceability result is claimed. The Phase 0 gate remains unimplemented, and no phase gate or requirement completion is claimed.
4. **Earlier review items outside this handoff:** exact MPL package/version license exceptions were not completed here and remain open.
5. **GitHub Actions:** both workflows were validated locally with actionlint and static wiring tests only. No GitHub-hosted workflow run is claimed. The workflow PostgreSQL service uses port `15433`; the successful local Go command used the separate verified service on `15432`.

## Evidence retention

`Makefile` now writes test logs beneath `.tmp/build/evidence/` with private directory/file permissions through `install -d -m 0700` and `umask 077`. Contract TAP, clean Spectral JSON, Spectral stderr, Go test output, architecture output, Vitest output, and the embedded web build log are retained separately. CI uploads this directory and `.tmp/verification-evidence/` with `if: always()`; missing evidence is reported with `if-no-files-found: warn` rather than fabricated.
