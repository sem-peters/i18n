# ADR 0042: P3-005 atomic canonical bulk upsert

- **Status:** Decided (P3-005 implementing agent, round-2 revised 2026-12-23). Round-1 review (2 PASS / 4 FAIL) and round-2 review (1 PASS / 5 FAIL) dispositions incorporated in sections 6-7.
- **Date:** 2026-12-23 (round-1 revisions 2026-12-23, round-2 revisions 2026-12-23)
- **Requirements:** API-004, API-006, API-008, DOM-013
- **Tasks/Evidence:** P3-005. Depends on P2-009 (canonical endpoints), P2-012 (mutation auditing), P2-008 (base-version CAS), P2-006 (bulk storage primitive), all complete. DOM-013 (case-level evidence also tags AUTH-003, DOM-009, DOM-011). Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.

## Context

P3-005 publishes the atomic canonical bulk upsert endpoint: `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/imports:upsert` (OpenAPI operationId `bulkUpsert`). The endpoint accepts versioned canonical JSON (`upsert-v1.schema.json`) and NDJSON (`upsert-ndjson-header-v1` + `upsert-ndjson-item-v1` records) batches bounded by DOM-013 (10,000 values or 32 MiB decoded JSON, whichever first), with per-value base-revision compare-and-swap preconditions, all-or-nothing rollback, omission preservation (omitted keys/values are never deleted), explicit set-missing null cells, and key creation only in existing namespaces. Every call runs through the API-008 idempotency primitive (P2-001) with the ADR-0011 canonical payload hash.

The P2-006 domain store already provided `TranslationStore.BulkUpsert` with `BulkUpsertItem{NamespaceSlug, Key, Locale, Value}` — flat per-cell items with DOM-013 limit validation, set-based chunked reads/writes, and the actual-change no-op rule. It had no per-value base-revision precondition and no set-missing (canonical null) support. The P2-007/P2-008 service layer provided the `runMutation` pattern (authorize → hash → `idempotency.DoTx` → audit) for single-namespace mutations. The P2-009 HTTP layer provided the canonical request/response envelope patterns.

## Decisions

### 1. Domain: extend `BulkUpsertItem` and `BulkUpsert` in place (backward-compatible)

`BulkUpsertItem` gains two fields: `BaseVersion *int64` (nil = unconditional write; non-nil = compare-and-swap on the per-value version, 0 requires missing) and `SetMissing bool` (true = return the value to missing, the canonical null cell; Value is ignored). `BulkUpsertResult` gains `ValuesCreated`, `ValuesModified`, and `ValuesDeleted` counts for truthful changeCounts reporting. The existing P2-006 behavior is preserved because the zero values (nil, false) select the original unconditional-upsert path — all pre-existing `translation_semantics` suite cases pass unchanged.

The compare-and-swap check runs inside the lock-held classification loop, which completes entirely from the rows read under the revision-row lock BEFORE the first insert/update/delete. Every `ErrValueVersionConflict` return therefore satisfies the same no-content-write invariant `CompareAndPutValue` establishes for single-value writes (ADR-0032), so the service layer can honestly record the conflict as a committed known-failure idempotency outcome (the P2-007 round-1 F2 invariant).

The set-missing delete path uses a chunked set-based `DELETE ... WHERE (namespace_slug, translation_key, locale) IN (SELECT ... FROM (VALUES ...))` through the new `deleteValuesTx` helper — the same VALUES-list join shape `readExistingValueMapTx` uses, avoiding the row-value IN list that PostgreSQL's parser stack depth limit (SQLSTATE 54001) rejects at batch scale. Key-presence rows are never touched by set-missing (DOM-009: key presence remains).

The optimistic all-no-op pre-check is skipped when any item carries a `BaseVersion` or `SetMissing` precondition: the CAS check must run under the revision-row lock, and the delete path's no-op determination requires the lock-held read. This matches the existing rule that compare-and-swap writes never take the pre-check.

### 2. Service: `BulkUpsert` method with multi-namespace authorization

