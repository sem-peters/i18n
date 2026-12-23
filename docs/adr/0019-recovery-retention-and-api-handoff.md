# ADR 0019: Recovery state machines, retention ruling, and API-contract handoff

- **Status:** **CONTROLLING HANDOFF — this ADR is the sole active baseline. ADR 0017 is non-normative background until reissued and must not be implemented as incumbent guidance.**
- **Date:** 2026-12-22
- **Related requirements (non-exhaustive):** API-002, API-008, DFF-004, DFF-005, DFF-006, RT-002, RT-003, TR-007, SEC-001, SEC-002, OPS-004, OPS-005
- **Tasks/Evidence:** P0-003, P1-002, P1-005, P2-001, P2-007, P4-003–P4-007, P5-003–P5-004, P7-003, P7-005, and P7-006 are task references only. No task or requirement is marked complete.

## 0. Controlling baseline and explicit HELD items

- **Controlling document:** ADR 0019. ADR 0017 is **non-normative background until reissued**. ADR 0017 section 6 and its generic deletion replacement routes are not incumbent or approved.
- **Active independent rulings:** **ADR 0019 controls** strong exact-byte ETag algorithm v1, with ADR 0009 cited only for still-active canonical schema/versioning rules; no-maximum retention; canonical `resultExpired`; recovery state machines in this ADR; stack adoption-pending wording; and ADR 0015/`benchmark-profile-v1.json` authority. Identity/configuration rulings in ADR 0018 remain active only where they do not depend on ADR 0017.
- **Restated active ownership, independent of ADR 0017:** P1-002 owns production logical schema/DDL/migrations as the sole schema source; P1-010 owns harness-only fixtures and complete revalidation, never production migration registration or completion evidence. P1-006 retains internal user-directory and aggregate dependencies, with public creation in P2-013. Catalog mappings remain catalog-owned, custom mappings remain null, and `locale_use_catalog_entry` remains required.
- **HELD pending a complete revision-domain key table and plan phase/DEP placement:** ADR 0017 section 6, generic `prepareDeletion`/`applyDeletion` replacement routes, resource-incarnation target-hash bindings, and any claim that incarnation/ABA prevention is complete. These are **not implementation inputs**.
- **Preserved:** the existing **P2-007 environment-local `deleteTranslation`** route and its current phase. No generic deletion replacement route is approved by this handoff.
- **Withdrawn evidence:** projected ETag v2 and its fixtures are not evidence. No undeclared confirmation-replay marker is added to v1; replay uses `summary.secretRedacted`.

## 1. Retention maximum is withdrawn

OPS-005 permits longer retention, and specification section 14 does not delegate a maximum. The former 3,650-day ceiling in ADR 0012 and `defaults-v1.json` is therefore **unauthorized and must not be enforced**.

The following rules remain:

- Defaults: 400 days for idempotency metadata/bounded summaries and audit metadata, 30 days for job status/full results, 7 days for realtime replay, and fixed 900 seconds for preview-receipt validity.
- Minimums implied by “may configure longer”: 400 days for idempotency and audit metadata, 30 days for job results, and 7 days for realtime replay.
- `idempotencySeconds >= jobResultSeconds`; equality is valid and a smaller idempotency value is invalid.
- Exact `now >= expiry` boundaries and 410 precedence when idempotency and job-result instants are equal.
- **No maximum.** A 4,000-day retention is valid when minimums and ordering are valid.

The API-contract owner must remove `idempotencyMaxSeconds`, `jobResultMaxSeconds`, `realtimeReplayMaxSeconds`, and `auditMaxSeconds` from `docs/contract/defaults-v1.json`, remove maximum-rejection cases such as `invalid_idempotency_maximum` and `invalid_job_maximum`, and replace `equal_max_valid` with longer-than-former-ceiling acceptance cases. Validator configuration logic must stop reading those fields.

If a maximum is later desired for operational safety, the **specification must first be amended explicitly** to delegate or state that maximum, followed by coordinated ADR/default/fixture changes. Silently retaining the current ceiling is not an allowed alternative.

