# ADR 0016: Complete exact-replace desired state and opaque receipts

- **Status:** Decided for the contract and golden-fixture baseline; **apply remains unimplemented until Phase 4**.
- **Date:** 2026-12-21
- **Requirements:** API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007, DOM-011

## Context

Exact replace is not an upsert and not a copy from another environment. Its omissions, all-null keys, revision bindings, and retry order must be deterministic before implementation begins.

## Decision

### Complete desired-state algorithm

1. Preview and apply target the whole environment identified by both the route and `target`. They never read desired state from another environment. Small-upsert limits do not apply; JSON or NDJSON is parsed, validated, and staged with bounded memory.
2. The document/header declares every application locale in application order and every application namespace sorted by slug, including empty namespaces. Every included key contains exactly that locale set. Each cell is an exact string (including `""`) or null for missing.
3. Namespaces and keys are unique and sorted; NDJSON key records follow namespace/key order. Duplicate identities, unknown fields/locales/namespaces, omitted namespaces, and omitted locales are validation errors. Validation compares the declared sets with current application structure inside the preview/apply transaction.
4. A key object/record represents key presence even when all cells are null. An omitted key is absent and therefore deletes that environment-local key. Exact replace does not create/delete namespaces or languages.
5. Preview diffs desired state against the current target using DFF-002. Apply requires environment-scoped target read and write, the expected target content/structure revisions, the receipt, and matching desired-payload/change-set hashes. Any validation, authorization, staleness, hash, or write failure rolls back all content changes and emits no `environment-replaced` event.
6. Success leaves the target exactly equal to desired state, advances the appropriate revisions only for actual changes, and emits exactly one durable `environment-replaced` outbox event in the same transaction. A no-op successful apply emits that same single event with `noop: true`, zero change counts, and unchanged content/structure revisions while advancing only the realtime sequence. Realtime hub delivery occurs only after commit. A completed API-008 retry emits no additional event. **HELD:** receipt/event incarnation-ID bindings and old-incarnation rejection require an ADR 0019-approved revision-domain key table and plan phase/DEP placement; ADR 0017 is non-normative background and is not implementation authority.

### Change counts and change-set hash

`changeCounts` separates key and value deltas:

- `createdKeys`: absent before, present after, including an all-null key.
- `modifiedKeys`: present before and after with at least one changed cell.
- `deletedKeys`: present before, omitted after.
- `createdValues`: null/absent-cell before → string after, including empty string. Present cells of a created key count; null cells of a created all-null key do not.
- `modifiedValues`: unequal string → string, including empty ↔ nonempty.
- `deletedValues`: string before → null/absent-cell after, including present cells removed by key deletion.
- `missingValues`: number of null cells in the complete proposed post-state scope; this is a state count, not a delta.

Null → missing and missing → null are not changes. Null → `""` is a created value; `""` → null is a deleted value; `""` → nonempty is modified.

The canonical change set conforms to `change-set-v1.schema.json`. It contains only changed keys sorted by namespace/key and changed cells sorted by locale, with exact `before`/`after` values and `keyChange: created|modified|deleted` to disambiguate key absence from all-null presence. Its `base` binds target content revision, structure revision, and desired-payload hash. `changeSetHash` is SHA-256 over the complete CJSONv1 change-set object. Change-set details are authorization-sensitive and are never copied into idempotency summaries.

### Payload and receipt bindings

`desiredPayloadHash` is the canonical body hash from ADR 0009 for the actual JSON or NDJSON desired-state representation. Preview and apply carry the same body; changing representation requires a fresh preview. Apply adds `X-I18N-Receipt`, whose exact value is also included in the API-008 envelope under `receipt`.

An exact-replace receipt binds:

- operation `applyExactReplace`, application, whole-environment target, and complete namespace/locale scope;
- target environment content revision, application structure revision, and every relevant target namespace content revision;
- `desiredPayloadHash` and `changeSetHash`;
- issue/expiry timestamps and bounded change counts.

It has **no source environment or source content revision**. Copy receipts instead bind immediate-predecessor source/target revisions and never contain `desiredPayloadHash`.

### Opaque stateful receipt tokens

- A preview generates 256 bits from the operating system CSPRNG and encodes the token as `r1_` plus exactly 43 unpadded base64url characters. Tokens match `^r1_[A-Za-z0-9_-]{43}$`.
- Store only `sha256(token UTF-8 bytes)`, never the raw token. The receipt record contains the bindings above and staged-change-set reference. Token comparison uses a constant-time hash/equality path.
- `issuedAt` and `expiresAt` are exactly 900 seconds apart. At `now >= expiresAt`, a first-time apply returns 409 `receipt_expired`; malformed/unknown tokens receive 400 `invalid_receipt` or 409 `receipt_stale` according to the registry without executing.
- Large desired-state/diff staging is available only during the 15-minute review/apply validity and is then purged. Bounded receipt metadata, counts, hashes, and API-008 summaries may remain for 400 days; that retention never extends validity or preserves large payloads.
- The raw token is returned only on the first preview response. A completed preview replay returns bounded metadata with `summary.receiptRedacted: true`, not a reusable capability. A client that lost the token creates a fresh preview with a fresh ULID.
- First-time apply revalidates current authorization, token hash, validity, scope, revisions, desired-payload hash, and change-set hash in one transaction. A completed matching apply retry uses API-008 before token-expiry/revision checks, so its own commit or later staging cleanup cannot make it reapply or look stale.

## Consequences

- Receipt storage is bounded by metadata rather than token size, so large namespace sets do not create a de facto token-length quota.
- Losing a preview token requires a fresh review; this is intentional capability hygiene.
- Exact-replace fixtures can verify the complete algorithm without implying that Phase 4 apply exists.
- Stateful receipt lookup and staged cleanup are required on both database backends.

## Verification required later

Use the before/desired/change-set/after goldens for creation, modification, deletion, missing/empty, all-null presence, and omitted-key deletion. Test omitted namespace/locale rollback, unknown/duplicate fields, target/structure staleness, payload/change-set mismatch, authorization, concurrent apply, same-key replay, different-payload 409, expired-key 410, fixed receipt expiry versus 400-day metadata, staging cleanup, and exactly one post-commit event on both databases. Contract fixtures are not apply implementation evidence.
