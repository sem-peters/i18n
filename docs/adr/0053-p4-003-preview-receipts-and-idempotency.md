# ADR 0053: P4-003 preview receipts and shared idempotency primitives

- **Status:** Decided (P4-003 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Task:** P4-003 (REQ API-008, DFF-004, DOM-011)
- **Requirements:** API-008, DFF-004, DOM-011
- **Depends on:** P4-002 (diff presentation, ADR-0052) — complete; P4-001 (directional diff computation, ADR-0051) — complete; P2-001 (write idempotency, ADR-0028) — complete. Contract authority: ADR-0016 (exact-replace and opaque receipts), ADR-0011 (idempotency/replay/retention), ADR-0019 (recovery/retention/API handoff), ADR-0017 (revision domains).

## Context

P4-003 delivers the opaque preview-receipt primitive (DFF-004) and proves the shared API-008 idempotency primitive (built in P2-001) integrates correctly with receipt flows. The plan done-when requires: opaque receipts with fixed 15-minute validity binding operation, source/target as applicable, scope, relevant content revisions, application structure/order revision, and change-set hash (exact-replace receipts additionally bind the target content revision, application structure revision, canonical desired-payload SHA-256, and change-set hash); ULID idempotency keys scoped by subject+operation+application with canonical payload hash, single-flight, replay of the original status/result summary, 409 on payload mismatch, completed-record lookup BEFORE stale receipt/revision checks, 400-day default metadata/result-summary retention with longer configurable retention, 410 without re-execution after idempotency expiry, and record retention never extending receipt validity.

The WIP commit (e9239cd) had landed `internal/receipts/` (receipts.go, service.go, store.go), migration 0017 (`receipt_records` on both backends), and `internal/translations/receipts.go`, with two failing tests and one design defect: `operationMatches` let a `diffPreview`-bound receipt authorize `applyCopy`/`applyExactReplace` (cross-flow consumption), contradicting ADR-0016 ("An exact-replace receipt binds: operation `applyExactReplace`…") and DFF-004 ("Bind the receipt to operation").

## Decision

### 1. Operation binding is EXACT (coordinator ruling, recorded here as required)

A receipt binds the single precise operation it authorizes and NEVER authorizes a different flow. Cross-flow consumption — for example a diff-preview receipt presented to a copy or exact-replace apply — returns 409 `receipt_stale`.

- **Issuance binds the apply operation the preview authorizes** (ADR-0016 wording): an exact-replace preview issuance binds `applyExactReplace`; a copy preview issuance binds `applyCopy`; a plain diff review binds `diffPreview` (diff detail/export consumption). The preview request operationIds (`previewExactReplace`, `previewCopy`) scope the preview REQUEST under API-008 and are **never bound into a receipt** — `Binding.Validate` rejects them at issuance (400 `invalid_argument` via `ErrInvalidBinding`), as it rejects any unknown operation (the bindable set is closed: `applyExactReplace`, `applyCopy`, `diffPreview`).
- **Consumption is exact equality**: `operationMatches(bound, current)` is `bound == current` with no preview→apply or cross-flow mapping. The exact-replace/copy/diff binding rules (source presence, desired-payload hash) key off the bound operation.
- **Rationale:** ADR-0016 normatively states an exact-replace receipt binds operation `applyExactReplace` — not `previewExactReplace` — and DFF-004 requires binding the receipt to the operation. A preview→apply mapping table would let one flow's receipt authorize another flow (the WIP defect), which is precisely the capability-confusion the opaque receipt exists to prevent. Exact equality makes the authorization boundary auditable: the bound operation column IS the authorized operation.
- **Consequences for later tasks:** P4-006 (atomic copy) issues copy-preview receipts binding `applyCopy` and its apply presents exactly `applyCopy`; P4-007 (exact replace) issues receipts binding `applyExactReplace` and its apply presents exactly `applyExactReplace`. A diff-review receipt never authorizes either apply.

### 2. Package `internal/receipts` (the primitive)

Driver-neutral (standard library + `internal/storage/contract` only, ADR-0002), constructor-injected clock and token generator, running unchanged on SQLite and PostgreSQL:

- **Token** (ADR-0016): 256 bits from the OS CSPRNG encoded as `r1_` + exactly 43 unpadded base64url characters (`^r1_[A-Za-z0-9_-]{43}$`). Only `sha256(token UTF-8 bytes)` is stored; comparison uses a constant-time hash/equality path. The raw token is returned exactly once at issuance.
- **Fixed validity**: `issuedAt`/`expiresAt` exactly 900 seconds apart; at `now >= expiresAt` a first-time consumption returns 409 `receipt_expired`, derived from the stored timestamps so it applies even while the metadata row is retained. Validity is not configurable and record retention never extends it.
- **Binding set** (DFF-004, DFF-007, DOM-011): operation (exact, above), application, target environment, source environment + source content revision (copy/diff receipts only — exact-replace receipts have NO source), complete namespace/locale scope, target content revision, per-namespace content revisions, application structure revision, desired-payload SHA-256 (exact-replace only), change-set SHA-256, bounded change counts. Every mismatch at first-time consumption is 409 `receipt_stale`; malformed/unknown tokens are 400 `invalid_receipt`; an already-consumed receipt is 409 `receipt_stale`.
- **Storage** (migration 0017, both backends): `receipt_records` keyed by `token_hash` with the binding columns, `issued_at`/`expires_at`/`consumed_at` as RFC3339Nano UTC TEXT; `CleanupExpired` deletes rows past a caller-supplied retention horizon (the API-008 400-day boundary), never affecting validity decisions.

### 3. API-008 integration rules for receipt flows

The shared primitive (`internal/idempotency`, P2-001) needed no changes; the integration rules are pinned by tests:

- The canonical payload hash includes the exact `X-I18N-Receipt` token under the envelope's `receipt` property (ADR-0011 section 2), so changing receipts changes the payload hash → same key + different receipt is 409 `idempotency_payload_mismatch`, never executing or consuming anything.
- **Completed-record lookup precedes every stale receipt/revision check** (ADR-0011 section 3 step 4): a first-time apply validates the receipt, consumes it, advances the bound revision, and commits the completed record in ONE transaction (`DoTx`); the same-key retry replays the original status/summary even after the receipt's 900-second validity passed and its own commit advanced the bound revision. A known receipt rejection (409 `receipt_expired`/`receipt_stale`) before any domain write is persisted as a recorded failure outcome (ADR-0011 section 4) so a retry replays it.
- Concurrent same-key retries single-flight: exactly one execution consumes the receipt; every other caller waits and replays.
- At idempotency expiry (ULID timestamp + configured retention, 400 days default) the key returns 410 `idempotency_key_expired` without re-execution — one instant before the boundary it still replays, and after cleanup removed the record the expired key still returns 410 from the ULID timestamp.
- The 400-day default metadata/result-summary retention never extends the fixed 900-second receipt validity: a fresh ULID presenting a retained-but-expired receipt is 409 `receipt_expired`.

### 4. Service integration (`internal/translations/receipts.go`)

- `PreviewDiff` computes the real one-snapshot source→target diff (`DiffEnvironments`, ADR-0051) and issues a receipt binding it: operation gate — empty/`diffPreview`/`applyCopy` are bindable; `applyExactReplace` is rejected (400 `invalid_argument`) because a correct exact-replace preview diffs the canonical desired payload against the target with no source environment, which is P4-007 scope, not this source→target diff (issuing one here would bind a misleading change-set hash); preview request operationIds and unknown operations are rejected.
- `ValidatePreviewReceipt` is the service-level first-time-consumption entry point an apply calls INSIDE its transaction after the API-008 completed-record lookup; with a non-nil tx the consumption mark commits atomically with the apply's domain mutation.
- Authorization is identical to `DiffEnvironments`: content.read at whole-environment scope on BOTH sides, fail-closed — a denied preview writes no receipt row. Permission revalidation inside an apply transaction beyond the receipt binding checks belongs to the apply flows (P4-006/P4-007).

### 5. Alternatives considered and rejected

- **Preview→apply operation mapping** (the WIP `operationMatches`): rejected per the ruling in section 1 — it allowed cross-flow consumption.
- **Binding preview operationIds into receipts**: rejected — a preview operation is never consumed; binding it would create receipts that authorize nothing or, under a mapping, the wrong flow.
- **Open (non-closed) operation set at issuance**: rejected — fail-closed; unknown operations are rejected so a typo can never issue a receipt that matches nothing (or something unintended).
- **Routing exact-replace preview through the source→target `PreviewDiff`**: rejected — semantically wrong binding (the change-set hash would cover a source→target diff, not desired→target); P4-007 owns that flow.
- **Configurable receipt validity**: rejected — ADR-0011 section 5 fixes 900 seconds; only record retention is configurable.
- **Storing raw tokens (or reversible encodings)**: rejected — ADR-0016 stores only sha256(token); a database read never yields a reusable capability.

## Consequences

- P4-006/P4-007 consume this primitive with exact operation binding (section 1) and the API-008 ordering rules (section 3); their apply endpoints revalidate permissions, receipt validity, revisions, and hashes inside the apply transaction.
- Receipt metadata rows may live 400 days while validity stays 900 seconds; cleanup horizons never make an expired receipt usable (expiry derives from stored timestamps, and unknown tokens are 400, never executed).
- The `diff_receipts` suite is registered once in `conformance.SuiteManifest` and served by BOTH adapters: `make conformance SUITE=diff_receipts` (conformance-kind envelope) and `make security SUITE=diff_receipts` (security-kind envelope), the same dual-listing pattern as `exact_replace_contract`.

## Evidence

- `go test ./internal/receipts/... -race -p 1` — package + integration tests on SQLite and PostgreSQL (token format/tampering, binding validation, exact operation binding, expiry boundaries, consumption, retention-never-extends-validity, cleanup; completed-replay-precedes-stale-checks, concurrent single-flight, payload mismatch, 410 without re-execution, 400-day retention vs 900-second validity).
- `go test ./internal/translations/... -race -p 1` — `PreviewDiff`/`ValidatePreviewReceipt` service tests on both backends (binding coherence with the diff, copy-preview binding, operation gate, round-trip/cross-flow/consumed validation, fail-closed authorization, unconfigured-receipts error).
- `make conformance SUITE=diff_receipts` — 12 cases × both backends passed: token tampering, forgery, source/target edits, REAL environment-only reorder (structure revision advanced, content revisions and change-set hash unchanged, receipt stale on the structure-revision binding), cross-flow operation binding, replay attacks on consumed receipts (fresh key and fresh subject), stale-vs-completed-replay ordering, concurrent retries single-flight, controllable-clock retention/expiry, authorization boundary, scope binding.
- `make security SUITE=diff_receipts` — the same 12 cases × both backends passed under the security-kind envelope (forgery/tampering, replay attacks, cross-flow and scope authorization boundaries).
- No regressions: `make conformance SUITE=diff_taxonomy`, `SUITE=diff_presentations`, `SUITE=outbox_primitive`, `SUITE=write_idempotency`, `SUITE=migrations`, `SUITE=deletion_primitives` all pass; `go test ./internal/... -p 1` and `go test ./conformance/... ./cmd/... -p 1` pass.
- Routine fixture maintenance for this task's production DDL change (migration 0017 `receipt_records`): the harness-only deletion fixture (`docs/contract/fixtures/deletion/fixture-ddl-v1.json`) was regenerated with the documented procedure (`I18N_GENERATE_DELETION_FIXTURE=1 go test ./conformance/ -run TestGenerateDeletionFixtureDDL`); the diff adds exactly the `receipt_records` extraction on both backends and nothing else, repairing the drift the WIP commit introduced (the fixture revalidation failed on the base commit e9239cd before this task's changes).
- This ADR adds no new `make traceability-check` errors (the pre-existing ADR-catalog failures in ADR-0028…0052 are untouched; P9-009 owns them).
