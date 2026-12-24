# ADR 0058: P4-009 CLI diff/copy/replace commands (i18nctl review family, receipt-bound preview consumption, cli_diff_copy suites)

- **Status:** Decided (P4-009 implementing agent, 2026-12-24)
- **Date:** 2026-12-24
- **Task:** P4-009 (REQ CLT-003, CLT-004, DFF-004, API-008)
- **Requirements:** CLT-003, CLT-004, DFF-004, API-008
- **Depends on:** P4-003 (preview receipts + idempotency, ADR-0053), P4-006 (atomic copy, ADR-0055), P4-007 (canonical exact replace, ADR-0056), P4-008 (SPA review, ADR-0057), P2-011 (CLI foundation, ADR-0039) — all complete at HEAD 726592f. Contract authority: `api/openapi/v1/openapi.json`, `docs/contract/error-codes-v1.json`, `docs/contract/schemas/copy-apply-v1.schema.json`, `docs/contract/schemas/desired-state-v1.schema.json`, ADR-0016 (receipts), ADR-0011 (idempotency/retention), ADR-0002 (public-client boundary).

## Context

P4-009 delivers the CLI half of the Phase 4 exit gate ("reviewed copy and exact replace are atomic, receipt-bound, idempotent, and usable through SPA and CLI on both databases"): `i18nctl` gains the diff/copy/replace review commands on top of the P2-011 foundation, consuming the same receipt-bound preview family the P4-008 SPA consumes — `POST diffs:preview`, the receipt-bound review GETs (`GET diffs:preview/values|keys|export`), `POST copy-previous:preview|apply`, `POST exact-replace:preview|apply` — plus the P3-001 conditional snapshot refresh after apply. The public client package (`api/client`) gains the matching methods; `cmd/i18nctl` drives them with stable JSON/NDJSON output, deterministic exit codes, ULID idempotency keys with replay/409/410 handling, and a receipt passing mechanism that can never bypass review. Two e2e suites (`cli_diff_copy`, `cli_diff_copy_idempotency`) run the public client against the real production HTTP surface with real API-key credentials on both backend legs, mirroring the P2-011 suite structure exactly.

## Decisions

### Command surface and naming (D-01)

Seven commands in three families, following the existing root.go/translate.go/bulk.go naming style (noun parents, verb subcommands):

- `i18nctl diff preview` — issue a receipt-bound directional diff session (first page + receipt).
- `i18nctl diff review` — inspect a diff session through the receipt-bound GET review routes (value details by default, `--keys` for key summaries, `--export` for the full export document, `--all` for automatic cursor pagination, NDJSON supported).
- `i18nctl copy-previous preview` — issue a copy session; also serves cursor continuations (`--cursor` + `--receipt`) and `--all` walks.
- `i18nctl copy-previous apply` — apply a reviewed copy session.
- `i18nctl exact-replace preview` — issue an exact-replace session over a complete desired-state payload (`--file`/`--stdin`, `--format canonical-json|canonical-ndjson`); also serves continuations and `--all` walks.
- `i18nctl exact-replace apply` — apply a reviewed exact-replace session over the EXACT same payload bytes.

There is deliberately NO `diff apply`: the wire contract has no diff-apply operation (a directional diff is review-only; the applies are `copy-previous:apply` and `exact-replace:apply`). The brief's "e.g. diff apply" listing was illustrative; the mounted operationIds are authoritative (openapi.json).

### Pagination model per flow family (D-02)

The three flows paginate differently on the wire, and the CLI mirrors each exactly:

- **Diff family**: the receipt-bound GET review routes paginate with the receipt UNCHANGED (the receipt checks are read-only `Check` calls). `diff review` uses them; `diff preview` issues the first page only and rejects `--cursor` (usage error directing to `diff review`).
- **Copy and exact-replace families**: their ONLY pagination path is POST preview continuations — re-POST the preview with the cursor, the session receipt, and a FRESH ULID key (the query differs, so reusing the issuance key would be a payload-mismatch 409); each continuation RE-ISSUES the receipt and the client adopts it (the cursor binds the receipt identity + expiry). The preview commands therefore accept `--cursor`/`--receipt`, and `--all` walks every continuation automatically, generating a fresh key per page and printing a collected document (`kind: cli-preview-collection`) that carries the FINAL re-issued receipt for the apply.

### Review-basis declaration (D-03)

Every preview body declares the expected revisions (registered-required). The CLI resolves them two ways: explicit `--source-content-revision`/`--target-content-revision`/`--structure-revision` flags (all three or none — a partial set is a usage error), or — when absent — a FRESH `GET /v1/applications/{app}/environments` read (`client.ListEnvironments`), mirroring the SPA's `freshEnvironments` rule (ADR-0057 D-14): a fresh review after an apply declares the current basis, never a cached one, so a stale declaration surfaces as the server's recorded 409 revision_conflict rather than a silently wrong review. For copy previews the source is server-resolved (the DFF-003 immediate predecessor); the CLI resolves it client-side by position-1 for the basis declaration only — a target without a predecessor mirrors the server's registered 400 validation_failed answer (exit 8) and a missing target mirrors its 404 (exit 5), both as local classifications that agree with the wire behavior.

