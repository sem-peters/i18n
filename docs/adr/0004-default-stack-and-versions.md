# ADR 0004: Default stack and exact version pins

- **Status:** **Core pins root-confirmed. YAML (`go.yaml.in/yaml/v3 v3.0.6`) is adopted in `go.mod` as of P1-001. `x/crypto` (`golang.org/x/crypto v0.62.0`) is adopted in `go.mod` as of P1-003. age and the ADR 0018 OIDC/JWT selections remain selected/approved for named consumers but adoption-pending and not currently present in `go.mod`. PostgreSQL 16.10 is the verified local reference image/tools only; backup, restore, Compose, and clean-node certification remain pending.**
- **Date:** 2026-12-21; reconciliations through 2026-12-22
- **Requirements:** ARC-006, ARC-002, CLT-001, CLT-002
- **Tasks/Evidence:** P0-001 and the stack-reconciliation follow-up recorded in `scripts/build/P0-stack-reconciliation.md`; these are task references, not specification requirement IDs or acceptance completion.

## Context

The specification recommends Go `net/http` and `database/sql`, a pure-Go SQLite driver, `pgx`, React with Vite and TypeScript, and Cobra. Exact pins must be reviewable and reproducible without confusing dependency selection with implementation or acceptance.

A stack owner temporarily added YAML, `x/crypto`, and age as direct requirements. `go mod verify`, targeted tests, and coordinator-level `make license` passed, but `go mod tidy -diff` showed that tidy would remove the unused pins. The stack owner subsequently reverted those unused direct requirements to keep the module tidy-clean. The `go.mod` read after that revert did not contain them, so this ADR originally recorded **selection/approval for future real consumers, not current adoption**. P1-001 subsequently adopted the YAML pin: `internal/config` imports `go.yaml.in/yaml/v3 v3.0.6` and `go mod tidy` retains it as a direct requirement. P1-003 subsequently adopted the `x/crypto` pin: `internal/identity` imports `golang.org/x/crypto/argon2` and `go mod tidy` retains it as a direct requirement. The age, OIDC, and JWT pins remain selection-only.

## Decision

“Root-confirmed” below means present in the current root manifest/lockfile. “Selected/approved, adoption pending” means the exact version is approved for the named future consumer but is intentionally not claimed to be in `go.mod`. Phase 1 agents must add real imports and run `go mod tidy` at implementation time, then review the retained graph.

