# ADR 0002: Module dependency boundaries and prohibited cycles

- **Status:** Target boundaries decided; root names and adapter packages reconciled on 2026-12-22. **The legacy `internal/storage` compatibility facade still imports both adapters; new domain services must use driver-free `internal/storage/contract`, and facade removal plus import-graph enforcement remain pending.**
- **Date:** 2026-12-21; root reconciliation 2026-12-22
- **Requirements:** ARC-004, ARC-001

## Context

A single binary can still become an unmaintainable ball of mutation if HTTP handlers, SQL, domain rules, and jobs import one another freely. Go rejects package-import cycles, but it does not reject architectural cycles spread across packages or adapters.

## Decision

Use the following target package responsibilities under `github.com/sempeters/i18n`. Except for the current-root findings below, names are architectural boundaries, not a claim that the packages already exist or currently conform.

| Boundary | May depend on | Must not depend on |
|---|---|---|
| `internal/domain/...` | Go standard library and other domain packages with no reverse edge | HTTP, SQL, drivers, configuration, jobs, realtime, CLI, SPA, benchmark |
| `internal/port/...` | Domain types and standard-library interfaces | Concrete SQL, HTTP, Google, filesystem, or cache implementations |
| `internal/service/...` | Domain and port packages | Concrete drivers, HTTP handlers, Cobra, React assets |
| `internal/storage` | Domain, ports, service transaction contracts | API, realtime hub, jobs, concrete driver packages, benchmark |
| `internal/storage/sqlite` | Storage contracts and `modernc.org/sqlite` | PostgreSQL adapter, API, jobs, realtime |
| `internal/storage/postgres` | Storage contracts and `pgx` | SQLite adapter, API, jobs, realtime |
| `internal/api` | Domain, service and port contracts, generated contract types | SQL strings, concrete storage adapters, provider SDKs |
| `internal/realtime` | Domain event types and authorization/realtime ports | HTTP route registration, concrete SQL adapters |
| `internal/jobs` | Domain, service, storage and provider ports | HTTP handlers, concrete SQL adapters |
| `internal/provider/google` | Provider port and domain placeholder types | API handlers, concrete storage adapters |
| `internal/audit` | Domain audit types and audit storage port | API handlers and realtime feed implementation |
| `internal/config` | Standard library and YAML port | Domain services, SQL adapters, HTTP handlers |
| `cmd/server` (server composition root) | Concrete adapters and ports selected for the server | Business rules, SQL strings, CLI or benchmark packages |
| `cmd/i18nctl` | Public client packages and Cobra | Server `internal/` packages or benchmark packages |
| `cmd/benchmark` and `benchmark/...` | Benchmark packages, public client contracts, and explicitly selected storage ports/adapters | API handlers, CLI, production composition root, or domain services |
| `internal/testutil` | Domain/port contracts and deterministic test fixtures | Concrete production adapters; production packages must never import it |
| `web` (SPA workspace) | Generated TypeScript types and public HTTP/WebSocket contracts | Go server internals, database packages, or benchmark internals |

The target dependency direction is:

```text
cmd/server -> api, jobs, realtime, concrete adapters -> service -> port -> domain
cmd/i18nctl -> public client -> generated public types
cmd/benchmark -> benchmark packages -> explicit benchmark/storage/public ports
web -> generated public types
```

### Explicit prohibitions

- Domain or port packages must not import storage, API, job, realtime, configuration, adapter, or benchmark packages.
- Storage contracts must not import either concrete adapter; adapters must not import each other.
- API handlers must not contain SQL or call a concrete database driver.
- Jobs and realtime must not import API handlers to reuse behavior; shared behavior belongs in a service or port.
- Audit records and realtime events must not depend on each other's concrete implementation. A service may append to both through ports in one transaction.
- The CLI must use only public HTTP/WebSocket APIs. It must not import `internal/` server packages.
- Production server, domain, storage, and CLI packages must not import `benchmark/...` or `internal/testutil`.
- Benchmark packages must not import production API handlers or the CLI to obtain behavior being measured.
- Generated types must not contain hand-edited business logic. Generation output is reproducible from the public schemas.
- No package may import `cmd/server` to break a cycle; dependency injection belongs at the composition root.

## Current-root reconciliation (2026-12-22)

`go list` showed `cmd/server`, `cmd/i18nctl`, `cmd/benchmark`, `internal/storage`, `internal/testutil`, and the `benchmark/...` packages. The SPA manifest is at `web/package.json`, not `web/spa`. These names are reflected above.

The scaffold has since added `internal/storage/contract`, `internal/storage/sqlite`, and `internal/storage/postgres`; direct driver imports are now confined to those adapters. `cmd/server` no longer directly imports either driver. Two integration items remain:

1. **`internal/storage/storage.go` is a compatibility facade that imports both adapters.** New domain services must depend on `internal/storage/contract` and receive an adapter from the composition root. The facade may remain temporarily for the existing harness, but it must not become a new dependency path and its removal is pending.
2. **Import-graph enforcement is not yet evidence.** The adapter split alone does not prove that domain, API, job, CLI, and benchmark packages respect the prohibited edges above.

These findings are integration work, not approval to preserve the facade coupling. `cmd/i18nctl` currently imports only standard-library packages and Cobra; no server-internal import was observed. Current benchmark packages import standard-library and other benchmark packages; `cmd/benchmark` imports `benchmark/commands`.

## Consequences

- Some interfaces will be defined by the consumer rather than beside the implementation.
- Cross-cutting transactions are coordinated by services using storage unit-of-work ports, not by global transaction variables.
- The adapter split is present, but compatibility-facade removal and meaningful architecture enforcement remain prerequisites for dual-backend feature work.
- Architecture tests must inspect the actual import graph; this document alone is not enforcement.

## Verification required later

Add an architecture test that fails on every prohibited edge and on any import cycle, runs with `make test`, and prints the accepted edges on failure. Include a case preventing new domain services from importing the compatibility facade or either adapter directly; only the composition root and explicitly approved harness compatibility paths may select adapters. Review new packages against this table in code review. Dual-database conformance remains separate evidence.