### Receipt passing and never-bypass-review (D-04)

Every apply REQUIRES `--receipt`, validated client-side against the ADR-0016 grammar (`^r1_[A-Za-z0-9_-]{43}$`) BEFORE any network call: an apply without a receipt or with a malformed one is a usage error (exit 2) that never reaches the server. The client package enforces the same rule (`ApplyOptions.Receipt` required, `ValidReceiptToken`). The copy apply additionally requires the four body fields from the preview output (`--source-content-revision`, `--target-content-revision`, `--structure-revision`, `--change-set-hash`); the exact-replace apply requires the EXACT same payload bytes the preview was issued over (`--file`/`--stdin` — the receipt binds their SHA-256). The receipt travels in the `X-I18N-Receipt` header, never in the URL or body wrapper.

### Copy-apply body encoding (D-05)

The copy-apply-v1 body must be exact CJSONv1 (the server validates canonical form via `HashCanonicalJSONBody`/`ValidateCanonicalBytes` before the idempotency lookup). ADR-0002 prohibits the public client from importing `internal/canonical`, and Go's `encoding/json` output is NOT CJSONv1 (HTML escaping, key order), so `api/client` hand-rolls the encoder for this closed shape: every value is pattern-validated first (decimal revisions `^(0|[1-9][0-9]*)$` ≤ 20 bytes, `^sha256:[0-9a-f]{64}$` digest, the fixed `copy-apply` kind), which makes JSON string escaping impossible, and the keys are emitted in UTF-16 code-unit order (`changeSetHash < kind < schemaVersion < sourceContentRevision < structureRevision < targetContentRevision`). The exact bytes are golden-pinned in `api/client/review_test.go` (`TestMarshalCopyApplyCanonical`) and asserted byte-exact over the wire in the CLI tests. The exact-replace desired-state payload, by contrast, is caller-supplied pre-canonicalized bytes forwarded verbatim (the same rule P3-007 bulk upsert applies — the CLI cannot canonicalize arbitrary JSON under ADR-0002).

### Output shapes and replay rendering (D-06)

Stable machine-readable output per CLT-004, golden-tested in `cmd/i18nctl/review_test.go`:

- First-execution previews print the preview document re-encoded from closed struct types (deterministic field order): `diff-preview` / `copy-preview` / `exact-replace-preview` with receipt, issuedAt/expiresAt, validitySeconds, bound revisions, changeSetHash (+ desiredPayloadHash for exact-replace), summary, details, nextCursor.
- Replayed previews print the CLI-local wrapper `{"schemaVersion":1,"kind":"cli-preview-replay","replayed":true,"replay":<idempotent-replay envelope>}` — a replay never carries the receipt token (receiptRedacted), so the agent must issue a fresh preview with a fresh key to recover the session; the wrapper makes that distinct from a first execution without parsing headers.
- Review pages print the page documents verbatim; `--all` walks print `kind: cli-diff-review` (diff family) or `kind: cli-preview-collection` (copy/exact-replace, carrying the final receipt); NDJSON output (`diff review --output ndjson`) frames one `DiffDetail` per line plus exactly one cursor-trailer line (`kind: diff-detail-cursor`) via `client.WriteDetailNDJSON` — the same framing contract pattern as `WriteCellNDJSON`, defined in the public client so the conformance suite proves it against the real server.
- Applies print exactly like every other mutation (the mutation-result envelope or the existing `cli-mutation-replay` wrapper). With `--refresh-snapshot` the single output document is `kind: cli-apply-with-refresh` wrapping the apply result and the `snapshotRefresh` outcome.

### Exit codes and error guidance (D-07)

The deterministic exit-code mapping is the existing output.go/`client.Error.ExitCode()` machinery, unchanged: 409 → exit 6, 410 → exit 7, 400 → exit 8, 401 → 3, 403 → 4, 404 → 5, usage errors → 2. Apply failures are augmented with recovery guidance via `Error.WithMessage` (preserving status, code, and the replayed marker): 409 receipt_stale/receipt_expired/receipt_hash_mismatch/revision_conflict → "request a fresh preview"; 409 idempotency_payload_mismatch → retry the original request or generate a fresh ULID; 410 idempotency_key_expired → generate a fresh ULID (the receipt may still be valid). Local classifications that mirror server answers (no-predecessor 400, missing environment 404) carry the server's status/code so the exit code agrees with the wire behavior.

### Post-apply snapshot refresh (D-08)