## 2. Idempotency recovery state machine

Records use the durable states `running`, `completed`, `recovery_required`, and `aborted`:

| Current state | Allowed transition | Required behavior |
|---|---|---|
| `running` | `completed` after durable outcome; `recovery_required` after owner crash or uncertain lease | Same hash waits or replays; different hash returns 409. No second execution. |
| `completed` | Terminal | Replay original status and bounded non-secret summary before domain stale checks. |
| `recovery_required` | `completed` only when durable evidence proves the original outcome; `aborted` when reconciliation proves no outcome can be reconstructed | Return 503 `idempotency_recovery_required`; never automatically return to `running` or start provider/write work. |
| `aborted` | Terminal | Replay the recorded failure summary; an intentional rerun requires a fresh ULID. |

Reconciliation may inspect the database transaction, durable job ID/state, and outbox. It must not infer success from a timeout. A provider-job record persists its job ID before any provider call; recovery attaches to that job and makes no new provider call until its state is known. If evidence is insufficient, the record remains `recovery_required`.

**HELD:** generic deletion `confirmation` envelope properties and `c1_` tokens are not active inputs. Existing `receipt` for copy/exact-replace apply remains active; capability values are hashed when applicable, while authorization headers and the idempotency key itself remain excluded. **HELD:** no target hash may add ADR 0017 `incarnationId` bindings until a complete revision-domain key table and plan phase/DEP placement are approved. Existing canonical target hashing remains unchanged, no generic deletion replacement route is approved, and the existing P2-007 environment-local delete is preserved.

## 2.1 Receipt and confirmation capability states

> **HELD:** The capability transitions and incarnation bindings in this section are not active implementation guidance. They require an ADR 0019-approved revision-domain key table and plan phase/DEP placement. Generic deletion replacement routes remain unapproved; existing P2-007 environment-local delete is preserved. Only the existing closed replay marker `summary.secretRedacted` remains active.

Preview receipts and deletion confirmations use `issued`, `consumed`, `rotated`, `revoked`, and `expired`:

- Only `issued` capabilities may be applied. A successful apply moves the capability to `consumed` in the same transaction as the content/outbox commit. A different ULID cannot consume it again; the original API-008 key still replays the completed result.
- A replacement preview for the same operation and target moves the older capability to `rotated`. Permission, structure, or incarnation changes move affected capabilities to `revoked`; `now >= expiresAt` moves an issued capability to `expired`. Terminal states never return to `issued`.
- A rolled-back apply does not consume the capability. The original API-008 key replays its recorded failure; a fresh ULID may retry only while the capability remains `issued` and its complete impact/revision hash is still valid.
- Consumed, rotated, or revoked capabilities return 409 `receipt_stale` or `confirmation_stale` as applicable. Old-incarnation capabilities return 409 `resource_incarnation_conflict`. Expiry returns 409 `receipt_expired` or `confirmation_expired`.

## 3. Session and bootstrap recovery

Session states are `active`, `rotated`, `revoked`, and `expired`. Rotation is atomic from `active` to `rotated` while creating a new `active` session. Old-ID reuse revokes the entire family. Expiry and explicit revocation are terminal and immediate.

Bootstrap credentials use `issued`, `consumed`, `rotated`, `revoked`, and `expired` as defined in ADR 0018. Only `issued` can transition to `consumed`; replacement moves the old credential to `rotated`; recovery/disable moves it to `revoked`; time moves it to `expired`. Credential consumption, recovery rotation, session revocation, and minimal durable audit append commit before success is returned. Full P7-003 tamper-evidence acceptance remains separate.

**Clarification (P1-005 round 1, expiry-path commit semantics):** the `issued` → `expired` transition is itself durable state, so it commits even though the consumption that triggered it fails: an issued credential presented at or past its `expiresAt` is moved to `expired` inside the transaction, the transaction commits, and only then does the caller receive `identity: recovery credential expired`. This is deliberate, not a partially-applied failure — the alternative (rolling back the expiry marker) would leave an already-invalid credential in `issued` forever, re-presentable and re-expiring on every attempt, and would misreport durable time-based state as if time had not passed. No consumption, session revocation, replacement credential, or audit append happens on this path; the only committed change is the terminal expiry marker itself. The validity interval is `[issuedAt, expiresAt)`: the exact expiry instant is already expired.