The service method authorizes `content.write` at EVERY distinct namespace the batch touches (sorted ascending for deterministic denial), before the idempotency primitive — a batch spanning namespaces a caller cannot write is denied wholly, and authorization failures are never recorded. This extends the single-namespace `runMutation` pattern; the bulk method calls `s.idem.DoTx` directly because `runMutation`'s `mutationSpec` carries exactly one namespace.

The API-008 payload hash binds the exact wire body through the `idempotency.Body` the HTTP layer computes from the raw request bytes. The service includes it in the ADR-0011 envelope verbatim and never re-derives the hash from the parsed items — the hash must bind the exact bytes a retry replays, and re-canonicalizing a 32 MiB batch in the service would be wasteful. Consequence (per the OpenAPI contract): the JSON and NDJSON encodings of the same cells are distinct idempotency payloads (different media types hash differently) and are not interchangeable for retry. This is pinned by the `ndjson_json_payload_hash_distinct` conformance case.

The audit event is a new `translation.bulk.upserted` action carrying the bounded aggregate change counts (`createdKeys`, `createdValues`, `modifiedValues`, `deletedValues`, `unchangedValues`) and the environment content revision read under the same transaction. NamespaceSlug/Key/Locale are empty — one batch spans many scopes; the bounded counts are the truthful aggregate the store reports. An all-no-op batch records no event.

### 3. HTTP: strict media-type gating and closed-schema parsing

The handler accepts exactly two media types, both requiring the `schema=1` parameter: `application/vnd.i18n.canonical+json; schema=1` (one upsert-v1 document) and `application/vnd.i18n.canonical+ndjson; schema=1` (header record + item records). Any other media type — including the bare base type without the version parameter — is a 415 `unsupported_media_type`. The wire body is bounded at `6×32 MiB + 1 MiB` (the same worst-case-escaping rationale as `maxValueBodyBytes`); the normative 32 MiB decoded limit is enforced by `domain.ValidateBulkUpsertBatch` on the parsed content.

JSON document items carry exactly `{namespace, key, values, baseRevisions}` — no `schemaVersion`/`kind` (those live on the document header). NDJSON item records additionally carry `schemaVersion:1` and `kind:"upsert-ndjson-item"`. The parser enforces this distinction strictly: a JSON item with a `schemaVersion` field is an unknown-field 400, and an NDJSON record without one is equally rejected. The `values` and `baseRevisions` maps must carry exactly the same locale set (the contract schema requires it); a null value is a set-missing cell, a string value is an upsert cell, and each cell's base revision is parsed as an unsigned 64-bit decimal string.

The `expectedStructureRevision` header field is parsed, format-validated, and hash-bound (it is part of the wire body) but NOT enforced as a precondition — structure-revision preconditions belong to the exact-replace contract (P3-006).

### 4. Error mapping: `bulk_limit_exceeded` → 413

The DOM-013 bulk-limit sentinel maps to 413 `bulk_limit_exceeded` (registered in `docs/contract/error-codes-v1.json`), following the same posture as `value_too_large`: the service-level `classifyDomainError` returns known=false (413 is not in the OpenAPI `x-api008-replay-contract` recordableStatuses), the service pre-validates the batch before DoTx making the sentinel unreachable inside a handler, and the HTTP layer's `mapError` checks the wrapped sentinel first to preserve the 413 distinction.

### 5. Conformance: `bulk_upsert` suite with 36 cases on both backends

The suite runs over real HTTP against the production migrations on SQLite and PostgreSQL, reusing the P2-009 fixture stack. Cases cover: JSON and NDJSON lifecycles, the 10,000-value and 32-MiB decoded limits (413, nothing written), all-or-nothing rollback on a missing-namespace item (no key, no value, no revision advance), omission preservation, existing-namespace key creation, per-value base-revision CAS (stale → 409 recorded, matching → commit, nonzero-on-missing → 409), set-missing null cells (delete + no-op + key presence remains), concurrent same-key single-flight (exactly one execution), payload-mismatch 409 (changed value/base/env), stale-revision replay ordering (own-commit retry replays before the stale base-revision check), expiry 410 without re-execution, unsupported media type 415, multi-namespace authorization, and the JSON-vs-NDJSON payload-hash distinction.

