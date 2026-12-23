# ADR-0049: P3-007 SPA and CLI Bulk Workflows

- Status: accepted
- Date: 2026-01-02
- Task: P3-007 (REQ CLT-003, CLT-004, API-008)
- Depends on: P3-003 (canonical exports), P3-004 (locale-JSON exports), P3-005 (bulk upsert), P2-010 (SPA slice), P2-011 (CLI slice)

## Context

P3-007 delivers the bulk workflow vertical slice to both first-party clients:
the Go CLI (`cmd/i18nctl` over the public `api/client` package) and the React
SPA (`web/spa`). Both clients must support snapshot export with format
selection, canonical stdin/file bulk upsert, automatic pagination where
applicable, and machine-readable results. Every write supplies a ULID
idempotency key and handles replay, payload-mismatch 409, and expiry 410
(API-008).

The server-side endpoints already exist: the P3-001/P3-003 canonical export
routes (environment and namespace, negotiating canonical JSON or canonical
NDJSON through Accept), the P3-004 per-locale nested JSON convenience routes,
and the P3-005 atomic bulk upsert endpoint (`POST .../imports:upsert`) with
full API-008 idempotency.

## Decision

### Public client surface (api/client, stdlib-only per ADR-0002)

New file `api/client/bulk.go` adds:

- `ExportEnvironment`, `ExportNamespace` — canonical snapshot exports with
  `ExportFormat` selection (`canonical-json` / `canonical-ndjson`), negotiated
  through the Accept header. The locale-json format is rejected client-side on
  these routes (it is served only by the dedicated per-locale routes).
- `ExportLocale`, `ExportNamespaceLocale` — P3-004 per-locale nested JSON
  convenience exports (fixed `application/json`, locale from the path segment).
- `BulkUpsert` — POST to `.../imports:upsert` with the exact wire body and one
  of the two versioned canonical content types. Supplies the API-008 ULID
  idempotency key (caller-supplied after strict validation, otherwise freshly
  generated) and classifies the response through the existing
  `ClassifyMutationResponse` four-case rendering model.
- `BuildUpsertJSONDocument` / `UpsertItem` — a convenience encoder for the
  upsert-v1 JSON document shape. The output is valid JSON; callers that need
  strict CJSONv1 wire bytes (the server's `HashCanonicalJSONBody` rejects
  non-canonical input) canonicalize through the production codec, exactly as
  the P3-005 conformance suite does. The client package cannot import
  `internal/canonical` (ADR-0002), so canonicalization happens at the call
  site (conformance tests, CLI users supplying pre-canonicalized files).
- `ExportResult` carries the exact response bytes plus the revision-vector
  headers (`Content-Revision`, `Structure-Revision`, `Export-Structure-Hash`,
  `ETag`) as machine-readable metadata.

### CLI commands (cmd/i18nctl)

New file `cmd/i18nctl/bulk.go` adds:

- `i18nctl export --app A --env E [--ns N] [--locale L] [--format F]
  [--output-file PATH]` — downloads a snapshot. Without `--output-file` the
  exact payload bytes go to stdout; with it the bytes are written to the file
  (0600) and a `cli-export-result` JSON sidecar carrying the revision-vector
  headers goes to stdout.
- `i18nctl import upsert --app A --env E (--file PATH | --stdin) [--format F]
  [--idempotency-key ULID]` — reads one canonical upsert payload (bounded at
  the 64 MiB wire limit) and atomically applies it through `BulkUpsert`.
  Results render through the existing `writeMutationResult` (mutation-result
  envelope on first execution, `cli-mutation-replay` wrapper on replay).

### SPA API client (web/spa/api.ts)

Adds `exportEnvironment`, `exportNamespace`, `exportLocale`,
`exportNamespaceLocale`, and `bulkUpsert` to the `ApiClient` interface. The
`bulkUpsert` method mirrors `putValue`'s credential-refresh recovery (MAJOR-3:
a 401 or stale-CSRF 403 clears the cached token, refetches, and retries the
identical request — same ULID key, same payload — exactly once). Export reads
carry no CSRF token and no idempotency key (they never touch API-008).

### Conformance verification

Two suites registered in `conformance.SuiteManifest`:

- `bulk_workflows` — `cli_snapshot_export`, `cli_canonical_upsert`,
  `cli_pagination`, `cli_machine_readable_results`, `spa_snapshot_export`,
  `spa_canonical_upsert`, `spa_pagination`, `spa_machine_readable_results`.
- `bulk_workflows_idempotency` — `cli_replay`, `cli_payload_mismatch_409`,
  `cli_expiry_410`, `spa_replay`, `spa_payload_mismatch_409`, `spa_expiry_410`.

The CLI cases drive the public Go client against the real HTTP surface over
httptest (the same pattern as `cli_translation_slice`). The SPA cases drive
the production bundle in real headless Chromium through the Playwright driver
(`web/e2e/driver.mjs`).

P3-007 round-1 review corrections (6/6 reviewers, MAJOR fix round 2):

- CRITICAL BUG 1 (fixed): the SPA `request()` helper unconditionally set
  `Content-Type: application/json` after spreading caller headers, clobbering
  the canonical upsert media type on `bulkUpsert` — every call went out as
  `application/json` and the server's API-006 gate answered 415. Fixed to
  only default Content-Type when the caller has not supplied one. Regression
  pinned by a vitest test.