## 4. Outbox and realtime recovery

Outbox records use `pending`, `published`, and `compacted`:

- Content and outbox insert commit in one transaction. Hub wakeup occurs only after commit; `pending` records are available to relay/polling after restart.
- `published` records remain replayable until retention compaction. Compaction removes only a durable prefix and records the earliest replayable sequence/high-water mark.
- A requested position older than that mark forces an atomic snapshot resynchronization; it never returns a silent gap. **HELD:** event-level `incarnationId` bindings and old-incarnation filtering require an ADR 0019-approved revision-domain key table and plan phase/DEP placement; they are not active inputs.
- A no-op copy/exact-replace apply still emits its required single `environment-replaced` event with `noop: true` and unchanged content/structure revisions. Ordinary identical single-value writes emit no content event.

## 5. ETag/body coherence requirements

- `representationSha256` covers the exact uncompressed response bytes, including embedded `structureRevision` and NDJSON LF bytes. Any `exportIncarnationHash` is HELD and is not part of the active baseline. This hash is not interchangeable with the API-008 JSON body hash or length-prefixed NDJSON idempotency hash.
- **ETag v2 is withdrawn.** **ADR 0019 controls** strong exact-byte algorithm v1, with ADR 0009 cited only for still-active canonical schema/versioning rules. It uses actual canonical export schema version, slug scope/format, content revision, export-structure hash, and representation hash. Projected target-incarnation fields are not used as strong validators for different bytes.
- Environment-only reorder **may change the ETag**. Generate the actual body with the new `structureRevision`; the old validator receives **200 with the new body**, not a stale-body 304. A request with the new current validator may return 304. `exportStructureHash` remains unchanged.
- A 200 response body, strong/weak ETag, `Content-Revision`, `Structure-Revision`, and `Export-Structure-Hash` must describe the same snapshot. Incarnation bindings are HELD and are not required by the active baseline. A 304 returns the applicable validator and current revision headers without a body.
- Gzip uses the corresponding weak ETag and `Vary: Accept-Encoding`; conditional GET/HEAD uses HTTP weak comparison. **HELD:** incarnation coherence, revision-domain/tombstone bindings, and any `exportIncarnationHash` require an ADR 0019-approved revision-domain key table and plan phase/DEP placement. The active rule is exact-byte hashing only, not projected metadata.
- Withdrawn v2 fixtures are not evidence. Reorder fixtures must use the new body revision, expect a different ETag and 200 for the old validator, and separately prove 304 with the new validator.

## 6. Stack and evidence status wording

Use this exact status distinction in subsequent documentation:

> **YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 are selected/approved for named consumers, adoption pending and not currently present in `go.mod`. Phase 1 consumers must add real imports and tidy. PostgreSQL 16.10 is a verified local reference image/tools only, not backup/restore or clean-node certification.**

The earlier direct-pin `go mod verify`, targeted tests, and coordinator-level license pass are historical evidence only. They do not prove current adoption after the tidy-clean revert. OIDC `v3.22.0` and JWT `v5.4.0` are likewise selected in ADR 0018, adoption pending.

Acceptance manifests contain specification requirement IDs only. Task references belong in `Tasks/Evidence`. The task-shaped requirement references in ADRs 0011 and 0017 have been moved to that separate field; similar occurrences must not be reintroduced.

## 7. Exact plan-traceability addition for the plan owner

Do not edit the governing plan in this workstream. The separate plan-traceability owner should change P0-003's current REQ list:

```text
API-001, API-006, API-007, API-008, DOM-011
```

to:

```text
API-001, API-002, API-006, API-007, API-008, DOM-011, DFF-004, TR-007, OPS-005
```