The P2-009 `openapi_contract` case's registry-count pin was updated from 7 to 8 operations (the OpenAPI document already declared the `bulkUpsert` path as a contract skeleton; the total document-wide operation count of 63 is unchanged).

## Alternatives considered

- **Separate domain method instead of extending `BulkUpsert`:** rejected — the set-based chunked read/write infrastructure (VALUES-list joins, chunked multi-row INSERT/upsert, lock-held classification) is shared, and a parallel method would duplicate it. The backward-compatible field addition preserves all existing behavior.
- **Service recomputes the payload hash from parsed items:** rejected — re-canonicalizing a 32 MiB batch per call is wasteful, and the hash must bind the exact wire bytes (including the media type) for the JSON/NDJSON distinction the OpenAPI contract requires.
- **Enforce `expectedStructureRevision` as a precondition:** deferred to P3-006 (exact-replace contract) — the task's "per-value revisions" requirement refers to `baseRevisions`, not the structure revision.

## Round-1 review dispositions (2 PASS / 4 FAIL — spec, perf PASS; quality, coherence, ux, tests FAIL)

### B1 (BLOCKER, quality/coherence/ux/tests): NDJSON invalid item records returned 200 OK with empty body

**Root cause:** `parseUpsertItemObject` returns the `errBulkUpsertValidation` sentinel without writing a response (it has no `w` parameter). `decodeBulkUpsertNDJSON` treats the sentinel as "response already written" and skips its own error write. `handleBulkUpsert` returns → net/http implicitly sends 200 OK with an empty body. The header path was correct (`parseUpsertHeader` takes `w`); only the NDJSON item-record path was broken.

**Fix:** the NDJSON item callback in `decodeBulkUpsertNDJSON` now writes the validation error response (`h.writeValidationError(w)`) before returning the sentinel. The sentinel's doc comment was corrected to document the write-before-sentinel contract. Verified by the new `invalid_ndjson_item_records_400` conformance case (11 sub-cases: unknown field, missing/wrong kind, missing schemaVersion, locale-set mismatch, bad/negative baseRevision, numeric value cell, missing values/baseRevisions, empty values) — all assert 400 with a non-empty body and zero rows written.

### B2 (BLOCKER, coherence): production durable audit bridge rejected translation.bulk.upserted

**Root cause:** `internal/audit/translations.go` `validTranslationActions` closed set had no bulk action, and `eventFromTranslation` required non-empty namespace and key for every action — which the aggregate bulk event doesn't have by design.

**Fix:** `validTranslationActions` now maps actions to a three-value `translationActionLevel` enum (key-level, value-level, aggregate-level). `ActionBulkUpserted` is registered as aggregate-level: `eventFromTranslation` requires only application+environment identity for aggregate events, rejects namespace/key/locale on them (they are empty by design, ADR-0042 §2), and omits them from the durable change_counts map. **Round-2 F1 correction:** the round-1 ADR falsely claimed this was "Verified by the new `audit_event_aggregate_counts` conformance case" — that case uses a `recordingAudit` mock and never touches `internal/audit/translations.go`. Real bridge-level coverage added in round 2: `TestEventFromTranslationMapsAggregateEvent`, `TestEventFromTranslationRejectsInvalidAggregate`, `TestTranslationBridgeAppendsAggregateEvent`, `TestTranslationBridgeRejectsInvalidAggregateThroughOnError` in `internal/audit/translations_test.go` (mutation-tested: reverting the B2 fix fails these), and `durable_append_bulk_upsert_aggregate` in `conformance/mutation_audit_suite.go` (wires the REAL TranslationBridge, asserts the durable hash-chained row carries `translation.bulk.upserted` with environment-only identity and the bounded aggregate counts).

### M1 (MAJOR, ux): wire body limit contract drift

**Root cause:** implementation used `6×32 MiB + 1 MiB` ≈ 192.9 MiB; the published contract (`docs/contract/defaults-v1.json` `limitsBytes.bulkUpsertRawBody: 67108864`, ADR-0012 line 51) says 64 MiB. No test detected the drift.