- CRITICAL BUG 2 (fixed): the round-1 driver scenarios used raw
  `page.evaluate` + `fetch` with hand-rolled headers, bypassing the
  production client entirely — the tests proved the server protocol, not the
  SPA client. Round 2 exposes the production `createApiClient()` instance on
  `window.__i18nE2E` (main.tsx) and rewrites all 8 driver scenarios to call
  the production methods (`api.exportEnvironment`, `api.bulkUpsert`,
  `api.listCells`). The client handles CSRF, ULID validation, Content-Type,
  and error classification internally. Comprehensive vitest coverage (13 new
  tests in `web/spa/api.test.ts`) pins the wire-level details: Accept
  negotiation, Content-Type preservation, ULID validation, CSRF-refresh
  retry, replay header handling, and envelope parsing.
- CRITICAL BUG 3 (fixed): round-1 documentation claimed the vitest tests
  pinned the new methods (zero references existed) and the driver scenarios
  exercised the production client (they did not). Both claims are now true.
  Misleading check names renamed: `bulk_mismatch_alert_shown` →
  `bulk_mismatch_409_returned`, `bulk_mismatch_alert_focused` →
  `bulk_mismatch_error_classified`, `bulk_expired_alert_shown` →
  `bulk_expired_410_returned` (the round-1 names implied alert UI that does
  not exist; the checks assert HTTP status and error classification only).

Both suites run on both required backend legs (SQLite and PostgreSQL) through
the existing `cmd/clisuite` adapter. The wrapper scripts
(`scripts/e2e/bulk_workflows.sh`, `scripts/e2e/bulk_workflows_idempotency.sh`)
provision the web dependencies, the embedded SPA bundle, and the Playwright
chromium under the shared `.tmp/spa-e2e.lock` flock (P2-010 round-1 MAJOR-7)
before invoking the adapter. The suite test entry points carry the
`SPADriverAvailable` guard every sibling SPA suite has (round-1 tests
finding: its absence made the suite FAIL without Chromium instead of
SKIPPING).

### Policy registry

`scripts/build/summary/policy.go` gains the `bulk_workflows_idempotency`
entry (the `bulk_workflows` entry already existed), declaring backends
`["cli", "spa"]` with per-client case lists and requirements
`["API-008", "CLT-004"]`.

## Consequences

- Both clients can export snapshots in any published format and apply atomic
  bulk upserts from files or stdin, with full API-008 idempotency handling.
- P3-007 round-2: the SPA e2e scenarios call the production API client
  (exposed on `window.__i18nE2E`), so they prove the client sends correct
  Content-Type/Accept/ULID/CSRF headers and classifies responses correctly —
  not merely that the server protocol works. The vitest suite (13 new tests)
  pins the wire-level details at the unit level.
- The shared `mutationWithCSRFRefresh` helper in `web/spa/api.ts` eliminates
  the ~40-line credential-refresh block previously duplicated between
  `putValue` and `bulkUpsert` (round-1 quality finding).
- `BulkUpsertResult` surfaces the full mutation envelope (operation,
  idempotencyKey, payloadHash, completedAt, expiresAt, originalStatus) rather
  than a bare `replayed` boolean (round-1 ux finding).
- Callers of `BuildUpsertJSONDocument` must canonicalize the output before
  sending when strict CJSONv1 wire bytes are required (the server enforces
  this through `HashCanonicalJSONBody`). The godoc now states this explicitly
  (round-1 quality finding: the round-1 godoc oversold the output as
  "canonical"). This mirrors the P3-005 conformance suite's
  `canonicalMarshalJSON` pattern.
- CLI `import upsert --file` reads through `os.Open` + `io.LimitReader`, not
  `os.ReadFile` (round-1 perf MAJOR: the previous code loaded the entire file
  before the size check). CLI `export` writes the EXACT snapshot bytes to
  stdout with no trailing newline appended (round-1 ux: the previous newline
  append broke ETag verification). CLI `export` validates `--format` before
  `buildClient` on every branch (round-1 coherence: the previous ordering
  masked invalid formats behind profile resolution failures).

## Coordinator decision: accepted follow-ups (R3 review)

The following residual test-coverage gaps were reviewed and accepted as documented follow-ups rather than blocking issues:

1. **M9 — over-256MiB response enforcement not behaviorally tested.** The 256 MiB export bound is pinned by a unit test on the constant (`TestMaxExportResponseBytesAlignsWithSnapshotLimit`). A behavioral test would require a mock server streaming >256 MiB, which is slow and complex. Risk accepted: the server itself bounds exports at 256 MiB (`snapshotTemporaryPerExport` in defaults-v1.json), so a compliant server never exceeds the client bound. The residual risk is a non-compliant server, which is low for a self-hosted single-node tool. Follow-up: add a behavioral test in Phase 8 (Operational Hardening) when chaos/fault-injection infrastructure exists.

2. **SPA UI never calls the bulk methods.** The plan requires client *capability* only (CLT-003/CLT-004), not UI integration. The methods are exposed on the production client and pinned by 13 vitest tests + 8 e2e scenarios through `window.__i18nE2E`. UI integration is a future product decision.