The apply commands accept `--refresh-snapshot FILE [--if-none-match ETAG]`: after a successful apply the CLI performs the P3-001 conditional GET on the environment export — `If-None-Match` with the held ETag when provided, an unconditional GET otherwise (mirroring the SPA's corrected D-34 rule). A 304 reports `status: unchanged` and leaves the file untouched; a 200 atomically replaces the file (temp file + rename, 0600) and reports `status: updated` with the new contentRevision/structureRevision/ETag/bytes. This is the CLT-003 on-demand `sync` primitive for the review flows; a full persistent local-snapshot store with a standalone `sync` command remains outside this task's scope (the plan's environment_replace_convergence suite owns the broader sync story).

### Suite structure (D-09)

Two e2e suites mirroring P2-011 exactly: wrapper scripts `scripts/e2e/cli_diff_copy.sh` + `cli_diff_copy_idempotency.sh` (self-contained bash building `cmd/clisuite`, same pattern as `cli_translation_slice.sh`), suite files `conformance/cli_diff_copy_suite.go` + `cli_diff_copy_idempotency_suite.go` (+ `_suite_test.go` runners), SuiteManifest entries, and policy.go registrations with the exact case names. The suites drive the PUBLIC CLIENT package (not the cobra layer — the cobra layer is proven by the cmd/i18nctl golden tests with mock servers), against the real production HTTP surface over real HTTP (httptest) with real API-key credentials, on both backend legs. Cases — cli_diff_copy: `diff_preview_and_paginated_review`, `copy_preview_apply_snapshot_refresh`, `exact_replace_preview_apply`, `stale_409_fresh_preview_recovery`; cli_diff_copy_idempotency: `apply_replay_original_result`, `payload_mismatch_409`, `expired_key_410`, `receipt_expiry_409`, `concurrent_same_key_single_flight`, `apply_without_receipt_refused`.

### Fixture wiring (D-10)

`conformance/p4_009_fixture.go` builds on `newP2_009Fixture` (API-key credentials) and adds the P4-003..P4-007 wiring over the same leg database: the receipts service, the outbox appender, a second translations.Service with the in-transaction authorization factory (`Config.EngineOn`), and the structure service (the environments read the CLI declares its basis from), mounted behind the reqscope Authenticator exactly like the P2-011 CLI suites. CRITICAL difference from the P4-006/P4-008 fixtures: those never authenticate an API-key subject against the apply flows and could use a fixed stand-in HMAC key in the EngineOn factory; this fixture's suites DO authenticate API-key subjects against the applies (the whole point of a CLI suite), so the EngineOn factory's API-key store is built with the SAME durable HMAC key loaded from the secrets store — the exact production composition-root shape (cmd/server/api.go). Summary counts in the case expectations are KEY-level (CreatedKeys etc.), not value-cell counts — the same D-21 rule the P4-008 SPA suite recorded.

## Consequences

- The CLI now covers the complete Phase 4 review loop: preview → inspect (paginated, automatic with `--all`) → apply (receipt-bound, idempotent) → snapshot refresh, for all three flows, on both clients (SPA per ADR-0057, CLI per this ADR).
- A replayed preview cannot recover the review session (no receipt token on replays) — agents must issue a fresh preview with a fresh ULID; the `cli-preview-replay` wrapper makes this machine-distinguishable.
- The copy-apply CJSONv1 encoding is hand-rolled in the public client with pattern-validated values; any future change to the copy-apply-v1 schema MUST update `marshalCopyApplyCanonical` and its golden test in the same change.
- The exact-replace payload remains caller-canonicalized (pre-canonicalized files/stdin); the CLI validates presence, size (64 MiB + 1 detection), and media type but not canonical form — the server remains the authoritative validator.
- The `--refresh-snapshot` mechanism is file-based and stateless; a future persistent snapshot store (the full CLT-003 `sync`) can reuse `ExportEnvironmentConditional` unchanged.
- Known limitation, record-only: the CLI resolves the copy predecessor client-side (position-1) for the basis declaration; the server re-resolves it in-snapshot at preview and apply time (the authoritative DFF-003 enforcement), so a concurrent reorder between the CLI's read and the server's resolution surfaces as the server's registered error, never a wrong copy.

## Evidence

- `go build ./... && go vet ./...` clean; `gofmt -l` clean on all changed files.
- `go test -race -p 1 -count=1 ./cmd/i18nctl/... ./api/client/... ./cmd/clisuite/...` PASS (golden output shapes for every new command, exit-code tests, help/examples tests, client wire-contract tests incl. the byte-exact CJSONv1 copy-apply golden, NDJSON framing tests).
- `make e2e SUITE=cli_diff_copy` PASS — 4 cases × SQLite/PostgreSQL, real HTTP, real API-key credentials, envelope status "passed" on both legs.
- `make e2e SUITE=cli_diff_copy_idempotency` PASS — 6 cases × SQLite/PostgreSQL, envelope status "passed" on both legs.
- Regression battery: `make e2e SUITE=cli_translation_slice`, `SUITE=cli_write_idempotency`; `make conformance SUITE=canonical_translation_api`, `SUITE=exact_replace`, `SUITE=atomic_copy`, `SUITE=diff_receipts`; `make traceability-check` — all PASS (see the task decisions log `.tmp/TASK-P4-009-DECISIONS.md` for the verbatim command outputs).
