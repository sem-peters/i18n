# P0-001 verification record

**Date:** 2026-12-22  
**Scope:** Root build/release scaffolding and the owned `cmd/server`, `cmd/i18nctl`, `web` configuration, and `scripts/build` files. No plan checkbox is marked complete.

## Environment

The sandbox initially had no Go or Node toolchain. Pinned local toolchains and the missing native build dependency were installed so verification could run rather than being skipped.

| Command | Result |
| --- | --- |
| `go version` | `go version go1.27.5 linux/arm64` |
| `node --version && npm --version` | `v24.24.0`, `11.21.3` |
| `go env CGO_ENABLED CC` | `1`, `gcc` |
| `gcc --version` | Debian GCC 14.2.0; race detection is supported and was run |
| `docker version --format '{{.Server.Version}}'` | `29.10.2` |
| `shellcheck --version` | 0.10.0 |
| `test ! -d .git && test -s go.sum && test -s web/package-lock.json && test -s LICENSE` | Passed; no repository or remote was initialized |

Go 1.27.5 and Node 24.24.0 were installed under `/tmp/opencode/i18n-toolchains` with published SHA-256 verification. GCC/libc development files and ShellCheck were installed through apt.

## Passing verification

| Exact command | Result |
| --- | --- |
| `go mod tidy` | Passed; `go.mod` and `go.sum` are present and current for the imports present at the final run. |
| `go fmt ./cmd/server ./cmd/i18nctl ./scripts/build/...` | Passed. The Make target is scoped to owned Go packages. |
| `go vet ./cmd/server ./cmd/i18nctl ./scripts/build/...` | Passed. |
| `.tmp/tools/golangci-lint run --config .github/golangci.yml ./cmd/server ./cmd/i18nctl ./scripts/build/...` | Passed: `0 issues`. |
| `.tmp/tools/actionlint -no-color .github/workflows/*.yml` | Passed. |
| `shellcheck scripts/build/go-packages.sh scripts/build/run-suite.sh scripts/build/release.sh` | Passed with no findings. |
| `npm --prefix web ci --no-audit --no-fund` | Passed from the committed lockfile (47 packages in the final clean install). |
| `npm --prefix web run format:check` | Passed. |
| `npm --prefix web run lint` | Passed; this executes `tsc --noEmit`, not ESLint. |
| `npm --prefix web run typecheck` | Passed with Node 24.24.0 and TypeScript 7.1.2. |
| `make test` | Passed. All first-party Go packages passed with `-race`; release-matrix/CI/dispatcher checks passed; web formatting and TypeScript checks passed. |
| `make license` | Passed. Go license CSV was written to `.tmp/build/go-licenses.csv`; 94 locked web packages were approved with zero unapproved entries in `web/.license-report.json`. |
| `make build VERSION=0.0.0-test BUILD_DIR=/tmp/opencode/i18n-make-build` | Passed. The CLI printed `i18nctl 0.0.0-test`; the server startup JSON contained `"version":"0.0.0-test"`. |
| `make release VERSION=0.0.0-p0.001` | Passed after the fixes below. Built seven native binaries and two container archives; no artifact was published. |

`make license` emitted three non-fatal warnings: two noting that `golang.org/x/sys/unix` assembly cannot be inspected for further dependencies, and one noting that the unversioned local module defaults to `HEAD` for its license URL. The license checks themselves exited zero. Actual web license IDs in the final report are Apache-2.0, BSD-3-Clause, ISC, MIT, and MPL-2.0; MPL-2.0 still requires the P8-010 obligations review.

### Release artifact evidence

From `.tmp/release/0.0.0-p0.001`:

| Exact command | Result |
| --- | --- |
| `sha256sum -c *.sha256` | All nine artifacts reported `OK`. |
| `wc -l artifacts.txt` | `9 artifacts.txt`: two server binaries, five CLI binaries, and two server container archives. |
| `./i18nctl_0.0.0-p0.001_linux_arm64 --version` | `i18nctl 0.0.0-p0.001` |
| `go version -m ./i18n-server_0.0.0-p0.001_linux_amd64` | Go 1.27.5, `GOOS=linux`, `GOARCH=amd64`, `CGO_ENABLED=0`, `-trimpath=true`. |
| `go version -m ./i18nctl_0.0.0-p0.001_windows_amd64.exe` | Go 1.27.5, `GOOS=windows`, `GOARCH=amd64`, `CGO_ENABLED=0`, `-trimpath=true`. |