**Fix:** changed `maxBulkUpsertBodyBytes` to `64 << 20` (67,108,864 bytes) to match the published contract. Added `TestMaxBulkUpsertBodyBytesMatchesContract` in `internal/api/translationapi/bulk_upsert_limits_test.go` pinning the constant against the contract file. Verified by the new `limits_wire_body_413` conformance case.

**Round-2 F2 prose correction (spec review):** the round-1 fix prose claimed the 64 MiB bound "admits every valid batch" because escaping "stays within 2× headroom." This is empirically false: a batch at exactly 32 MiB decoded using U+0001 control characters canonical-encodes to ~201 MB wire (6× inflation — each control byte escapes to a 6-byte `\u00XX` sequence), exceeding 64 MiB and being rejected 413. The coordinator decision logged: ADR-0012 explicitly states "whichever limit is reached first" for the three limits (64 MiB raw body, 32 MiB decoded, 10,000 values) — this is the governing contract. API-004's "up to DOM-013 limits" refers to domain-level limits, not a guarantee of wire-level acceptance. The implementation correctly matches the published contract; only the prose was wrong. Corrected in handler.go and here; the new `limits_high_escaping_content_413` conformance case pins the behavior (control-char-heavy batch at 32 MiB decoded → 413 payload_too_large, wire limit reached first).

### Tests (FAIL): must-add cases and weak-spot strengthening

Added 17 new conformance cases in round 1 (suite grew from 16 to 33 cases), plus 2 more in round 2 (`limits_high_escaping_content_413`, `invalid_ndjson_header_records_400`) and 1 new mutation_audit case (`durable_append_bulk_upsert_aggregate`) — suite now 36 cases: `ndjson_multi_item_stream`, `limits_decoded_bytes_exact_boundary` (exactly 32 MiB commits, +1 byte rejects), `limits_wire_body_413`, `limits_high_escaping_content_413` (round-2 F2: control-char-heavy batch under 32 MiB decoded but over 64 MiB wire → 413), `atomic_rollback_cas_conflict_mid_batch`, `set_missing_never_existing_key_no_presence`, `set_missing_stale_base_revision_409`, `recorded_failure_replay`, `unsupported_schema_version_415`, `invalid_ndjson_item_records_400` (11 sub-cases), `invalid_ndjson_header_records_400` (8 sub-cases, round-2 minor), `json_item_with_schema_version_400`, `locale_set_mismatch_400`, `target_mismatch_400`, `non_canonical_json_400`, `ndjson_framing_violations_400` (4 sub-cases, now pinning `invalid_ndjson` vs `validation_failed` codes), `duplicate_cell_in_batch_400`, `malformed_idempotency_key_400`, `empty_items_array`, `audit_event_aggregate_counts`.

Strengthened existing cases: W1 (`limits_10k_values` now asserts the accepted batch wrote all 10,000 rows), W2 (exact-boundary test added), W3 (`multi_namespace_authorization` now constructs a namespace-scoped-grant caller using the `ns:dev:app:content.*` grant format and asserts 403 `scope_exceeded` — the AuthorizeDirect partial-scope denial code, distinct from `permission_denied`).

### Minor findings fixed

- Service.go comment corrected: service-level status is 400, wire status is 413 for bulk-limit violations.
- `TestRoutesMountsAllSevenOperations` renamed to `TestRoutesMountsAllP2009Operations`.
- OpenAPI `bulkUpsert` description updated: "Contract skeleton only" → "Implemented in P3-005 (ADR-0042)."
- `deleteValuesTx` chunk[0] application/environment invariant documented.
- Dead code `if recordCount < 0` removed (RecordCount ≥ 1 guaranteed by ReadNDJSON after headerSeen).
- `errBulkUpsertValidation` doc comment corrected.
- Base revision parsing uses `strconv.ParseUint` with MaxInt64 bound (schema defines unsigned 64-bit; domain BaseVersion is int64).
- NDJSON framing errors now use the registry's `invalid_ndjson` code (new `CodeInvalidNDJSON` constant), distinct from `invalid_json` (malformed JSON) and `validation_failed` (semantic schema violations).

### Minor findings deferred