The additions are exactly **API-002** (revisioned snapshots/ETags), **DFF-004** (fixed preview-receipt validity and stale/replay ordering), **TR-007** (job-result expiry/retry recovery), and **OPS-005** (tiered retention and equal-boundary precedence). This aligns the existing P0-003 done criteria with its evidence links; it does not check the task.

## 8. API-contract handoff and unresolved reviews

The fresh API-contract agent owns `api/**` and `docs/contract/**`, including all partial edits. **ADR 0019 controls; ADR 0017 is non-normative background until reissued.**

**HELD — not implementation inputs:** generic `prepareDeletion`/`applyDeletion` replacement routes, ADR 0017 section 6, resource-incarnation target-hash bindings, any `exportIncarnationHash`, and any incumbent revision/incarnation rule. These require a complete revision-domain key table and plan phase/DEP placement. No generic deletion replacement route is approved. The existing **P2-007 environment-local `deleteTranslation`** is preserved.

Active implementation inputs are limited to:

- **ADR 0019 controls** strong exact-byte ETag algorithm v1, with ADR 0009 cited only for still-active canonical schema/versioning rules: actual bytes/representation hash, reorder MAY change ETag and returns 200/new coherent body for the old validator, and 304 only with the current validator. Projected ETag v2 and withdrawn fixtures are not evidence. Any `exportIncarnationHash` is HELD, not an active input.
- No-maximum retention, canonical `resultExpired`, the recovery state machines in this ADR, stack adoption-pending wording, and ADR 0015/`benchmark-profile-v1.json` authority.
- Catalog-owned `language-input-v1`/`language-v1`, custom null mappings, `locale_use_catalog_entry`, and strong common resource constraints, as independently restated in section 0 of this ADR.
- `resultExpired` canonical mapping and CLI human `result_expired` label with a golden compatibility test.
- Canonical environment names/aliases and reserved conformance/dataset namespaces.
- `X-I18N-CSRF`, `getCsrfToken`, `getJwks`, selected OIDC/JWT versions, deferred `localLogout`, and minimal-audit-before-bootstrap ordering.

Items requiring explicit coordinator/owner review rather than silent implementation choice:

1. **Benchmark generator:** ADR 0015 and `benchmark-profile-v1.json` remain authoritative. Root generator, tests, catalog, and fingerprints must conform or remain blocked; a different dataset requires an explicit superseding ADR and compatibility amendment. Normative targets do not change.
2. **Exact-byte ETag compatibility:** withdraw v2 fixtures and regenerate affected goldens with actual body bytes. Environment-reorder tests must expect a different ETag and 200/new body for the old validator, plus 304 only with the new validator.
3. **Root adoption:** Phase 1 owners must adopt the selected YAML/Argon2id/OIDC/JWT imports and later age import with real code and tidy; config aliases require root loader implementation.
4. **Retention maximum:** only a governing specification amendment can introduce one. Until then, enforcing a maximum is a blocker; keeping the old ceiling is not an open implementation option.
5. **Deletion/incarnation hold:** generic deletion replacement routes and ADR 0017 incarnation bindings remain HELD pending a complete revision-domain key table and plan phase/DEP placement. Existing P2-007 environment-local delete is preserved.

## 9. Verification record

See [`verification-addendum-0017-0019.md`](verification-addendum-0017-0019.md) for exact commands, results, edited files, and remaining owners.

Latest result: **both commands fail**. The contract command exits 1 after 1,047 planned leaf tests because OpenAPI structural lint cannot parse the current document (`garbage after JSON object`, offset 210202); `jq` independently reports unmatched `}` at line 5971, column 1. Spectral exits 1 with **54 findings**: 51 `invalid-ref`, 2 `oas3-schema`, and 1 `parser`. The approved ADR 0010 registry has 53 operations, but a current operation delta is not computable while OpenAPI is unparseable. Earlier TODO/registry results are historical, not current passes. **ADR 0019 controls this report; ADR 0017 is non-normative background until reissued.** See `verification-addendum-0017-0019.md` for exact evidence and owners.
