# ADR 0066: P7-007 CLI application and structure administration client (DOM-003..DOM-006, DOM-011, AUTH-010, CLT-003, API-008)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P7-007 (CLI half; the SPA half remains)
- **Requirements:** DOM-003, DOM-004, DOM-005, DOM-006, DOM-011, AUTH-010, CLT-003, API-008
- **Depends on:** P2-013/P2-014 (application creation + structure endpoints, ADR-0030), P2-011 (public client)

## Context

P7-007 requires both clients (SPA and CLI) to expose instance-administrator-only application creation with an explicit initial aggregate, plus language/order/source, namespace, and environment administration — every mutation idempotent through the shared API-008 ULID primitive. The server endpoints have existed since P2-013/P2-014; the CLI client surface was missing.

## Decisions

### D-01 — `api/client/structure.go`

Public client methods for the full structure surface: `CreateApplication` (closed ApplicationCreate schema: applicationSlug/displayName/sourceLocale/languages required; initialOwnerUserId/namespaces/environments optional, creating no implicit resources), `ListApplications`, `GetApplication`, `UpdateApplication`, `CreateEnvironment`, `GetEnvironment`, `UpdateEnvironment`, `ReorderEnvironments`, `ListLanguages`, `AddLanguage` (locale + custom), `ReorderLanguages`, `SetSourceLocale`, `ListNamespaces`, `GetNamespace`, `CreateNamespace`, `UpdateNamespace`. List/object GETs verify the canonical media type before trusting the envelope (the same fail-closed rule as `ListEnvironments`); mutations classify through the shared `ClassifyMutationResponse` (first success, replay, recorded failure, 409 payload mismatch, 410 expiry).

### D-02 — ADR-0002 boundary preserved

The client imports no `internal/` server packages (enforced by `tests/architecture/import_graph_test.go`); route paths are constructed locally from the published contract. An initial draft referenced `internal/structure` route constants and was corrected before commit.

### D-03 — `cmd/i18nctl/structure.go`

Four command groups registered on the root command: `app` (create/list/get/update), `env` (list/create/get/update/reorder), `lang` (list/add/reorder/source), `ns` (list/create/get/update). Every mutation accepts `--idempotency-key` (generated when omitted); required flags and slug validation fail as usage errors (exit 2) before any network call; output is deterministic JSON with per-command schema versions.

## Consequences

- Agents can drive the complete application/structure lifecycle from the CLI with idempotent mutations, matching the server's authorization model (instance-administrator creation, application.manage mutations).
- The SPA half of P7-007 and the e2e suites (`structure_administration`, `structure_administration_idempotency`, `application_creation_clients`) remain; the CLI client methods are the shared foundation both clients build on.

## Verification

- `go test ./api/client/` — 6 new tests: creation wire shape (closed body, idempotency header), list wire + media-type fail-closed, all 10 mutation paths with closed bodies, object getters, replay/409/410 classification.
- `go test ./cmd/i18nctl/` — 3 new tests: command tree registration, subcommand surface, flag/slug validation as usage errors.
- `go test ./tests/architecture/` — import-graph boundary tests pass.