Both container archives were inspected through `tar -xOf <archive> manifest.json` and their referenced config JSON. The amd64 archive reports `os=linux`, `architecture=amd64`; the arm64 archive reports `os=linux`, `architecture=arm64`. Both report user `65532:65532`, entrypoint `["/i18n-server"]`, `I18N_HTTP_ADDR=0.0.0.0:8080`, and label version `0.0.0-p0.001`.

The host release server was started on an ephemeral loopback port under `timeout --signal=TERM 2s`; its structured startup log contained `"version":"0.0.0-p0.001"`.

### Honest dispatcher evidence

`make test` includes table-driven checks for every required suite entry point. Missing conformance, E2E, benchmark, security, restore-drill, phase-gate, and traceability implementations all return exit 3 with a valid `i18n.verification-result.v1` JSON envelope and `status: "not_implemented"`. Missing selectors and invalid backends return exit 2 with `status: "invalid_invocation"`. A direct check:

```bash
bash scripts/build/run-suite.sh conformance not_implemented
```

returned exit 3, identified `scripts/conformance/not_implemented.sh` on stderr, and emitted a valid JSON envelope on stdout. Passed conformance envelopes are rejected unless exactly one SQLite and one PostgreSQL backend both passed.

## Intentional non-success and remaining external blockers

- `npm --prefix web test` exits 1 with `No test files found` because SPA source/tests do not yet exist. `make test-web` does not claim Vitest coverage.
- `npm --prefix web run build` exits 1 with `[UNRESOLVED_ENTRY] Cannot resolve entry module index.html`. This is intentional until the SPA owner adds the entry point and source under `web/spa`.
- The final full `make lint` attempt exited 2 with **27 findings in other-owned files**: errcheck 9, gofmt 2, govet 1, ineffassign 1, staticcheck 13, and unused 1. Findings are under `benchmark/**`, `internal/storage/backend.go`, `internal/testutil/retry.go`, and `tests/harness/**`; none are under the P0-001 owned paths. Actionlint, web checks, full `go vet`, and owned golangci checks pass. These findings were not suppressed or excluded.
- An earlier repository-wide `go test ./...` timed out in `benchmark/runner.TestSustainedSmokePublishesRawSamplesWithoutClaim`. The benchmark owner subsequently changed that code; the final exact `make test` passes, including that package with race detection.

Earlier scaffold defects were fixed and rerun rather than recorded as passing: the Go build-ID flag was moved into linker flags, version injection was corrected to the `main.version` linker symbol, actionlint's `-no-color` flag was corrected, and golangci was given relative package paths. An invalidated container run caused by editing the release script while that same process was reading it was discarded; the final stable full release passes.

## Integration needs for other owners

1. **ADR reconciliation:** ADR 0004 remains marked proposed. Its core Go, Node, npm, React, Vite, plugin, TypeScript, and Vitest pins now match the root files. Its owner must accept/update the actual pins and record Prettier, actionlint, and the custom lockfile license checker. YAML `go.yaml.in/yaml/v3` v3.0.6, `golang.org/x/crypto` v0.62.0, and `filippo.io/age` v1.4.0 are not added until imported; the root module owner must tidy when those imports land. ADR 0002 must reconcile `cmd/i18n` with the assigned `cmd/server` path. SPA configuration follows ADR 0002's `web/spa` boundary.
2. **SPA integration:** Add the React entry point/source and real Vitest tests under `web/spa`, select and record a TypeScript-7-compatible linter, replace the explicit embedded placeholder, and update `scripts/build/Dockerfile`'s explicit `COPY` instructions for production assets and future internal packages. Readiness intentionally remains 503 until then.
3. **Verification suites:** Suite owners must provide the executable paths documented in `scripts/build/README.md` and write the common envelope to `I18N_SUMMARY_FILE`. P0-008 must preserve the fail-closed dispatcher and machine-readable contract when completing the entry points.
4. **Lint integration:** Owners of the 27 remaining findings listed above must resolve them or propose a reviewed rule change. No P0-001 exclusion was added.
5. **Ownership note:** An early broad `go fmt ./...` invocation reformatted six concurrently added files before the Make target was narrowed: `benchmark/dataset/distribution.go`, `benchmark/dataset/shape.go`, `benchmark/metrics/metrics_test.go`, `benchmark/runner/cold_export.go`, `benchmark/runner/sustained.go`, and `benchmark/runner/types.go`. These were formatting-only touches. They were not reverted because this workspace has no Git baseline and reverting could overwrite concurrent work; the benchmark owner should review them. No other out-of-scope files were intentionally edited.

Generated artifacts and reports under `.tmp/`, `web/node_modules/`, and `web/.license-report.json` are ignored local evidence, not release publications. No tag, remote, registry push, or GitHub release was created.