- `resolveAndAuthorizeBulk` namespace-dedup duplication with the service's `bulkDistinctNamespaces`: intentional defense-in-depth (the HTTP gate and the service authorize independently); not worth a cross-package exported helper.
- `upsert-v1.schema.json` description says "Unique (namespace,key) items sorted by namespace then key" — the uniqueness is enforced (duplicate cell → 400), but the sort order is not enforced at the HTTP layer (items are flattened in document order, then sorted per-locale within each item). Documented as a schema-prose inaccuracy for the contract owner.
- Perf F1 (AuthorizeBatch for the service-layer authz loop) and F2 (fused parse+hash): optional follow-up, not blocking.

## Round-2 review dispositions (1 PASS / 5 FAIL — perf PASS; quality, coherence, spec, ux, tests FAIL)

### F1 (CRITICAL, all 4 FAIL reviewers): B2 bridge fix had ZERO executable test coverage at the bridge level

**Root cause:** the `audit_event_aggregate_counts` conformance case uses `recordingAudit` (a pass-through mock), NOT the real `TranslationBridge`. It proves service-side emission but never touches `internal/audit/translations.go` — the exact code the B2 blocker lived in. Mutation testing proved reverting the B2 fix leaves all tests green.

**Fix:** added bridge-level executable coverage:
- `TestEventFromTranslationMapsAggregateEvent` — aggregate event maps correctly: env-only identity, all 5 counts preserved, positive revision required
- `TestEventFromTranslationRejectsInvalidAggregate` — aggregate event carrying namespace/key/locale is rejected (fail-closed); non-positive revision rejected; missing application/environment rejected
- `TestTranslationBridgeAppendsAggregateEvent` — positive control through the real bridge on both backends: the durable row carries `translation.bulk.upserted` with environment-only identity and the bounded aggregate counts
- `TestTranslationBridgeRejectsInvalidAggregateThroughOnError` — bridge-level fail-closed path: mapping rejection counted, reported through onError with identity, never appended
- `durable_append_bulk_upsert_aggregate` in `conformance/mutation_audit_suite.go` — wires the REAL TranslationBridge through the full service stack, executes a bulk upsert, and asserts the durable hash-chained audit row

The ADR-0042 B2 verification claim was corrected (it had falsely cited the mock-based conformance case).

### F2 (MAJOR, spec): 64 MiB wire limit prose was empirically false

**Root cause:** the handler comment and ADR-0042 claimed the 64 MiB bound "admits every valid batch" because escaping "stays within 2× headroom." False: a batch at exactly 32 MiB decoded using U+0001 control characters canonical-encodes to ~201 MB wire (6× inflation), exceeding 64 MiB → rejected 413.

**Coordinator decision (logged):** ADR-0012 explicitly states "whichever limit is reached first" for the three limits (64 MiB raw body, 32 MiB decoded, 10,000 values). This is the governing contract. API-004's "up to DOM-013 limits" refers to domain-level limits, not a guarantee of wire-level acceptance. The implementation correctly matches the published contract.

**Fix:** corrected the false prose in handler.go and this ADR. Added `limits_high_escaping_content_413` conformance case pinning the behavior (control-char-heavy batch at ~12.6 MiB decoded, ~72 MiB wire → 413 payload_too_large, wire limit reached first). Published the 64 MiB wire limit in the OpenAPI bulkUpsert description.

### Minor fixes (round 2)

- `ndjson_framing_violations_400` now pins the error code: framing violations → `invalid_ndjson`, empty body → `validation_failed` (empty-body taxonomy resolved: `readBulkUpsertBody` intercepts empty bodies before `canonical.ReadNDJSON` sees them, so empty body is `validation_failed`; NDJSON framing errors from `ReadNDJSON` are `invalid_ndjson`).
- Added `invalid_ndjson_header_records_400` (8 sub-cases: wrong kind, target mismatch, unknown field, missing schemaVersion, bad expectedStructureRevision, missing target, items field on header).
- OpenAPI bulkUpsert description now publishes the 64 MiB raw wire body limit alongside the decoded limits.
- Case count prose corrected (36 cases, not 33).