| Component | Exact version | Role / source | Status |
|---|---:|---|---|
| Go toolchain | `go1.27.5` | Server and CLI; [Go downloads](https://go.dev/dl/?mode=json) | **Root-confirmed:** `go.mod` and installed toolchain |
| Go module | `github.com/sempeters/i18n` | Supplied module path | **Root-confirmed:** `go.mod` |
| HTTP / SQL | Go 1.27.5 standard library | `net/http` and `database/sql`; no web framework or ORM | **Standard-library decision** |
| SQLite | `modernc.org/sqlite v1.64.0` | Pure-Go driver; [package/versions](https://pkg.go.dev/modernc.org/sqlite?tab=versions) | **Root-confirmed:** `go.mod` |
| PostgreSQL driver | `github.com/jackc/pgx/v5 v5.13.0` | PostgreSQL and `database/sql` integration; [release](https://github.com/jackc/pgx/releases/tag/v5.13.0) | **Root-confirmed:** `go.mod` |
| PostgreSQL reference server and backup tools | `16.10` | `postgres:16.10-bookworm@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74`; matching `pg_dump`/`pg_restore` | **Verified local reference only:** image digest, tool versions, and disposable port 15432; not backup/restore, dual-architecture, Compose, or clean-node evidence |
| CLI | `github.com/spf13/cobra v1.10.2` | `i18nctl`; [release](https://github.com/spf13/cobra/releases/tag/v1.10.2) | **Root-confirmed:** `go.mod` |
| YAML | `go.yaml.in/yaml/v3 v3.0.6` | Strict server/profile YAML for P1-001; [versions](https://pkg.go.dev/go.yaml.in/yaml/v3?tab=versions) | **Adopted in P1-001:** imported by `internal/config` and present in `go.mod` (ADR-0024 records the related fixture ratification) |
| Password hashing | `golang.org/x/crypto v0.62.0` | Argon2id for P1-003; [versions](https://pkg.go.dev/golang.org/x/crypto?tab=versions) | **Adopted in P1-003:** imported by `internal/identity` and present in `go.mod` |
| Backup/credential encryption | `filippo.io/age v1.4.0` | X25519 age encryption for later backup/credential consumers; [package](https://pkg.go.dev/filippo.io/age) | **Selected/approved for later encryption consumers; adoption pending:** not currently in `go.mod`; add real import and tidy with that consumer |
| OIDC relying party | `github.com/coreos/go-oidc/v3 v3.22.0` | Discovery, issuer, and ID-token verification selected in ADR 0018; [versions](https://pkg.go.dev/github.com/coreos/go-oidc/v3?tab=versions) | **Selected in ADR 0018; adoption pending:** not currently in `go.mod` |
| CLI JWT | `github.com/golang-jwt/jwt/v5 v5.4.0` | RS256 CLI access-token signing/verification selected in ADR 0018; [versions](https://pkg.go.dev/github.com/golang-jwt/jwt/v5?tab=versions) | **Selected in ADR 0018; adoption pending:** not currently in `go.mod` |
| Node.js build runtime | `24.24.0` | SPA build only, never production serving | **Root-confirmed:** manifest, lock, and installed runtime |
| npm | `11.21.3` | Reproducible SPA lockfile generation | **Root-confirmed:** manifest and lock |
| React / React DOM | `19.3.1` | SPA runtime; [React versions](https://react.dev/versions) | **Root-confirmed:** manifest and lock |
| Vite | `8.4.5` | SPA build; [release](https://github.com/vitejs/vite/releases/tag/v8.4.5) | **Root-confirmed:** manifest and lock |
| Vite React plugin | `6.3.1` | React build/Fast Refresh; [npm metadata](https://registry.npmjs.org/@vitejs/plugin-react/latest) | **Root-confirmed:** manifest and lock |
| TypeScript | `7.1.2` | SPA and generated client types; [release](https://github.com/microsoft/TypeScript/releases/tag/v7.1.2) | **Root-confirmed:** manifest and lock |
| Vitest | `5.1.2` | SPA unit tests; [npm metadata](https://registry.npmjs.org/vitest/latest) | **Root-confirmed:** manifest and lock |
| `@types/node` | `24.19.5` | Node types | **Root-confirmed:** SPA manifest |
| `@types/react` | `19.3.4` | React types | **Root-confirmed:** SPA manifest |
| `@types/react-dom` | `19.3.0` | React DOM types | **Root-confirmed:** SPA manifest |
| Prettier | `3.10.3` | SPA formatting | **Root-confirmed:** SPA manifest |
| Spectral CLI | `6.17.1` | OpenAPI lint with the owned ruleset; `@stoplight/spectral-rulesets 1.23.1` resolved by the CLI | **Contract-tool evidence:** isolated `npx`; root CI adoption pending |

The root `Makefile` also selects `golangci-lint v2.16.0`, `go-licenses v2.0.1`, and `actionlint v1.7.12`; these are build-tool pins, not runtime dependencies.

Use exact direct versions, not floating `latest` ranges. `go.sum` and `web/package-lock.json` are authoritative for transitive versions when dependencies are actually adopted. Production uses the embedded static SPA and Go binary; Node.js is not a production dependency.

Do not introduce an ORM, Viper, a second HTTP router, a CSS/component framework, or a production Node server without a replacement ADR. Feature-specific libraries not listed here are not silently approved.

## Consequences

- Go, SQLite, pgx, Cobra, Node/npm, React, Vite, the React plugin, TypeScript, and Vitest are root-confirmed.
- YAML is root-confirmed present as of P1-001 (`go.yaml.in/yaml/v3 v3.0.6`, retained by `go mod tidy`). Argon2id (`x/crypto`) is root-confirmed present as of P1-003 (`golang.org/x/crypto v0.62.0`, retained by `go mod tidy`); age, OIDC, and JWT remain exact selections for named consumers, **not root-confirmed presence**. Earlier direct-pin verification is historical evidence only and does not establish current adoption or implementation for those pending pins.
- PostgreSQL 16.10 replaces the earlier proposed 18.7 reference. The exact image digest and matching 16.10 tools were verified locally, but backup-enabled runtime packaging, restore drills, both release architectures, and Compose clean-node examples remain open.
- Pure-Go SQLite preserves portable `linux/amd64` and `linux/arm64` artifacts without CGO.
- Version selection does not replace vulnerability and license scanning. The coordinator-reported license pass does not close the MPL-2.0 obligations review or P8-010.
- The Vite plugin's peer requirements still need clean install/build and production-artifact inspection.

## Verification required later

- P1-001 added the real YAML import (done: `internal/config` imports `go.yaml.in/yaml/v3 v3.0.6`, retained by `go mod tidy`); P1-003 added the real Argon2id import (done: `internal/identity` imports `golang.org/x/crypto/argon2`, retained by `go mod tidy`); the encryption consumer adds the real age import; OIDC/JWT consumers add their real imports. Each then runs `go mod tidy` and reviews the retained direct/transitive graph.
- Architecture checks compare current manifests and lockfiles with this table and flag unrecorded replacements rather than treating selected versions as adopted.
- Clean reproducible builds, supported-target release builds, SPA production-build inspection, vulnerability scanning, and dependency license/obligations review.
- Backup-enabled PostgreSQL packaging uses matching 16.10 `pg_dump`/`pg_restore`; future Compose examples use the exact image/digest and document host/container ports. Restore and clean-node drills remain separate evidence.
