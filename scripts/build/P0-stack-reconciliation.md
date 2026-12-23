# P0 stack reconciliation

**Date:** 2026-12-22  
**Scope:** Root module metadata, `scripts/build/README.md`, PostgreSQL reference guidance, and this record. The Phase 0 baseline is intentionally tidy-clean: unused direct dependencies are not retained. No plan checkbox or requirement is marked complete. No ADR, Makefile, internal, benchmark, API, contract, web, or release-implementation source file was edited in this follow-up.

## Current manifest and selected-version guidance

The current direct `require` block contains only the actual scaffold requirements: `github.com/jackc/pgx/v5 v5.13.0`, `github.com/spf13/cobra v1.10.2`, and `modernc.org/sqlite v1.64.0`. The three abandoned, unused direct requirements were removed and `go mod tidy` was run. No fake, blank, or tools imports were added.

The exact versions remain documented as **selected for named Phase 1 consumers; adoption pending**, not as current module requirements:

| Module                | Selected version | Named consumer / current status                                                                                                                  |
| --------------------- | ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| `go.yaml.in/yaml/v3`  | `v3.0.6`         | P1-001 server/configuration and CLI profile YAML; selected for the named Phase 1 consumer, adoption pending.                                     |
| `golang.org/x/crypto` | `v0.62.0`        | P1-003 Argon2id local-account password hashing; selected for the named Phase 1 consumer, adoption pending.                                       |
| `filippo.io/age`      | `v1.4.0`         | The named credential/backup-encryption consumer in ADR 0013; selected, adoption pending. Backup implementation remains a later integration task. |

When a real consumer lands, its owner should add the real import and adopt the selected version deliberately, then run `go mod tidy` and review the graph. Until then, these versions are build guidance only and are not claimed to be implemented.

## Before/after module evidence

**Before the coordinator's tidy-clean decision:** `go.mod` contained direct requirements for age v1.4.0, YAML v3.0.6, and `x/crypto` v0.62.0. Its indirect selections were `golang.org/x/sync v0.25.0`, `golang.org/x/sys v0.51.0`, and `golang.org/x/text v0.45.0`; `go.sum` had 120 lines. `go mod tidy -diff` exited **1** and showed removal of all three unused direct requirements and their unused sums.

The removal command completed with exit **0** and no output:

```bash
go mod edit -droprequire=go.yaml.in/yaml/v3 -droprequire=golang.org/x/crypto -droprequire=filippo.io/age && go mod tidy
```

The first tidy retained the incidental indirect upgrades from the abandoned experiment. To revert only those incidental changes and return to the pre-experiment graph, the following commands also completed with exit **0** and no output:

```bash
go mod edit -require=golang.org/x/sync@v0.24.0 -require=golang.org/x/sys@v0.49.0 -require=golang.org/x/text@v0.41.0
go mod tidy
```

**After:** the abandoned selected versions (age v1.4.0, YAML v3.0.6, and `x/crypto` v0.62.0) are absent from `go.mod` and `go.sum`; the pre-existing YAML v3.0.4 `go.mod` hash remains in `go.sum`. The indirect selections are back at `x/sync v0.24.0`, `x/sys v0.49.0`, and `x/text v0.41.0`; and `go.sum` has 83 lines. The final `go mod tidy -diff` exited **0** with no output, proving the current manifest is tidy-clean against the current imports. `go mod verify` exited **0** with `all modules verified`.

## Exact documentation changes

`scripts/build/README.md` now:

- Describes the existing Go, SQLite, pgx, Cobra, Node, and web pins as current root selections rather than proposed core pins.
- Preserves YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 as **selected for named Phase 1 consumers; adoption pending**, explicitly outside the tidy-clean Phase 0 `go.mod` until real consumers import them.
- Replaces the stale `cmd/i18n` guidance with the actual `cmd/server` and `cmd/i18nctl` entry points; ADR 0002 already uses those names.
- Records the custom `scripts/build/web-licenses.mjs` lockfile checker, invoked by `npm --prefix web run licenses` and `make license`, including its exact-version/license-ID input and fail-closed behavior.
- Records the current build-tool pins: golangci-lint v2.16.0, go-licenses v2.0.1, actionlint v1.7.12, Prettier 3.10.3, Spectral CLI 6.17.1 with `@stoplight/spectral-rulesets` 1.23.1, and the exact GitHub Actions tags. Spectral remains an isolated contract check, not a claimed root CI step.
- Points to this record for current reconciliation evidence; `P0-001-verification.md` remains the earlier scaffold record.

No root Compose example was present when checked, and none was added in this narrow follow-up. Any future root Compose example must use the PostgreSQL reference below and state its host/container port mapping. The existing disposable container is evidence for the image and tools only, not evidence that a Compose clean-node example passes.

## PostgreSQL 16.10 reference and verification

The selected reference is:

```text
postgres:16.10-bookworm@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74
```

This consciously replaces the previously proposed PostgreSQL 18.7 reference in root guidance. The local image inspection returned:

```text
RepoDigests=["postgres@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74"]
```

The disposable service `i18n-phase0-postgres` is running `postgres:16.10-bookworm` with `127.0.0.1:15432->15432/tcp`. The following command completed successfully and reported PostgreSQL, `pg_dump`, and `pg_restore` 16.10, with the server accepting connections on port 15432:

```bash
docker exec i18n-phase0-postgres sh -c 'postgres --version; pg_dump --version; pg_restore --version; pg_isready -h 127.0.0.1 -p 15432'
```

Output:

```text
postgres (PostgreSQL) 16.10 (Debian 16.10-1.pgdg12+1)
pg_dump (PostgreSQL) 16.10 (Debian 16.10-1.pgdg12+1)
pg_restore (PostgreSQL) 16.10 (Debian 16.10-1.pgdg12+1)
127.0.0.1:15432 - accepting connections
```

This verifies the local reference image and matching client tools only. It does not verify both release architectures, backup/restore behavior, a production runtime image, or a Compose clean-node deployment. The backup-enabled runtime still needs matching `pg_dump`/`pg_restore` packaging or an explicit external-tool prerequisite.

## Commands and results

The following commands were run in the repository root unless otherwise stated:

| Exact command                                                                                                                                   | Result                                                                                                                                                                                                                                                 |
| ----------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `go mod tidy -diff` (before removal)                                                                                                            | Exit 1; the diff removed the three unused direct requirements and associated sums.                                                                                                                                                                     |
| `go mod edit -droprequire=go.yaml.in/yaml/v3 -droprequire=golang.org/x/crypto -droprequire=filippo.io/age && go mod tidy`                       | Exit 0; no output.                                                                                                                                                                                                                                     |
| `go mod edit -require=golang.org/x/sync@v0.24.0 -require=golang.org/x/sys@v0.49.0 -require=golang.org/x/text@v0.41.0` followed by `go mod tidy` | Both exited 0; no output. This reverted only the incidental indirect upgrades from the abandoned pins.                                                                                                                                                 |
| `go mod tidy -diff` (final)                                                                                                                     | Exit 0; no output.                                                                                                                                                                                                                                     |
| `go mod verify`                                                                                                                                 | Exit 0; `all modules verified`.                                                                                                                                                                                                                        |
| `go test ./cmd/server ./cmd/i18nctl ./scripts/build/summary ./scripts/build/summarycmd`                                                         | Exit 0. All four packages passed; these targeted tests do not depend on the concurrently edited Makefile.                                                                                                                                              |
| `go run ./scripts/build -check`                                                                                                                 | Exit 0; `release matrix: valid (2 server binaries, 2 containers, 5 CLI binaries); unlisted targets: unsupported`.                                                                                                                                      |
| `make license`                                                                                                                                  | Exit 0. Makefile mtime was unchanged before/after (`2026-12-22 00:12:07.325034656 +0100`). Go license checks completed with the three known non-fatal warnings; the custom web checker approved 94 locked packages and wrote its ignored local report. |
| `docker image inspect postgres:16.10-bookworm --format 'RepoDigests={{json .RepoDigests}}'`                                                     | Exit 0; returned the exact digest quoted above.                                                                                                                                                                                                        |
| `docker exec i18n-phase0-postgres sh -c 'postgres --version; pg_dump --version; pg_restore --version; pg_isready -h 127.0.0.1 -p 15432'`        | Exit 0; versions and readiness are quoted above.                                                                                                                                                                                                       |

The three `make license` warnings were the two existing `golang.org/x/sys/unix` assembly-inspection warnings and the existing unversioned-local-module/HEAD license-URL warning. They did not fail the check. The custom web checker's MPL-2.0 allowlist still requires the P8-010 obligations review.

## Requested ADR-owner changes (not applied here)

1. **`docs/adr/0004-default-stack-and-versions.md`:** record YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 as **selected for named Phase 1 consumers; adoption pending**, not as direct or current `go.mod` requirements. Name the P1-001 YAML/configuration, P1-003 Argon2id, and ADR-0013 credential/backup-encryption consumers. Replace the PostgreSQL server/tool row's proposed `18.7` with `16.10`, the exact `postgres:16.10-bookworm` digest above, and the verified disposable port 15432 evidence. Update the status and consequences while keeping implementation and acceptance explicitly pending.
2. **`docs/adr/0013-backup-and-encryption.md`:** change the age reference from “proposed in ADR 0004” or “selected direct requirement” to **selected for the named consumer; adoption pending**, and replace the PostgreSQL 18.7 server/client reference with the verified 16.10 image/digest and matching 16.10 `pg_dump`/`pg_restore` evidence. Retain the packaging and restore-drill integration items.
3. **`docs/adr/README.md`:** reconcile the ADR 0004 status/index and review-checklist wording with that same adoption-pending status after the ADR owner accepts the edits. Do not mark implementation-plan checkboxes complete.
4. **Other documentation owners:** reconcile `docs/contract/P0-002-P0-003-verification.md`'s proposed-pin/PostgreSQL-18.7 statements with the selected-version and 16.10 status. `scripts/build/P0-001-verification.md` is historical; label it superseded by this record where necessary and correct its stale `cmd/i18n` reference. ADR 0002 needs no entry-point rename because it already records `cmd/server` and `cmd/i18nctl`.

## Remaining integration needs

- The named consumers must add real imports and deliberately adopt the selected versions; until then, the Phase 0 module graph remains tidy-clean without those modules.
- `scripts/build/Dockerfile` was not changed under the follow-up timebox. It currently copies `cmd` but not `internal` (or future Go contract packages), so the Dockerfile owner must update the build context when Phase 1 imports those packages. Production SPA embedding and PostgreSQL backup-tool packaging also remain open.
- Add and test backend-appropriate root Compose examples when their owner schedules that work, using the exact PostgreSQL 16.10 image/digest and documenting ports. The disposable port-15432 service is not a substitute for clean-node or dual-architecture certification.
- The ADR/documentation owners must apply the exact reconciliation items above; no ADR file was modified by this agent.
